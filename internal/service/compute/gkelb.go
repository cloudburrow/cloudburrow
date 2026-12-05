package compute

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sort"
	"strconv"
	"strings"
)

// Kubernetes Engine's LoadBalancer Services on the load balancers' data
// path (#2365, round 4). On Google a cluster's nodes are Compute Engine
// VMs, so GKE's load balancer controllers put them in a passthrough
// Network Load Balancer's backends as any VM: a target pool's instances,
// an unmanaged instance group's members (k8s-ig--CLUSTER-ID), or a
// GCE_VM_IP network endpoint group's endpoints
// (kubernetes-engine/docs/concepts/service-load-balancer, read
// 2026-12-02). Here a node's instance is a Kubernetes Engine node
// (gkenodes.go), which those collections take as an instance of the
// project (instanceObjLocked), and which the load balancers send to as an
// endpoint of kind gkenode:
//
//   - a connection reaches the node's own address, on the Service's node
//     port for the rule's port, where kube-proxy takes it to a serving pod
//     as it takes one sent to the load balancer's address on Google
//     (LBGKENodes, cmd/cloudburrow's gkeservicelb.go);
//   - the node's ingress firewall decides it first, as the node decides a
//     packet of a passthrough load balancer on Google, whose destination
//     is the forwarding rule's address and whose source the client's
//     (firewall/docs/firewalls, "Ingress rules apply to ... the load
//     balancer's IP address"): GKE's k8s-fw-* and k8s2-* rules, whose
//     destinationRanges are that address, are evaluated here, with the
//     rest of the node's rules and firewall policies, and a logged rule
//     writes its record. A denied connection is closed and tried on no
//     other node, as the packet is dropped on Google;
//   - a health check's probes come from Google's probe ranges to the
//     forwarding rule's address, on the health check's port (kube-proxy's
//     10256, or the Service's healthCheckNodePort).
//
// The client a node's rules see is the VM's internal address for a
// connection a VM relays (vmrelay.go), a pod's or node's of another
// cluster for one a Kubernetes Engine node relays (gkenoderelay.go), and
// 127.0.0.1 for this machine's own, as the control plane's authorized
// networks see it (gkemasters.go). The pods see the same client as the
// connection's source, as a passthrough load balancer keeps it (#2365,
// round 5): GKENodeDial and GKENodeUDP send from it inside the node, so
// kube-proxy keeps it for an externalTrafficPolicy Local Service and
// masquerades it for a Cluster one, as on Google; this machine's own
// connections, whose 127.0.0.1 is no address on the wire, come from the
// node's.

// LBGKENodes reaches Kubernetes Engine nodes for the load balancers; an
// LBBackends that is one carries their traffic, and without it a node
// endpoint refuses every connection.
type LBGKENodes interface {
	// GKENodeDial connects to the node named node (its container) at its
	// own address: on the node port of the Service whose forwarding rule
	// rule (a relative name) has TCP port, or on port itself when rule is
	// "" (a health check's probe). src is the client, which the pods see
	// as the connection's source (#2365, round 5) when it is an address
	// of the network; an invalid one (a health check's, this machine's
	// 127.0.0.1) leaves the node's own.
	GKENodeDial(ctx context.Context, node, rule string, port int, src netip.AddrPort) (net.Conn, error)
	// GKENodeUDP is a datagram channel to the node's address on the node
	// port of the Service whose forwarding rule rule has UDP port, from
	// src as GKENodeDial's.
	GKENodeUDP(ctx context.Context, node, rule string, port int, src netip.AddrPort) (DatagramConn, error)
	// GKERulePorts are the TCP and UDP ports of the Service whose
	// forwarding rule is rule, both nil for a rule that is no Service's:
	// the ports its listeners take, where the rule's portRange spans
	// others or allPorts all (a mixed-protocol Service's L3_DEFAULT rule
	// takes both). It is called with the compute API's lock held.
	GKERulePorts(rule string) (tcp, udp []int)
}

// rulePort is one port a rule's listeners take, and its protocol.
type rulePort struct {
	port int
	udp  bool
}

