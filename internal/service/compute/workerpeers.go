package compute

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"
	"time"
)

// A VPC network's instances as a client on the network that is not
// itself an instance here reaches them (#2266): a Dataflow job's workers.
// Google's guides put a server a template reads or writes (a Kafka
// broker, a database) on "a network that is accessible from the Dataflow
// workers' subnetwork" (templates/provided/kafka-to-bigquery, read
// 2026-11-29), and a Compute Engine VM on the workers' network is reached
// at its internal IP on each port the network's firewall rules let the
// workers in to (dataflow/docs/guides/routes-firewall, read 2026-11-29:
// worker VMs carry the network tag "dataflow", and ingress rules may
// match it, the workers' subnet range or their address).
//
// Here a worker's connection to an instance's internal IP and port is
// relayed to the instance's port as the load balancers reach it
// (LBBackends.InstanceAddr), once the network's firewall rules allow the
// worker's source on it (firewallAllowsFromLocked).

// DataflowWorkerTag is the network tag Dataflow's worker VMs carry.
const DataflowWorkerTag = "dataflow"

// NetworkPeer is a running instance on a network.
type NetworkPeer struct {
	// Instance is its relative name (projects/P/zones/Z/instances/N); IP
	// its internal address; FQDN its internal DNS name
	// (N.Z.c.P.internal).
	Instance, IP, FQDN string
	ep                 lbEndpoint
}

// PortLister is the optional LBBackends method that lists the TCP ports
// a running instance's guest listens on, on an address other than its
// loopback's.
type PortLister interface {
	InstancePorts(ctx context.Context, vm VMSpec) ([]int, error)
}

// NetworkPeers are the running instances whose first interface is on
// network (projects/P/global/networks/N), sorted by name.
func (s *Server) NetworkPeers(network string) []NetworkPeer {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []NetworkPeer
	for rel, o := range s.res {
		p := strings.Split(rel, "/")
		if len(p) != 6 || p[0] != "projects" || p[2] != "zones" || p[4] != "instances" {
			continue
		}
		v, ok := vmNetOf(rel, o)
		if !ok || !v.running || Rel(v.network, v.project) != network {
			continue
		}
		ep, _ := s.instanceEndpointLocked(rel, 0, "")
		out = append(out, NetworkPeer{Instance: rel, IP: v.ip, FQDN: v.fqdn(), ep: ep})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Instance < out[j].Instance })
	return out
}

// WorkerSource is the address a client on network in region is given:
// an address of subnetwork's primary range (a relative name, or "" for
// the network's subnetwork in region), the last usable one, which no
// instance is given before every other is. "" when there is no such
// subnetwork.
func (s *Server) WorkerSource(network, subnetwork, region string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rng string
	if subnetwork != "" {
		if o, ok := s.res[subnetwork]; ok {
			rng = str(o, "ipCidrRange")
		}
	} else {
		var keys []string
		for k, o := range s.res {
			if strings.Contains(k, "/regions/"+region+"/subnetworks/") && Rel(str(o, "network"), strings.Split(k, "/")[1]) == network {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		if len(keys) > 0 {
			rng = str(s.res[keys[0]], "ipCidrRange")
		}
	}
	pfx, err := netip.ParsePrefix(rng)
	if err != nil || !pfx.Addr().Is4() || pfx.Bits() > 29 {
		return ""
	}
	b := pfx.Masked().Addr().As4()
	host := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	host |= (1 << (32 - pfx.Bits())) - 1 // broadcast
	host -= 2                            // the last usable (Google reserves the second-to-last)
	return netip.AddrFrom4([4]byte{byte(host >> 24), byte(host >> 16), byte(host >> 8), byte(host)}).String()
}

// PeerPorts are the TCP ports of peer that a worker at src, with the
// network tag tag, reaches: each port its guest listens on that the
// network's firewall rules let src in to.
func (s *Server) PeerPorts(ctx context.Context, peer NetworkPeer, src, tag string) ([]int, error) {
	pl, ok := s.opts.LB.(PortLister)
	if !ok || !peer.ep.hasVM {
		return nil, errors.New("instances' ports are not reachable here")
	}
	ports, err := pl.InstancePorts(ctx, peer.ep.vm)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []int
	for _, p := range ports {
		if s.firewallAllowsFromLocked(peer.ep.vmNet, src, []string{tag}, "", p) {
			out = append(out, p)
		}
	}
	return out, nil
}

// PeerAddr is a host address (host:port) that reaches port of peer,
// waiting for its tunnel to come up.
func (s *Server) PeerAddr(ctx context.Context, peer NetworkPeer, port int) (string, error) {
	if s.opts.LB == nil || !peer.ep.hasVM {
		return "", errors.New("instances' ports are not reachable here")
	}
	for {
		addr, err := s.opts.LB.InstanceAddr(ctx, peer.ep.vm, port)
		if err == nil {
			return addr, nil
		}
		select {
		case <-ctx.Done():
			return "", fmt.Errorf("%s port %d: %w", lastSeg(peer.Instance), port, err)
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// firewallAllowsFromLocked is firewallAllowsLocked for a source that is
// an address with network tags and a service account, which an ingress
// rule's sourceTags and sourceServiceAccounts match as well as its
// sourceRanges (https://docs.cloud.google.com/firewall/docs/firewalls:
// a rule with both source ranges and source tags matches either).
func (s *Server) firewallAllowsFromLocked(v vmNet, src string, tags []string, sa string, port int) bool {
	ip := net.ParseIP(src)
	var rules []fwRule
	for _, o := range s.firewallsOfLocked(v.network) {
		if str(o, "direction") == "EGRESS" || !appliesTo(o, v) {
			continue
		}
		p, _ := o["priority"].(float64)
		rules = append(rules, fwRule{o: o, prio: int(p), deny: len(sliceOf(o["denied"])) > 0})
	}
	sort.SliceStable(rules, func(i, j int) bool {
		if rules[i].prio != rules[j].prio {
			return rules[i].prio < rules[j].prio
		}
		return rules[i].deny && !rules[j].deny
	})
	inRanges := func(l []string, ip net.IP) bool {
		if ip == nil {
			return false
		}
		for _, r := range l {
			if _, n, err := net.ParseCIDR(r); err == nil && n.Contains(ip) {
				return true
			}
			if r == ip.String() {
				return true
			}
		}
		return false
	}
	for _, r := range rules {
		matched := inRanges(strsAny(r.o["sourceRanges"]), ip) || anyIn(tags, strsAny(r.o["sourceTags"])) ||
			(sa != "" && hasStr(strsAny(r.o["sourceServiceAccounts"]), sa))
		if !matched {
			continue
		}
		if dst := strsAny(r.o["destinationRanges"]); len(dst) > 0 && !inRanges(dst, net.ParseIP(v.ip)) {
			continue
		}
		entries := sliceOf(r.o["allowed"])
		if r.deny {
			entries = sliceOf(r.o["denied"])
		}
		for _, e := range entries {
			if protoPortMatch(objOf(e), port) {
				return !r.deny
			}
		}
	}
	return false
}
