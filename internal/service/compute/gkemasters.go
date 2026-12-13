package compute

import (
	"fmt"
	"net/netip"
	"sort"
	"strings"
)

// Kubernetes Engine's control planes on their clusters' VPC networks
// (#2365, round 3). A private cluster's control plane answers on its
// private endpoint from inside the network
// (kubernetes-engine/docs/concepts/network-isolation, re-read 2026-12-02):
//   - one with a control plane /28 is reached over VPC Network Peering:
//     the network gets GKE's peering (its name the cluster's
//     privateClusterConfig.peeringName, its peer a network of Google's,
//     ACTIVE, exchanging subnet routes) and the /28 is on-link for the
//     network's VMs and nodes;
//   - one without is Private Service Connect based: its private endpoint
//     is an address of its subnet (ReserveControlPlaneAddress).
//
// Here the control plane is the cluster's kind control plane container
// (cmd/cloudburrow/computegkenodes.go), which joins the network's VXLAN
// segment as a node does, with the private endpoint as its address, and
// takes HTTPS on 443 there (redirected to its API server). Its table
// (gkeMasterNFT) admits only what Google lets reach the private endpoint:
// the network's addresses in the cluster's region (every region with
// global access), or, with authorized networks enforced on it, the
// cluster's own ranges and the authorized blocks; and, when this
// machine may not reach the public endpoint (authorized networks without
// 127.0.0.1, or the private endpoint on), new connections from the host
// to the API server's public ports are dropped. The network's firewall
// still decides the VMs' and nodes' side (their egress rules).

// GKEMaster is a cluster's control plane as a member of its network.
type GKEMaster struct {
	// Cluster is projects/P/locations/L/clusters/C; Project its project.
	Cluster, Project string
	// Network and Subnetwork are the cluster's (relative names).
	Network, Subnetwork string
	// Container is the control plane's container; Underlay its address
	// on Docker's network; HostGateway the address this machine's
	// connections through published ports come from.
	Container, Underlay, HostGateway string
	// IP is the private endpoint, "" for a cluster without one.
	IP string
	// Range is a peering cluster's /28 and Peering its peering's name;
	// both "" for a Private Service Connect one.
	Range, Peering string
	// Region is the cluster's; GlobalAccess its control plane global
	// access.
	Region       string
	GlobalAccess bool
	// Enforce is authorized networks enforced on the private endpoint,
	// Authorized their blocks and ClusterRanges the cluster's own ranges
	// (always admitted when enforced).
	Enforce                   bool
	Authorized, ClusterRanges []string
	// PublicHost is whether this machine reaches the public endpoint.
	PublicHost bool
	// Node is the name of the node whose container the control plane's
	// is (an Autopilot cluster's), "" for none.
	Node string
}

// masterRel is a control plane's key among the network's members.
func masterRel(cluster string) string { return "gke-masters/" + cluster }

// googlePeerNetwork is the network of Google's a cluster's peering is
// with, as Google's peerings show it
// (projects/gke-prod-REGION-HASH/global/networks/gke-nHASH-net;
// UNVERIFIED, re-read 2026-12-02: Google documents no form).
func googlePeerNetwork(m *GKEMaster) string {
	h := strings.TrimSuffix(strings.TrimPrefix(m.Peering, "gke-"), "-peer")
	if i := strings.Index(h, "-"); i > 0 {
		h = h[:i]
	}
	return "https://www.googleapis.com/compute/v1/projects/gke-prod-" + m.Region + "-" + shortID(m.Cluster) + "/global/networks/gke-" + h + "-net"
}

// shortID is four hex digits of a hash of s.
func shortID(s string) string { return gkeNodeID(s)[:4] }

// ReserveControlPlaneAddress takes a free address of subnetwork for a
// Private Service Connect based cluster's private endpoint, the same
// again for the same cluster.
func (s *Server) ReserveControlPlaneAddress(cluster, subnetwork string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.gkeReserved[cluster]; ok && r[0] == subnetwork {
		return r[1], nil
	}
	if _, ok := s.res[subnetwork]; !ok {
		return "", notFound(subnetwork)
	}
	ip := s.gkeNodeIPLocked(subnetwork)
	if ip == "" {
		return "", fmt.Errorf("subnetwork %s has no free address", subnetwork)
	}
	if s.gkeReserved == nil {
		s.gkeReserved = map[string][2]string{}
	}
	s.gkeReserved[cluster] = [2]string{subnetwork, ip}
	return ip, nil
}