// lbRulePortsLocked are the ports and protocols a load-balancing rule's
// listeners and the VMs' relays take: a Kubernetes Engine Service's own,
// or the rule's in its protocol. An L3_DEFAULT rule that is no Service's
// takes the ports its network's ingress allow rules name
// (lbl3default.go, #2427).
func (s *Server) lbRulePortsLocked(rel string, o obj) []rulePort {
	kind := s.ruleKindLocked(o)
	var out []rulePort
	if g, ok := s.opts.LB.(LBGKENodes); ok && s.opts.LB != nil {
		tcp, udp := g.GKERulePorts(rel)
		if tcp != nil || udp != nil {
			if kind != "udp" {
				for _, p := range tcp {
					out = append(out, rulePort{port: p})
				}
			}
			if kind == "udp" || kind == "l3" {
				for _, p := range udp {
					out = append(out, rulePort{port: p, udp: true})
				}
			}
			return out
		}
	}
	if kind == "l3" {
		return s.l3DefaultPortsLocked(rel, o)
	}
	for _, p := range rulePorts(o) {
		out = append(out, rulePort{port: p, udp: kind == "udp"})
	}
	return out
}

// errGKENodeFirewall is a connection a node's ingress firewall denied.
var errGKENodeFirewall = errors.New("the node's firewall denied the connection")

// l4Flow is a passthrough load balancer's connection as a backend's
// firewall sees it: its client (src), the forwarding rule's address and
// port (dst), the protocol (tcp, udp) and the rule (a relative name).
type l4Flow struct {
	rule     string
	src, dst netip.AddrPort
	proto    string
}

// flowOf is c's flow to rule's port, from the rule's address.
func (s *Server) flowOf(rule string, ro obj, c net.Conn, port int, proto string) *l4Flow {
	f := &l4Flow{rule: rule, proto: proto}
	if a, err := netip.ParseAddrPort(c.RemoteAddr().String()); err == nil {
		f.src = netip.AddrPortFrom(a.Addr().Unmap(), a.Port())
	}
	ip := strings.TrimSuffix(str(ro, "IPAddress"), "/96")
	if a, err := netip.ParseAddr(ip); err == nil {
		f.dst = netip.AddrPortFrom(a.Unmap(), uint16(port))
	}
	return f
}

// udpFlowOf is a UDP flow from src to rule's port, at the rule's address.
func (s *Server) udpFlowOf(rule string, ro obj, src net.Addr, port int) *l4Flow {
	f := &l4Flow{rule: rule, proto: "udp"}
	if a, err := netip.ParseAddrPort(src.String()); err == nil {
		f.src = netip.AddrPortFrom(a.Addr().Unmap(), a.Port())
	}
	if a, err := netip.ParseAddr(strings.TrimSuffix(str(ro, "IPAddress"), "/96")); err == nil {
		f.dst = netip.AddrPortFrom(a.Unmap(), uint16(port))
	}
	return f
}

// instanceObjLocked is the instance rel: a VM's record, or a Kubernetes
// Engine node's instance, which load balancers' backends take as one.
func (s *Server) instanceObjLocked(rel string) (obj, bool) {
	if o, ok := s.res[rel]; ok {
		return o, true
	}
	if n, ok := s.gkeNodes[rel]; ok {
		return s.gkeNodeObjLocked(n), true
	}
	return nil, false
}

// gkeNodeEndpointLocked is the node n (instance rel) as an endpoint on
// port.
func (s *Server) gkeNodeEndpointLocked(rel string, n *gkeNode, port int, group string) lbEndpoint {
	v, _ := vmNetOf(rel, s.gkeNodeObjLocked(n))
	return lbEndpoint{id: rel + ":" + strconv.Itoa(port), group: group, kind: "gkenode", instance: rel, running: true,
		ip: n.IP, port: port, vmNet: v, node: n.Name}
}

// gkeNodeIngressLocked decides f's arrival at the node instance rel under
// its ingress firewall, and returns the record a logged deciding rule
// writes.
func (s *Server) gkeNodeIngressLocked(rel string, f l4Flow) (bool, *FirewallLogEntry) {
	n, ok := s.gkeNodes[rel]
	if !ok || !f.src.IsValid() || !f.dst.IsValid() {
		return false, nil
	}
	if f.dst.Addr().Is6() && f.src.Addr().Is4() && f.src.Addr().IsLoopback() {
		// This machine's own client of an IPv6 rule (#2426), whose
		// listener takes it over IPv4 loopback, is its IPv6 loopback to
		// the IPv6 firewall rules: no IPv4 source reaches an IPv6
		// address on Google.
		f.src = netip.AddrPortFrom(netip.IPv6Loopback(), f.src.Port())
	}
	inst := s.gkeNodeObjLocked(n)
	self, ok := vmNetOf(rel, inst)
	if !ok {
		return false, nil
	}
	tags, sa := s.sourceIdentityLocked(self.network, f.src.Addr())
	d := fwDecide(s.fwStagesLocked(self, "INGRESS", nil), "INGRESS",
		fwConn{src: f.src.Addr(), dst: f.dst.Addr(), proto: f.proto, port: int(f.dst.Port()), tags: tags, sa: sa})
	switch {
	case d.vpc != nil:
		return d.allow, s.firewallLogLocked(inst, self, *d.vpc, "INGRESS", f.src, f.dst, f.proto)
	case d.rule != nil:
		return d.allow, s.policyLogLocked(inst, self, d.stage, d.rule, "INGRESS", f.src, f.dst, f.proto)
	}
	return d.allow, nil
}

