package compute

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"
)

// PodNetwork is the network (projects/P/global/networks/N) of the VM whose
// pod, in the instance's cluster, has ip, as its guest last reported it
// (vpc.go): Cloud DNS (#2350) answers a VM's query, which its cluster's
// CoreDNS forwards with the pod's address, from the private zones of that
// network. False for an address no running VM's pod has reported lately.
func (s *Server) PodNetwork(ip net.IP) (string, bool) {
	v, ok := s.PodVM(ip)
	return v.Network, ok
}

// PodVMInfo is the VM whose pod has an address.
type PodVMInfo struct {
	Network, Name, Zone, Project, ID string
	// IPv6Only is a VM whose primary interface is IPv6-only.
	IPv6Only bool
}

// PodVM is the VM whose pod, in the instance's cluster, has ip.
func (s *Server) PodVM(ip net.IP) (PodVMInfo, bool) {
	if ip == nil {
		return PodVMInfo{}, false
	}
	want := ip.String()
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.opts.Now()
	for rel, p := range s.pods {
		if p.ip != want || now.Sub(p.seen) >= podFresh {
			continue
		}
		inst, ok := s.res[rel]
		if !ok || !strings.Contains(rel, "/instances/") {
			continue
		}
		if v, ok := vmNetAny(rel, inst); ok {
			return PodVMInfo{Network: v.network, Name: v.name, Zone: v.zone, Project: v.project, ID: str(inst, "id"),
				IPv6Only: s.podIPv6OnlyLocked(rel, inst)}, true
		}
	}
	return PodVMInfo{}, false
}

// DNSForwardingSource is an address of the range Cloud DNS's forwarded
// queries to private targets come from, "35.199.192.0/19"
// (dns/docs/zones/zones-overview, read 2026-12-01), which the network's
// firewall rules must allow on port 53.
const DNSForwardingSource = "35.199.192.1"

// ErrNoDNSTarget is a private forwarding target no running VM of the
// network has.
var ErrNoDNSTarget = errors.New("no running VM of the network has the address")

// DNSTargetDial connects over TCP to port 53 of the running VM of network
// (projects/P/global/networks/N) whose interface has ip, or of a network
// across an ESTABLISHED Cloud VPN tunnel of it (#2383) that routes
// 35.199.192.0/19 back: a Cloud DNS forwarding zone's or alternative name
// server's private target (#2350),
// reached as the load balancers reach an instance, once the network's
// firewall rules let 35.199.192.0/19 in on the port.
func (s *Server) DNSTargetDial(ctx context.Context, network, ip string) (net.Conn, error) {
	return s.DNSTargetDialFrom(ctx, network, ip, DNSForwardingSource)
}