// ReleaseControlPlaneAddress frees a cluster's endpoint address.
func (s *Server) ReleaseControlPlaneAddress(cluster string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.gkeReserved, cluster)
}

// gkeReservedInLocked adds the endpoint addresses of sub to used.
func (s *Server) gkeReservedInLocked(sub string, used map[string]string) {
	for c, r := range s.gkeReserved {
		if r[0] == sub {
			used[r[1]] = masterRel(c)
		}
	}
}

// gkePeeringMark marks the peerings SetGKEMasters makes on a network,
// with the cluster's name (never returned: render drops "_" fields).
const gkePeeringMark = "_gkeCluster"

// SetGKEMasters replaces the control planes with ms: each one's network
// gets its peering (a peering cluster's), and loses those of the
// clusters no longer listed; a Private Service Connect one keeps its
// address reserved.
func (s *Server) SetGKEMasters(ms []GKEMaster) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.gkeMasters
	s.gkeMasters = map[string]*GKEMaster{}
	if s.pods == nil {
		s.pods = map[string]podSeen{}
	}
	now := s.opts.Now()
	for i := range ms {
		m := ms[i]
		if _, ok := s.res[m.Network]; !ok {
			continue
		}
		s.gkeMasters[m.Cluster] = &m
		if m.IP != "" && m.Range == "" && m.Subnetwork != "" {
			if s.gkeReserved == nil {
				s.gkeReserved = map[string][2]string{}
			}
			if _, ok := s.gkeReserved[m.Cluster]; !ok {
				// Its address, again after a restart.
				s.gkeReserved[m.Cluster] = [2]string{m.Subnetwork, m.IP}
			}
		}
		if m.Underlay != "" {
			s.pods[masterRel(m.Cluster)] = podSeen{ip: m.Underlay, seen: now}
		}
	}
	for c := range old {
		if _, ok := s.gkeMasters[c]; !ok {
			delete(s.pods, masterRel(c))
		}
	}
	if s.syncGKEPeeringsLocked() {
		_ = s.saveLocked()
	}
}

// syncGKEPeeringsLocked makes each network's GKE peerings those of its
// peering clusters, and reports whether one changed.
func (s *Server) syncGKEPeeringsLocked() bool {
	want := map[string]map[string]*GKEMaster{}
	for _, m := range s.gkeMasters {
		if m.Peering == "" || m.Range == "" {
			continue
		}
		if want[m.Network] == nil {
			want[m.Network] = map[string]*GKEMaster{}
		}
		want[m.Network][m.Peering] = m
	}
	changed := false
	for k, o := range s.res {
		if !strings.Contains(k, "/global/networks/") || strings.Count(k, "/") != 4 {
			continue
		}
		changedHere := false
		var out []any
		have := map[string]bool{}
		for _, e := range s.peeringsLocked(o) {
			p, _ := e.(map[string]any)
			if _, mine := p[gkePeeringMark]; mine {
				if _, keep := want[k][str(p, "name")]; !keep {
					changedHere = true
					continue
				}
				have[str(p, "name")] = true
			}
			out = append(out, e)
		}
		for name, m := range want[k] {
			if have[name] {
				continue
			}
			out = append(out, obj{"name": name, "network": googlePeerNetwork(m), "state": "ACTIVE",
				"stateDetails": s.peeringStamp() + ": Connected.", "autoCreateRoutes": true, "exchangeSubnetRoutes": true,
				"exportCustomRoutes": false, "importCustomRoutes": false, "exportSubnetRoutesWithPublicIp": true,
				"importSubnetRoutesWithPublicIp": false, "stackType": "IPV4_ONLY", gkePeeringMark: m.Cluster})
			changedHere = true
		}
		if changedHere {
			changed = true
			if len(out) == 0 {
				delete(o, "peerings")
			} else {
				sort.SliceStable(out, func(i, j int) bool { return str(objOf(out[i]), "name") < str(objOf(out[j]), "name") })
				o["peerings"] = out
			}
		}
	}
	return changed
}