// sourceIdentityLocked are the network tags and service account of the
// running VM of network whose internal address is ip, which ingress
// rules' sourceTags and sourceServiceAccounts match; none for any other
// source.
func (s *Server) sourceIdentityLocked(network string, ip netip.Addr) ([]string, string) {
	for k, o := range s.res {
		if !strings.Contains(k, "/instances/") {
			continue
		}
		v, ok := vmNetOf(k, o)
		if ok && v.network == network && v.ip == ip.String() {
			return v.tags, v.sa
		}
	}
	return nil, ""
}

// dialGKENode connects to the node endpoint ep for f (nil for a health
// check's probe, which dials port itself), after the node's firewall
// admits f.
func (s *Server) dialGKENode(ctx context.Context, ep lbEndpoint, f *l4Flow, port int) (net.Conn, error) {
	rule, src := "", netip.AddrPort{}
	if f != nil {
		if err := s.gkeNodeAdmit(ep, *f); err != nil {
			return nil, err
		}
		rule, src = f.rule, f.src
	}
	d, ok := s.opts.LB.(LBGKENodes)
	if !ok || s.opts.LB == nil {
		return nil, errors.New("no path to Kubernetes Engine nodes on this machine")
	}
	return d.GKENodeDial(ctx, ep.node, rule, port, src)
}

// gkeNodeAdmit decides f at the node endpoint ep under the node's ingress
// firewall, writing the deciding rule's log record.
func (s *Server) gkeNodeAdmit(ep lbEndpoint, f l4Flow) error {
	s.mu.Lock()
	ok, rec := s.gkeNodeIngressLocked(ep.instance, f)
	s.mu.Unlock()
	s.writeFirewallLog(rec)
	if !ok {
		return errGKENodeFirewall
	}
	return nil
}

// udpGKENode opens f's datagram channel to the node endpoint ep on port
// (#2365, round 5), after the node's firewall admits f: the node's
// address on the Service's UDP node port, from the client.
func (s *Server) udpGKENode(ctx context.Context, ep lbEndpoint, f *l4Flow, port int) (DatagramConn, error) {
	if f == nil {
		return nil, errors.New("a UDP flow to a Kubernetes Engine node needs its client")
	}
	if err := s.gkeNodeAdmit(ep, *f); err != nil {
		return nil, err
	}
	d, ok := s.opts.LB.(LBGKENodes)
	if !ok || s.opts.LB == nil {
		return nil, errors.New("no path to Kubernetes Engine nodes on this machine")
	}
	return d.GKENodeUDP(ctx, ep.node, f.rule, port, f.src)
}

// lbRuleAddressesLocked are the addresses of the forwarding rules whose
// backend service or target is target, which a passthrough load
// balancer's health check probes are sent to.
func (s *Server) lbRuleAddressesLocked(target string) []string {
	var out []string
	for _, o := range s.res {
		if str(o, "kind") != "compute#forwardingRule" || (str(o, "backendService") != target && str(o, "target") != target) {
			continue
		}
		if ip := strings.TrimSuffix(str(o, "IPAddress"), "/96"); ip != "" {
			out = append(out, ip)
		}
	}
	sort.Strings(out)
	return out
}

// gkeProbesAllowedLocked is whether every probe source reaches the node
// endpoint ep's port at one of the addresses its probes are sent to
// (vips, the node's own when there is none).
func (s *Server) gkeProbesAllowedLocked(ep lbEndpoint, port int, sources, vips []string) bool {
	if len(vips) == 0 {
		vips = []string{ep.ip}
	}
	for _, vip := range vips {
		dst, err := netip.ParseAddr(vip)
		if err != nil {
			continue
		}
		all := true
		for _, src := range sources {
			a, err := netip.ParseAddr(src)
			if err != nil || !fwDecide(s.fwStagesLocked(ep.vmNet, "INGRESS", nil), "INGRESS",
				fwConn{src: a, dst: dst, proto: "tcp", port: port}).allow {
				all = false
				break
			}
		}
		if all {
			return true
		}
	}
	return false
}