// DNSTargetDialFrom is DNSTargetDial from source: an outbound endpoint's
// address (#2350, round 3), which the target's firewall rules must allow
// instead of 35.199.192.0/19.
func (s *Server) DNSTargetDialFrom(ctx context.Context, network, ip, source string) (net.Conn, error) {
	if source == "" {
		source = DNSForwardingSource
	}
	s.mu.Lock()
	var rels []string
	for rel := range s.res {
		if strings.Contains(rel, "/instances/") && strings.Count(rel, "/") == 5 {
			rels = append(rels, rel)
		}
	}
	sort.Strings(rels)
	var ep lbEndpoint
	found := false
	if !s.hasVMAddrLocked(rels, network, ip) {
		// Across a Cloud VPN tunnel of the network (#2383, vpnpath.go): a
		// VM of the peer network, which routes 35.199.192.0/19 back.
		if pnw, ok := s.vpnTargetNetworkLocked(Rel(network, ""), ip); ok {
			network = pnw
		} else if tunnel, ok := s.vpnSiteTargetLocked(Rel(network, ""), ip); ok && source == DNSForwardingSource {
			// On an on-premises network across an IPsec tunnel (round 2,
			// vpnipsec.go): from the tunnel's endpoint, whose answer
			// comes back only if the site routes 35.199.192.0/19 through
			// a tunnel of the network.
			s.mu.Unlock()
			return s.dialSiteTarget(ctx, tunnel, ip)
		}
	}
	for _, rel := range rels {
		o := s.res[rel]
		for i, n := range sliceOf(o["networkInterfaces"]) {
			nic := objOf(n)
			if str(nic, "networkIP") != ip || Rel(str(nic, "network"), "") != Rel(network, "") {
				continue
			}
			v, ok := vmNetOf(rel, o)
			if !ok || !v.running {
				continue
			}
			if i > 0 {
				// The rules of the interface's own network.
				v.network, v.ip = str(nic, "network"), ip
			}
			if !s.firewallAllowsLocked(v, source, 53) {
				s.mu.Unlock()
				return nil, fmt.Errorf("the firewall rules of %s do not allow %s on port 53", lastSeg(network), source)
			}
			ep, found = s.instanceEndpointLocked(rel, 0, "")
			break
		}
		if found {
			break
		}
	}
	var ilb lbEndpoint
	isILB := false
	if !found {
		// An internal passthrough Network Load Balancer's forwarding rule
		// (#2350, round 4): one of its backend VMs.
		var err error
		ilb, isILB, err = s.ilbDNSBackendLocked(network, ip, source)
		if err != nil {
			s.mu.Unlock()
			return nil, err
		}
	}
	s.mu.Unlock()
	if isILB {
		if s.opts.LB == nil {
			return nil, errors.New("instances' ports are not reachable here")
		}
		return s.dialILBDNS(ctx, ilb)
	}
	if !found || !ep.hasVM {
		return nil, ErrNoDNSTarget
	}
	if s.opts.LB == nil {
		return nil, errors.New("instances' ports are not reachable here")
	}
	// To the target's own address, as Google sends it: a DNS server may
	// listen on its interface's address alone, which the load balancers'
	// tunnel to the instance's loopback would not reach.
	if d, ok := s.opts.LB.(InstanceDialer); ok {
		return d.InstanceDial(ctx, ep.vm, net.JoinHostPort(ip, "53"))
	}
	for {
		addr, err := s.opts.LB.InstanceAddr(ctx, ep.vm, 53)
		if err == nil {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", addr)
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// InstanceDialer is LBBackends that also connects, over TCP, from inside
// a running instance to an address of its own (host:port): a Cloud DNS
// private forwarding target is reached at the VM's address.
type InstanceDialer interface {
	InstanceDial(ctx context.Context, vm VMSpec, addr string) (net.Conn, error)
}

// DNSResolverAddress is a server policy's inbound forwarding entry point:
// an address of purpose DNS_RESOLVER in a subnet.
type DNSResolverAddress struct {
	Network, Subnetwork, Region, Address, Name string
}

// dnsResolverPrefix starts the entry points' address names. Google's are
// not documented (UNVERIFIED, re-read 2026-12-01:
// https://docs.cloud.google.com/dns/docs/policies).
const dnsResolverPrefix = "dns-forwarding-"

// SetDNSResolverAddresses keeps one DNS_RESOLVER address in each subnet
// of networks (relative names), "sourced from the primary IPv4 address
// range of every subnet ... Subnets with a specific --purpose ... are
// excluded" (dns/docs/server-policies-overview, read 2026-12-01), and
// releases the entry points of every other network. It returns them.
func (s *Server) SetDNSResolverAddresses(networks []string) []DNSResolverAddress {
	want := map[string]bool{}
	for _, n := range networks {
		want[Rel(n, "")] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	defer func() {
		if changed {
			_ = s.saveLocked()
		}
	}()
	have := map[string]string{} // subnet -> address rel
	for k, a := range s.res {
		if !strings.Contains(k, "/addresses/") || str(a, "purpose") != "DNS_RESOLVER" || !strings.HasPrefix(lastSeg(k), dnsResolverPrefix) {
			continue
		}
		if _, ok := s.res[str(a, "subnetwork")]; !ok || !want[Rel(str(a, "network"), "")] {
			delete(s.res, k)
			changed = true
			continue
		}
		have[str(a, "subnetwork")] = k
	}
	var subs []string
	for k, o := range s.res {
		if !strings.Contains(k, "/subnetworks/") || strings.Count(k, "/") != 5 || !want[Rel(str(o, "network"), "")] {
			continue
		}
		if p := str(o, "purpose"); p != "" && p != "PRIVATE" {
			continue
		}
		if str(o, "stackType") == "IPV6_ONLY" || str(o, "ipCidrRange") == "" {
			continue
		}
		subs = append(subs, k)
	}
	sort.Strings(subs)
	var out []DNSResolverAddress
	for _, sub := range subs {
		so := s.res[sub]
		parts := strings.Split(sub, "/")
		project, region := parts[1], parts[3]
		rel, ok := have[sub]
		if !ok {
			n, ok := ParseCIDR(str(so, "ipCidrRange"))
			if !ok {
				continue
			}
			used := s.usedInSubnetLocked(sub)
			ip := ""
			for c := ip4(n.IP) + 2; n.Contains(fromU32(c)); c++ {
				cand := fromU32(c)
				if !reservedAddr(n, cand) && used[cand.String()] == "" {
					ip = cand.String()
					break
				}
			}
			if ip == "" {
				continue
			}
			name := dnsResolverPrefix + strings.ReplaceAll(ip, ".", "-")
			rel = "projects/" + project + "/regions/" + region + "/addresses/" + name
			s.res[rel] = norm(obj{"kind": "compute#address", "name": name, "selfLink": rel, "addressType": "INTERNAL", "status": "IN_USE",
				"purpose": "DNS_RESOLVER", "address": ip, "region": "projects/" + project + "/regions/" + region,
				"subnetwork": sub, "network": str(so, "network"), "id": newID(), "creationTimestamp": s.stamp(),
				"labelFingerprint": labelFingerprint(nil)})
			changed = true
		}
		a := s.res[rel]
		out = append(out, DNSResolverAddress{Network: Rel(str(a, "network"), ""), Subnetwork: sub, Region: region, Address: str(a, "address"), Name: lastSeg(rel)})
	}
	return out
}

// hasVMAddrLocked is whether a VM of rels has ip on an interface of
// network.
func (s *Server) hasVMAddrLocked(rels []string, network, ip string) bool {
	for _, rel := range rels {
		for _, n := range sliceOf(s.res[rel]["networkInterfaces"]) {
			if nic := objOf(n); str(nic, "networkIP") == ip && Rel(str(nic, "network"), "") == Rel(network, "") {
				return true
			}
		}
	}
	return false
}