// isGKEPeering is whether a peering is GKE's (SetGKEMasters'), whose peer
// network is Google's and not one of this instance's.
func isGKEPeering(p map[string]any) bool {
	_, ok := p[gkePeeringMark]
	return ok
}

// gkeMasterVMNetsLocked are the control planes with a private endpoint
// as members of their networks (but those that are a node's too, whose
// node is the member).
func (s *Server) gkeMasterVMNetsLocked() []vmNet {
	var out []vmNet
	for c, m := range s.gkeMasters {
		if m.IP == "" {
			continue
		}
		v := vmNet{rel: masterRel(c), name: "gke-master", zone: m.Region + "-a", project: m.Project,
			network: m.Network, ip: m.IP, running: true, master: true}
		if m.Node != "" {
			// An Autopilot node's second address on its vpc0: the node's
			// MAC.
			n := s.gkeNodeNamedLocked(m.Cluster, m.Node)
			if n == nil || n.IP == "" {
				continue
			}
			v.hw = macOf(n.IP)
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].rel < out[j].rel })
	return out
}

// gkeMasterRangesLocked are the peering control planes' /28s on reach's
// networks, on-link as the peering's exchanged subnet routes.
func (s *Server) gkeMasterRangesLocked(reach map[string]bool) []string {
	var out []string
	for _, m := range s.gkeMasters {
		if m.Range != "" && m.IP != "" && reach[m.Network] {
			out = append(out, m.Range)
		}
	}
	sort.Strings(out)
	return out
}

// GKEMasterConfig is the control plane container's configuration, in the
// node script's format (cmd/cloudburrow/computegkenodes.go): its segment,
// routes and peers when it has a private endpoint, and its table. ok is
// false for a cluster SetGKEMasters does not hold, or whose control
// plane is a node's (whose GKENodeConfig carries it).
func (s *Server) GKEMasterConfig(cluster string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.gkeMasters[cluster]
	if !ok || m.Node != "" {
		return "", false
	}
	var b strings.Builder
	if m.IP != "" {
		self := vmNet{rel: masterRel(cluster), name: "gke-master", zone: m.Region + "-a", project: m.Project, network: m.Network, ip: m.IP, master: true}
		nw, ok := s.res[m.Network]
		if !ok {
			return "", false
		}
		reach := map[string]bool{m.Network: true}
		_, reachable := s.vpcPeersLocked(m.Network, reach)
		subnets, _ := s.vpcSubnetsLocked(m.Network, reach)
		mtu := 1460
		if v, ok := nw["mtu"].(float64); ok && v > 0 {
			mtu = int(v)
		}
		fmt.Fprintf(&b, "vni %d\nmtu %d\naddr %s\nmac %s\n", vniOf(s.segmentIDLocked(m.Network, str(nw, "id"))), mtu, m.IP, self.mac())
		for _, c := range subnets {
			fmt.Fprintf(&b, "route %s\n", c)
		}
		b.WriteString(s.gkePodRoutesLocked(self, reach, cluster))
		// A peering cluster's control plane reaches its own nodes from
		// its range (#2563): its own nodes' pod ranges for what it sends
		// (gkeMasterToNodesNFT marks it), and nothing else.
		if m.Range != "" {
			for _, n := range s.gkeMasterNodesLocked(m) {
				if n.PodRange != "" {
					fmt.Fprintf(&b, "cproute %s %s\n", n.PodRange, n.IP)
				}
			}
		}
		now := s.opts.Now()
		for _, p := range reachable {
			if p.rel == self.rel || !p.running || p.ip == "" {
				continue
			}
			if pod, ok := s.pods[p.rel]; ok && now.Sub(pod.seen) < podFresh {
				fmt.Fprintf(&b, "peer %s %s %s\n", p.ip, p.mac(), pod.ip)
			}
		}
	}
	b.WriteString("nft\n")
	var t strings.Builder
	t.WriteString("table inet cloudburrow {\n")
	gkeMasterChainsNFT(&t, m, s.gkeMasterBaseLocked(m))
	if m.IP != "" && m.Range != "" {
		gkeMasterToNodesNFT(&t, m, s.gkeMasterNodesLocked(m))
	}
	t.WriteString("  chain input {\n    type filter hook input priority filter; policy accept;\n")
	gkeMasterGateNFT(&t, m)
	t.WriteString("    iifname != \"vpc0\" accept\n    ct state established,related accept\n    ct state invalid drop\n")
	if m.IP != "" {
		fmt.Fprintf(&t, "    ip daddr %s jump gke-master\n", m.IP)
	}
	t.WriteString("    counter drop comment \"nothing else on the network\"\n  }\n}\n")
	b.WriteString(t.String())
	return b.String(), true
}

