package compute

import (
	"fmt"
	"net"
	"net/netip"
)

// Dual-stack Kubernetes Engine clusters' nodes and pods on IPv6 (#2483).
// On Google each node of a dual-stack cluster is a dual-stack VM of its
// subnet: it takes a /96 of the subnet's /64 as any dual-stack interface
// does, and each node's pods a /112 (kubernetes-engine/docs/concepts/alias-ips,
// read 2026-12-03: "the node's IPv6 address and all Pod IPv6 addresses
// originate from the node's designated /96 IPv6 address range", "A /112
// per-node range ... to use as a Pod IP address range for that node").
//
// Here a node takes its own /96 of the subnet (gkeNodeIPv6Locked), which
// it holds on vpc0 beside its IPv4 address, so VMs and other clusters'
// nodes reach it over IPv6 and it reaches the network's IPv6 load
// balancers through its relay (gkenoderelay.go). Its pods' /112s come
// from one /96 per cluster (kind's controller manager hands each node a
// /112 of the cluster's range, cluster.nodeMaskIPv6), which Compute
// Engine reserves for the cluster when it is made (ReservePodIPv6Range),
// so no later /96 of the subnet (an address, a VM's interface, another
// cluster's pods) overlaps it. The pods' /112 is therefore not of their
// own node's /96 (docs/gaps.md).

// ReservePodIPv6Range takes a free /96 of subnetwork's IPv6 range (a
// relative name) for cluster's pods, the same one again for the same
// cluster, and returns it as a prefix.
func (s *Server) ReservePodIPv6Range(cluster, subnetwork string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.gkePodV6[cluster]; ok && r[0] == subnetwork {
		return r[1] + "/96", nil
	}
	sub, ok := s.res[subnetwork]
	if !ok {
		return "", notFound(subnetwork)
	}
	_, base, err := net.ParseCIDR(str(sub, "ipv6CidrRange"))
	if err != nil {
		return "", fmt.Errorf("subnetwork %s has no IPv6 range", subnetwork)
	}
	a, err := s.freeV6Locked(sub, base, false)
	if err != nil {
		return "", err
	}
	if s.gkePodV6 == nil {
		s.gkePodV6 = map[string][2]string{}
	}
	s.gkePodV6[cluster] = [2]string{subnetwork, a}
	// Kept in the state file (#2485): after a restart no address, VM or
	// cluster takes it before the cluster's nodes are listed again.
	return a + "/96", s.saveLocked()
}

// ReleasePodIPv6Range frees a deleted cluster's pod /96 and its nodes'.
func (s *Server) ReleasePodIPv6Range(cluster string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.gkePodV6, cluster)
	for node, r := range s.gkeNodeV6 {
		if r[0] == cluster {
			delete(s.gkeNodeV6, node)
		}
	}
	_ = s.saveLocked()
}

// ReserveNodeIPv6Range takes a free /96 of a dual-stack cluster's subnet
// for its node (#2485), whose address the node takes and whose /112s its
// pods do, as on GKE; the same one again for the same node. The cluster
// has its pod range reserved (ReservePodIPv6Range).
func (s *Server) ReserveNodeIPv6Range(cluster, node string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.gkeNodeV6[node]; ok && r[0] == cluster {
		return r[1] + "/96", nil
	}
	c, ok := s.gkePodV6[cluster]
	if !ok {
		return "", fmt.Errorf("cluster %s has no IPv6 pod range", cluster)
	}
	sub, ok := s.res[c[0]]
	if !ok {
		return "", notFound(c[0])
	}
	_, base, err := net.ParseCIDR(str(sub, "ipv6CidrRange"))
	if err != nil {
		return "", fmt.Errorf("subnetwork %s has no IPv6 range", c[0])
	}
	a, err := s.freeV6Locked(sub, base, false)
	if err != nil {
		return "", err
	}
	if s.gkeNodeV6 == nil {
		s.gkeNodeV6 = map[string][2]string{}
	}
	s.gkeNodeV6[node] = [2]string{cluster, a}
	return a + "/96", s.saveLocked()
}

