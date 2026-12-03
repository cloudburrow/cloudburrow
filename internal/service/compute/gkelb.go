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
// connection a VM relays (vmrelay.go), and 127.0.0.1 for this machine's
// own, as the control plane's authorized networks see it (gkemasters.go).

// LBGKENodes reaches Kubernetes Engine nodes for the load balancers; an
// LBBackends that is one carries their traffic, and without it a node
// endpoint refuses every connection.
type LBGKENodes interface {
	// GKENodeDial connects to the node named node (its container) at its
	// own address: on the node port of the Service whose forwarding rule
	// rule (a relative name) has port, or on port itself when rule is ""
	// (a health check's probe).
	GKENodeDial(ctx context.Context, node, rule string, port int) (net.Conn, error)
	// GKERulePorts are the ports of the Service whose forwarding rule is
	// rule, nil for a rule that is no Service's: the ports its listeners
	// take, where the rule's portRange spans others or allPorts all.
	// It is called with the compute API's lock held.
	GKERulePorts(rule string) []int
}

// lbRulePortsLocked are the ports a load-balancing rule's listeners and
// the VMs' relays take: a Kubernetes Engine Service's own, or the rule's.
func (s *Server) lbRulePortsLocked(rel string, o obj) []int {
	if g, ok := s.opts.LB.(LBGKENodes); ok && s.opts.LB != nil {
		if p := g.GKERulePorts(rel); p != nil {
			return p
		}
	}
	return rulePorts(o)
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
	rule := ""
	if f != nil {
		s.mu.Lock()
		ok, rec := s.gkeNodeIngressLocked(ep.instance, *f)
		s.mu.Unlock()
		s.writeFirewallLog(rec)
		if !ok {
			return nil, errGKENodeFirewall
		}
		rule = f.rule
	}
	d, ok := s.opts.LB.(LBGKENodes)
	if !ok || s.opts.LB == nil {
		return nil, errors.New("no path to Kubernetes Engine nodes on this machine")
	}
	return d.GKENodeDial(ctx, ep.node, rule, port)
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