// gkeMasterNodesLocked are the cluster's nodes on its network (an address
// there and on Docker's network), sorted by name.
func (s *Server) gkeMasterNodesLocked(m *GKEMaster) []*gkeNode {
	var out []*gkeNode
	for _, n := range s.gkeNodes {
		if n.Cluster == m.Cluster && n.IP != "" && n.Underlay != "" {
			out = append(out, n)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// GKEMasterMark is the mark (in the top 16 bits, kube-proxy's 0x4000 and
// 0x8000 kept) of a peering control plane's packets to its nodes' pods,
// which its rule 2563 routes through vpc0 (cproute lines).
const GKEMasterMark = 0x25630000

// gkeMasterToNodesNFT writes a peering control plane's chains to its own
// nodes (#2563). On Google the control plane of a cluster reached over
// VPC Network Peering opens its connections to the nodes from its /28
// (masterIpv4CidrBlock): the kubelet on 10250 (kubectl logs, exec,
// attach, port-forward), metrics-server on 443, and admission webhooks
// and other ServiceReference APIs on the pods' ports, which the
// network's firewall decides as any other ingress, GKE's -master rule
// allowing only tcp 443 and 10250
// (kubernetes-engine/docs/concepts/firewall-rules and
// how-to/latest/network-isolation, "Adding firewall rules for specific
// use cases", read 2026-12-13). Here the API server knows the nodes by
// their addresses on Docker's network and its pods' routes go there, so
//   - a new connection to a node's Docker address goes to the node's
//     network address instead (DNAT, before kube-proxy's);
//   - what it sends to its nodes' pods (after kube-proxy's DNAT of a
//     Service's ClusterIP) is marked, and rule 2563 routes it through
//     vpc0 to the pod's node;
//   - and what leaves through vpc0 leaves from the private endpoint (SNAT).
//
// Connections the nodes and pods open to the control plane (the
// kubelets', the kubernetes Service's) are untouched.
func gkeMasterToNodesNFT(b *strings.Builder, m *GKEMaster, nodes []*gkeNode) {
	if len(nodes) == 0 {
		return
	}
	var pods []string
	b.WriteString("  chain cp-dnat {\n    type nat hook output priority -101; policy accept;\n    udp dport 4789 return comment \"the VXLAN underlay\"\n")
	for _, n := range nodes {
		fmt.Fprintf(b, "    ip daddr %s dnat ip to %s comment \"the control plane to its node at its network address\"\n", n.Underlay, n.IP)
		if n.PodRange != "" {
			pods = append(pods, n.PodRange)
		}
	}
	b.WriteString("  }\n")
	if len(pods) > 0 {
		sort.Strings(pods)
		fmt.Fprintf(b, "  chain cp-route {\n    type route hook output priority -90; policy accept;\n    ct direction original ip daddr %s meta mark set meta mark | 0x%x comment \"the control plane to its nodes' pods, through vpc0\"\n  }\n", nftSet(dedupe(pods)), GKEMasterMark)
	}
	fmt.Fprintf(b, "  chain cp-snat {\n    type nat hook postrouting priority 99; policy accept;\n    oifname \"vpc0\" ip saddr != %s snat ip to %s comment \"from the control plane's range\"\n  }\n", m.IP, m.IP)
}

// gkeMasterBaseLocked are the ranges the private endpoint is reached from
// without authorized networks enforced on it: the cluster network's
// subnets' ranges (primary and secondary) in its region, or in every
// region with global access, and the cluster's own ranges.
func (s *Server) gkeMasterBaseLocked(m *GKEMaster) []string {
	var out []string
	for k, o := range s.res {
		if !strings.Contains(k, "/subnetworks/") || str(o, "network") != m.Network {
			continue
		}
		if !m.GlobalAccess && strings.Split(k, "/")[3] != m.Region {
			continue
		}
		if c := str(o, "ipCidrRange"); c != "" {
			out = append(out, c)
		}
		for _, r := range sliceOf(o["secondaryIpRanges"]) {
			if c := str(objOf(r), "ipCidrRange"); c != "" {
				out = append(out, c)
			}
		}
	}
	out = append(out, m.ClusterRanges...)
	sort.Strings(out)
	return dedupe(out)
}

// dedupe drops repeats from a sorted list.
func dedupe(l []string) []string {
	var out []string
	for i, v := range l {
		if i == 0 || v != l[i-1] {
			out = append(out, v)
		}
	}
	return out
}

// gkeMasterChainsNFT writes a control plane's chains: 443 on its private
// endpoint redirected to the API server (prerouting), and gke-master,
// which admits the private endpoint's sources.
func gkeMasterChainsNFT(b *strings.Builder, m *GKEMaster, base []string) {
	if m.IP == "" {
		return
	}
	fmt.Fprintf(b, "  chain gke-master-dnat {\n    type nat hook prerouting priority dstnat; policy accept;\n")
	fmt.Fprintf(b, "    iifname \"vpc0\" ip daddr %s tcp dport 443 redirect to :6443\n  }\n", m.IP)
	b.WriteString("  chain gke-master {\n")
	api := "tcp dport 6443 ct original proto-dst 443"
	v4 := func(l []string) []string {
		var out []string
		for _, r := range l {
			if p, err := netip.ParsePrefix(r); err == nil && p.Addr().Is4() {
				out = append(out, r)
			} else if a, err := netip.ParseAddr(r); err == nil && a.Is4() {
				out = append(out, r)
			}
		}
		return out
	}
	base = v4(base)
	if m.Enforce {
		if cr := v4(m.ClusterRanges); len(cr) > 0 {
			fmt.Fprintf(b, "    ip saddr %s %s accept comment \"the cluster's ranges\"\n", nftSet(cr), api)
		}
		if au := v4(m.Authorized); len(au) > 0 && len(base) > 0 {
			fmt.Fprintf(b, "    ip saddr %s ip saddr %s %s accept comment \"authorized networks\"\n", nftSet(base), nftSet(au), api)
		}
	} else if len(base) > 0 {
		fmt.Fprintf(b, "    ip saddr %s %s accept comment \"the network's addresses\"\n", nftSet(base), api)
	}
	b.WriteString("    counter drop comment \"not admitted to the private endpoint\"\n  }\n")
}

// gkeMasterGateNFT writes the input line that keeps this machine from the
// public endpoint (the API server's published ports 6443 and 6444,
// CloudBurrow's own 6446 aside) when it may not reach it.
func gkeMasterGateNFT(b *strings.Builder, m *GKEMaster) {
	if m.PublicHost || m.HostGateway == "" {
		return
	}
	fmt.Fprintf(b, "    iifname != \"vpc0\" ip saddr %s tcp dport 6443 ct original proto-dst { 6443, 6444 } ct state new counter drop comment \"public endpoint: not an authorized network\"\n", m.HostGateway)
}

// gkeNodeNamedLocked is cluster's node name.
func (s *Server) gkeNodeNamedLocked(cluster, name string) *gkeNode {
	for _, n := range s.gkeNodes {
		if n.Cluster == cluster && n.Name == name {
			return n
		}
	}
	return nil
}

// gkeMasterOfNodeLocked is the control plane whose container is node n's.
func (s *Server) gkeMasterOfNodeLocked(n *gkeNode) *GKEMaster {
	for _, m := range s.gkeMasters {
		if m.Node == n.Name && m.Cluster == n.Cluster {
			return m
		}
	}
	return nil
}