// ReleaseNodeIPv6Range frees a removed node's /96.
func (s *Server) ReleaseNodeIPv6Range(node string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.gkeNodeV6[node]; ok {
		delete(s.gkeNodeV6, node)
		_ = s.saveLocked()
	}
}

// gkeUsedV6Locked adds the nodes' IPv6 /96s and the clusters' pod /96s
// to used, as usedV6Locked keys them (each /96's first address).
func (s *Server) gkeUsedV6Locked(used map[string]bool) {
	for _, r := range s.gkePodV6 {
		used[r[1]] = true
	}
	for _, r := range s.gkeNodeV6 {
		used[r[1]] = true
	}
	for _, n := range s.gkeNodes {
		used[n.IP6] = true
		// A cluster's pod /96 again from its nodes' ranges: after a
		// restart, before the cluster's reservation is made again.
		if p, err := netip.ParsePrefix(n.PodRange6); err == nil && p.Addr().Is6() && p.Bits() >= 96 {
			if q, err := p.Addr().Prefix(96); err == nil {
				used[q.Addr().String()] = true
			}
		}
	}
}

// gkeNodeIPv6Locked is node n's IPv6 address on sub: cur when it has one,
// a free /96 of the subnet's IPv6 range for a dual-stack cluster's node
// (PodRange6 set) on a dual-stack subnet, else "". The old nodes' are
// kept out of the choice. A /96 chosen here, for a node with none
// reserved (a cluster made before #2485, whose pods keep kind's /112s of
// the cluster's /96), is reserved for the node as ReserveNodeIPv6Range
// would (#2495): it keeps its address across a restart and a listing it
// misses, until it is removed or its cluster deleted.
func (s *Server) gkeNodeIPv6Locked(n GKENode, sub obj, cur string, old map[string]*gkeNode) string {
	if n.PodRange6 == "" || str(sub, "ipv6CidrRange") == "" {
		return ""
	}
	// A node with its own /96 reserved (#2485): its pods' /112 is of it.
	if r, ok := s.gkeNodeV6[n.Name]; ok && r[0] == n.Cluster {
		return r[1]
	}
	a := cur
	if a == "" {
		_, base, err := net.ParseCIDR(str(sub, "ipv6CidrRange"))
		if err != nil {
			return ""
		}
		used := s.usedV6Locked()
		for _, o := range old {
			used[o.IP6] = true
		}
		for i := uint64(1); i < 1<<32 && a == ""; i++ {
			if c := v6Add(base.IP, i, 32).String(); !used[c] {
				a = c
			}
		}
	}
	if a != "" && n.Cluster != "" {
		if s.gkeNodeV6 == nil {
			s.gkeNodeV6 = map[string][2]string{}
		}
		s.gkeNodeV6[n.Name] = [2]string{n.Cluster, a}
		_ = s.saveLocked()
	}
	return a
}

// gkeNodeNICv6Locked makes nic, a dual-stack cluster's node's, dual-stack
// as nicV6Locked makes a VM's: its IPv6 address internal or, on an
// EXTERNAL subnet, external (DIRECT_IPV6).
func (s *Server) gkeNodeNICv6Locked(n *gkeNode, nic obj) {
	if n.IP6 == "" {
		return
	}
	sub := s.res[n.Subnetwork]
	access := str(sub, "ipv6AccessType")
	nic["stackType"], nic["ipv6AccessType"] = "IPV4_IPV6", access
	if access != "EXTERNAL" {
		nic["ipv6Address"], nic["internalIpv6PrefixLength"] = n.IP6, 96.0
		return
	}
	nic["ipv6AccessConfigs"] = []any{obj{"kind": "compute#accessConfig", "type": "DIRECT_IPV6", "name": "external-ipv6",
		"externalIpv6": n.IP6, "externalIpv6PrefixLength": 96.0, "networkTier": "PREMIUM"}}
}

// gkeNodeOwnsV6 is whether src is node n's IPv6 address or of its IPv6
// pod range.
func gkeNodeOwnsV6(n *gkeNode, src netip.Addr) bool {
	if !src.Is6() {
		return false
	}
	if n.IP6 != "" && src.String() == n.IP6 {
		return true
	}
	p, err := netip.ParsePrefix(n.PodRange6)
	return err == nil && p.Contains(src)
}
