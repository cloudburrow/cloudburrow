package compute

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"strings"
)

// Kubernetes Engine's nodes on their cluster's VPC network (#2365). On
// Google a cluster's nodes are Compute Engine VMs on the cluster's network
// and subnet, and its pods' addresses an alias range of each node's
// interface (VPC-native), so the network's firewall rules and firewall
// policies decide the nodes' and the pods' traffic as any VM's: a rule's
// targets (all instances, the node pool's network tags or service account,
// its secure tags, resourceManagerTags) take in what is sent to the node's
// alias ranges too (firewall/docs/firewalls, "Destinations for ingress
// rules": "Any configured alias IP ranges on the instance's NIC"), while
// source tags and service accounts name the node's primary address only.
//
// Here each node is a kind node of the cluster's own kind cluster (on
// Docker's network, not the instance's cluster, whose pods the VMs are).
// The Kubernetes Engine side (cmd/cloudburrow/computegkenodes.go) gives
// this package each node (SetGKENodes), which takes an address of the
// node's subnet as a VM's is taken, and applies what GKENodeConfig returns
// in the node: the network's VXLAN segment as a VM's guest joins it (vpc0
// holding the node's address, a forwarding entry per peer), and the node's
// firewall, compiled from the same evaluation as a VM's (fwStagesLocked)
// with its own hooks (gkeNodeNFT): the node's own connections and those
// it forwards for its pods, on vpc0. The VMs route each node's pod range
// through the node's address (routevia), as Google routes a VPC-native
// node's alias range to it.
//
// A node's instance is the node's name, as kubectl names it, as a GKE
// node's instance name on Google is its Kubernetes name;
// instances.get and instances.getEffectiveFirewalls answer it.

// GKENode is one Kubernetes Engine node as a member of its network.
type GKENode struct {
	// Name is the node's name (kubectl's), which is its instance's name.
	Name string
	// Project and Zone are the instance's.
	Project, Zone string
	// Network and Subnetwork are the cluster's, relative names.
	Network, Subnetwork string
	// Cluster is projects/P/locations/L/clusters/C; Pool the node pool.
	Cluster, Pool string
	// MachineType is the node pool's.
	MachineType string
	// Tags are the node pool's network tags, GKE's own node tag among
	// them; ServiceAccount the pool's service account's email.
	Tags           []string
	ServiceAccount string
	// SecureTags are the pool's resourceManagerTags' values
	// (tagValues/ID).
	SecureTags []string
	// Underlay is the node's address on Docker's network, where its VXLAN
	// packets are sent; PodRange the node's pod range (an address range
	// of the cluster's cluster_ipv4_cidr), ClusterPodRange the cluster's.
	Underlay, PodRange, ClusterPodRange string
	// ExtraPodRanges are the cluster's other pod ranges, its additional
	// ranges and its node pools' own (#2665), which its pods keep their
	// addresses to and reach as its pods.
	ExtraPodRanges []string
	// NonMasquerade are the IPv4 destinations the node's pods keep their
	// addresses to, from the cluster's ip-masq-agent ConfigMap (#2444,
	// gke/ipmasq.go), when MasqCustom; GKENonMasqueradeCIDRs otherwise.
	NonMasquerade []string
	MasqCustom    bool
	// PodRange6 is a dual-stack cluster's node's IPv6 pod range (a /112
	// of the cluster's /96, gkenodesipv6.go, #2483), "" otherwise.
	PodRange6 string
	// Exempt are the addresses on Docker's network the node and its pods
	// reach outside the firewall: its cluster's control plane, the
	// instance's nodes (the VXLAN underlay and CloudBurrow's endpoints,
	// which stand for Google's APIs) and this machine (its gateway and
	// the address pods reach it at). Every other private address outside
	// the network is under the node's egress rules (#2365, round 3).
	Exempt []string
}

// GKENodeState is a node with its address on the network.
type GKENodeState struct {
	GKENode
	IP string
	// IP6 is a dual-stack cluster's node's IPv6 address on its subnet
	// (the start of its own /96, #2483), "" otherwise.
	IP6 string
}

type gkeNode struct {
	GKENodeState
	id string
	// token is the node's relay token (gkenoderelay.go), the node's own
	// as a VM's guest token is its guest's.
	token string
}

// rel is the node's instance's relative name.
func (n GKENode) rel() string {
	return "projects/" + n.Project + "/zones/" + n.Zone + "/instances/" + n.Name
}

// gkeNodeID is a node instance's numeric ID, stable for its name.
func gkeNodeID(rel string) string {
	h := sha256.Sum256([]byte("gke-node:" + rel))
	return strconv.FormatUint(binary.BigEndian.Uint64(h[:8])>>1, 10)
}

// SetGKENodes replaces the nodes with nodes and returns each one's state.
// A node keeps its address while its subnet does; one whose network or
// subnet does not exist, or whose subnet has no free address, is left out.
func (s *Server) SetGKENodes(nodes []GKENode) []GKENodeState {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.gkeNodes
	s.gkeNodes = map[string]*gkeNode{}
	if s.pods == nil {
		s.pods = map[string]podSeen{}
	}
	now := s.opts.Now()
	// The nodes that keep their addresses first, so a new node's address
	// is chosen with theirs taken: a node missing from one listing (its
	// cluster's kubectl failing) came back after another cluster's new
	// node, and the two took one address (#2486).
	nodes = append([]GKENode(nil), nodes...)
	sort.SliceStable(nodes, func(i, j int) bool {
		_, oi := old[nodes[i].rel()]
		_, oj := old[nodes[j].rel()]
		return oi && !oj
	})
	var out []GKENodeState
	for _, n := range nodes {
		if _, ok := s.res[n.Network]; !ok {
			continue
		}
		sub, ok := s.res[n.Subnetwork]
		if !ok || str(sub, "network") != n.Network {
			continue
		}
		rel := n.rel()
		st := GKENodeState{GKENode: n}
		if o, ok := old[rel]; ok && o.Subnetwork == n.Subnetwork {
			st.IP, st.IP6 = o.IP, o.IP6
		}
		if st.IP == "" {
			st.IP = s.gkeNodeIPLocked(n.Subnetwork)
		}
		if st.IP == "" {
			continue
		}
		st.IP6 = s.gkeNodeIPv6Locked(n, sub, st.IP6, old)
		tok := ""
		if o, ok := old[rel]; ok {
			tok = o.token
		}
		if tok == "" {
			tok = newRelayToken()
		}
		s.gkeNodes[rel] = &gkeNode{GKENodeState: st, id: gkeNodeID(rel), token: tok}
		if net.ParseIP(n.Underlay).To4() != nil {
			// A node's underlay address is its own: there is no guest to
			// report it.
			s.pods[rel] = podSeen{ip: n.Underlay, seen: now}
		}
		out = append(out, st)
	}
	for rel := range old {
		if _, ok := s.gkeNodes[rel]; !ok {
			delete(s.pods, rel)
		}
	}
	return out
}

// gkeNodeIPLocked is a free address of sub, from the bottom up as a VM's.
func (s *Server) gkeNodeIPLocked(sub string) string {
	so := s.res[sub]
	n, ok := ParseCIDR(str(so, "ipCidrRange"))
	if !ok || n.IP.To4() == nil {
		return ""
	}
	used := s.usedInSubnetLocked(sub)
	for _, g := range s.gateways {
		used[g.IP] = gwRel(g.Key)
	}
	lo := ip4(n.IP)
	for v := lo + 2; v < lo+rangeSize(n)-2; v++ {
		if used[fromU32(v).String()] == "" {
			return fromU32(v).String()
		}
	}
	return ""
}

// gkeNodeObjLocked is the node's instance as instances.get answers it.
func (s *Server) gkeNodeObjLocked(n *gkeNode) obj {
	rel := n.rel()
	mt := n.MachineType
	if mt == "" {
		mt = "e2-medium"
	}
	sa := n.ServiceAccount
	nic := obj{"kind": "compute#networkInterface", "name": "nic0", "network": n.Network, "subnetwork": n.Subnetwork,
		"networkIP": n.IP, "stackType": "IPV4_ONLY", "accessConfigs": []any{}}
	if n.PodRange != "" {
		nic["aliasIpRanges"] = []any{obj{"ipCidrRange": n.PodRange, "subnetworkRangeName": "gke-pods"}}
	}
	s.gkeNodeNICv6Locked(n, nic)
	tags := make([]any, 0, len(n.Tags))
	for _, t := range n.Tags {
		tags = append(tags, t)
	}
	o := obj{"kind": "compute#instance", "id": n.id, "name": n.Name, "zone": "projects/" + n.Project + "/zones/" + n.Zone,
		"machineType": zoneRel(n.Project, n.Zone, "machineTypes", mt), "status": stRunning, "selfLink": rel,
		"tags": obj{"items": tags}, "networkInterfaces": []any{nic}, "canIpForward": true,
		"labels": obj{"goog-gke-node": ""},
		"metadata": obj{"kind": "compute#metadata", "items": []any{
			obj{"key": "cluster-name", "value": lastSeg(n.Cluster)},
			obj{"key": "cluster-location", "value": strings.Split(n.Cluster, "/")[3]},
			obj{"key": "kube-labels", "value": "cloud.google.com/gke-nodepool=" + n.Pool}}}}
	if sa != "" {
		o["serviceAccounts"] = []any{obj{"email": sa, "scopes": []any{"https://www.googleapis.com/auth/cloud-platform"}}}
	}
	return o
}

// gkeNodeLocked is the node whose instance is rel.
func (s *Server) gkeNodeLocked(rel string) (*gkeNode, bool) {
	n, ok := s.gkeNodes[rel]
	return n, ok
}

// gkeNodeVMNetsLocked are the nodes as members of their networks.
func (s *Server) gkeNodeVMNetsLocked() []vmNet {
	out := make([]vmNet, 0, len(s.gkeNodes))
	for rel, n := range s.gkeNodes {
		if v, ok := vmNetOf(rel, s.gkeNodeObjLocked(n)); ok {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].rel < out[j].rel })
	return out
}

// gkePodRoutesLocked are the routevia lines of the pod ranges of the
// nodes on reach's networks, each through its node's address, but self's
// own and those of self's own cluster (whose nodes route each other's pod
// ranges over Docker's network, as kind does): own is the cluster of a
// control plane, which is no node (#2563).
func (s *Server) gkePodRoutesLocked(self vmNet, reach map[string]bool, own string) string {
	cluster := own
	if n, ok := s.gkeNodes[self.rel]; ok {
		cluster = n.Cluster
	}
	var lines []string
	for rel, n := range s.gkeNodes {
		if rel == self.rel || !reach[n.Network] || n.PodRange == "" || (cluster != "" && n.Cluster == cluster) {
			continue
		}
		lines = append(lines, fmt.Sprintf("routevia %s %s\n", n.PodRange, n.IP))
	}
	sort.Strings(lines)
	return strings.Join(lines, "")
}

// gkePodRoutes6Locked are the routevia6 lines of the dual-stack nodes'
// IPv6 pod ranges on reach's networks, each through its node's IPv6
// address (#2483), for a dual-stack VM or node: but self's own and those
// of self's own cluster. A VM reaches a VPC-native pod's IPv6 address
// directly, as on Google (#2486).
func (s *Server) gkePodRoutes6Locked(self vmNet, reach map[string]bool) string {
	if self.ip6 == "" {
		return ""
	}
	cluster := ""
	if n, ok := s.gkeNodes[self.rel]; ok {
		cluster = n.Cluster
	}
	var lines []string
	for rel, n := range s.gkeNodes {
		if rel != self.rel && reach[n.Network] && n.PodRange6 != "" && n.IP6 != "" && (cluster == "" || n.Cluster != cluster) {
			lines = append(lines, fmt.Sprintf("routevia6 %s %s\n", n.PodRange6, n.IP6))
		}
	}
	sort.Strings(lines)
	return strings.Join(lines, "")
}

// GKENodeConfig is the node's network configuration, in the format a VM's
// guest reads (vpc.go): its segment (vni, mtu, addr, mac), its network's
// and its peers' ranges (route, routevia), its peers (peer) and its
// firewall (nft, gkeNodeNFT). ok is false for a node SetGKENodes does not
// hold.
func (s *Server) GKENodeConfig(name, project, zone string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rel := GKENode{Name: name, Project: project, Zone: zone}.rel()
	n, ok := s.gkeNodes[rel]
	if !ok {
		return "", false
	}
	self, ok := vmNetOf(rel, s.gkeNodeObjLocked(n))
	nw, nok := s.res[self.network]
	if !ok || !nok {
		return "", false
	}
	reach := map[string]bool{self.network: true}
	for _, p := range s.peeredNetworksLocked(self.network) {
		reach[p] = true
	}
	members, reachable := s.vpcPeersLocked(self.network, reach)
	subnets, subnets6 := s.vpcSubnetsLocked(self.network, reach)
	mtu := 1460
	if v, ok := nw["mtu"].(float64); ok && v > 0 {
		mtu = int(v)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "vni %d\nmtu %d\naddr %s\nmac %s\n", vniOf(s.segmentIDLocked(self.network, str(nw, "id"))), mtu, self.ip, self.mac())
	for _, c := range subnets {
		fmt.Fprintf(&b, "route %s\n", c)
	}
	b.WriteString(s.routeViaLocked(self))
	b.WriteString(s.gkePodRoutesLocked(self, reach, ""))
	// The pods' range and the destinations their addresses are kept to,
	// as GKE's IP masquerade agent's defaults keep them (#2417,
	// GKENonMasqueradeCIDRs); what else the pods send through vpc0 leaves
	// from the node's address.
	if n.ClusterPodRange != "" {
		fmt.Fprintf(&b, "podrange %s\n", n.ClusterPodRange)
		for _, r := range n.ExtraPodRanges {
			fmt.Fprintf(&b, "podrange %s\n", r)
		}
		dests := GKENonMasqueradeCIDRs
		if n.MasqCustom {
			// The cluster's ip-masq-agent ConfigMap (#2444).
			dests = n.NonMasquerade
		}
		for _, c := range dests {
			fmt.Fprintf(&b, "nonmasq %s\n", c)
		}
	}
	if self.ip6 != "" {
		// A dual-stack cluster's node on the network's IPv6 too (#2483),
		// as a dual-stack VM's guest (vpc.go): its address and the
		// network's dual-stack /64s on-link.
		fmt.Fprintf(&b, "addr6 %s\n", self.ip6)
		for _, c := range subnets6 {
			fmt.Fprintf(&b, "route6 %s\n", c)
		}
		b.WriteString(s.gkePodRoutes6Locked(self, reach))
	}
	now := s.opts.Now()
	var peerPods []string
	for _, m := range reachable {
		if m.rel == rel || !m.running || m.ip == "" || (m.master && m.hw == self.mac()) {
			continue
		}
		if p, ok := s.pods[m.rel]; ok && now.Sub(p.seen) < podFresh {
			fmt.Fprintf(&b, "peer %s %s %s\n", m.ip, m.mac(), p.ip)
			if m.ip6 != "" && self.ip6 != "" {
				fmt.Fprintf(&b, "peer6 %s %s %s\n", m.ip6, m.mac(), p.ip)
			}
			peerPods = append(peerPods, p.ip)
		}
	}
	x := gkeNodeExtras{underlay: n.Underlay, exempt: n.Exempt}
	// The cluster's other nodes, which the node's own traffic reaches at
	// their addresses on the network (gkeNodeNFT).
	for _, o := range s.gkeNodes {
		if o.Cluster == n.Cluster && o.Name != n.Name && o.Underlay != "" && o.IP != "" {
			x.siblings = append(x.siblings, [2]string{o.Underlay, o.IP})
		}
	}
	sort.Slice(x.siblings, func(i, j int) bool { return x.siblings[i][0] < x.siblings[j][0] })
	// An Autopilot cluster's node is its control plane's container too
	// (gkemasters.go).
	if m := s.gkeMasterOfNodeLocked(n); m != nil {
		x.master, x.masterBase = m, s.gkeMasterBaseLocked(m)
		if m.IP != "" {
			fmt.Fprintf(&b, "extraaddr %s\n", m.IP)
		}
	}
	// The node's relay (gkenoderelay.go): the load balancers its network
	// reaches, for the node and its pods.
	relayText, relayNFT := s.gkeNodeRelayLocked(n, self, reach)
	b.WriteString(relayText)
	b.WriteString("nft\n")
	in, eg := gkeLogged(s.fwStagesLocked(self, "INGRESS", members)), gkeLogged(s.fwStagesLocked(self, "EGRESS", members))
	b.WriteString(strings.TrimSuffix(gkeNodeNFT(self, members, in, eg, n.PodRange, podRangesNFT(append([]string{n.ClusterPodRange}, n.ExtraPodRanges...)), x), "}\n") + relayNFT + "}\n")
	// Packet Mirroring (#2562, packetmirroring.go): a node is a VM of its
	// network, which a policy selects by its instance, network tags or
	// subnet, and its own and its pods' packets on vpc0 are mirrored as a
	// VM's are.
	b.WriteString(s.mirrorNFTLocked(self, s.gkeNodeObjLocked(n)))
	return b.String(), true
}

// GKENonMasqueradeCIDRs are the IP masquerade agent's default
// non-masquerade destinations, which a pod's packets keep its address to:
// "GKE changes source Pod IP addresses to source node IP addresses for
// packets sent to destinations outside of the default non-masquerade
// destinations" (kubernetes-engine/docs/concepts/ip-masquerade-agent, read
// 2026-12-03), and link-local, which masqLinkLocal (false by default)
// leaves.
var GKENonMasqueradeCIDRs = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "192.0.0.0/24",
	"192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "169.254.0.0/16"}

// gkeNodeExtras are what a node's table needs beyond its rules: its own
// address on Docker's network, its cluster's other nodes' (theirs there
// and on the network), the addresses outside the firewall and, for an
// Autopilot node, its control plane.
type gkeNodeExtras struct {
	underlay   string
	siblings   [][2]string
	exempt     []string
	master     *GKEMaster
	masterBase []string
}

// GKELogSetPrefix starts the name of each nftables set a node notes a
// logged VPC firewall rule's connections in: the prefix and the rule's
// name. GKEPolicyLogSetPrefix starts a logged firewall policy rule's:
// the prefix, a hash of its policy and its priority (fpLogSet).
const (
	GKELogSetPrefix       = "fwlog-"
	GKEPolicyLogSetPrefix = "fwlogp-"
)

// fpLogSet is the set of a policy's rule of priority prio.
func fpLogSet(policy obj, prio int) string {
	h := fnv.New32a()
	h.Write([]byte(str(policy, "selfLink") + "|" + str(policy, "name") + "|" + str(policy, "id")))
	return fmt.Sprintf("%s%08x-%d", GKEPolicyLogSetPrefix, h.Sum32(), prio)
}

// gkeLogged marks the VPC firewall rules whose logConfig.enable is true,
// and the firewall policy rules whose enableLogging is, to be noted in a
// set of their own (writeEntries, fpChainNFT), for Firewall Rules
// Logging (cmd/cloudburrow/computegkenodes.go reads the sets).
func gkeLogged(stages []fwStage) []fwStage {
	out := make([]fwStage, len(stages))
	for i, st := range stages {
		out[i] = st
		if st.policy != nil {
			out[i].rules = make([]fpResolved, len(st.rules))
			for j, r := range st.rules {
				if r.o["enableLogging"] == true && r.action != "goto_next" {
					r.logSet = fpLogSet(st.policy, r.prio)
				}
				out[i].rules[j] = r
			}
			continue
		}
		out[i].vpc = make([]fwRule, len(st.vpc))
		for j, r := range st.vpc {
			if lc, _ := r.o["logConfig"].(map[string]any); lc != nil && lc["enable"] == true {
				r.logSet = GKELogSetPrefix + str(r.o, "name")
			}
			out[i].vpc[j] = r
		}
	}
	return out
}

// gkeLogSetsNFT declares the logged rules' sets: an allowed connection's
// 5-tuple is kept 30 seconds, a denied one's 5, so a denied connection
// retried is logged again, as fwDeniedEvery logs a relayed one.
func gkeLogSetsNFT(b *strings.Builder, stages ...[]fwStage) {
	seen := map[string]bool{}
	decl := func(name string, deny bool) {
		if name == "" || seen[name] {
			return
		}
		seen[name] = true
		timeout := "30s"
		if deny {
			timeout = "5s"
		}
		fmt.Fprintf(b, "  set %s {\n    type ipv4_addr . inet_service . ipv4_addr . inet_service . inet_proto\n    flags dynamic,timeout\n    timeout %s\n  }\n", name, timeout)
	}
	for _, l := range stages {
		for _, st := range l {
			for _, r := range st.vpc {
				decl(r.logSet, r.deny)
			}
			for _, r := range st.rules {
				decl(r.logSet, r.action == "deny")
			}
		}
	}
}

// GKENodeFirewallLog writes the Firewall Rules Logging record of a
// connection the node noted in its log set set (a VPC firewall rule's,
// GKELogSetPrefix and its name, or a policy rule's, fpLogSet): src and
// dst are the connection's (a pod's address, for its pods'), proto 6 or
// 17. Nothing is written for a node or rule that no longer exists, or
// whose logging is off.
func (s *Server) GKENodeFirewallLog(name, project, zone, set string, src, dst netip.AddrPort, proto int) {
	s.mu.Lock()
	rel := GKENode{Name: name, Project: project, Zone: zone}.rel()
	n, ok := s.gkeNodes[rel]
	p := map[int]string{6: "tcp", 17: "udp"}[proto]
	var e *FirewallLogEntry
	if ok && p != "" {
		inst := s.gkeNodeObjLocked(n)
		if self, vok := vmNetOf(rel, inst); vok {
			if strings.HasPrefix(set, GKEPolicyLogSetPrefix) {
				e = s.gkePolicyLogLocked(inst, self, set, src, dst, p)
			} else if rule := strings.TrimPrefix(set, GKELogSetPrefix); rule != set {
				o, rok := s.res[firewallRel(strings.Split(n.Network, "/")[1], rule)]
				if rok && str(o, "network") == n.Network {
					pr, _ := o["priority"].(float64)
					r := fwRule{o: o, prio: int(pr), deny: len(sliceOf(o["denied"])) > 0}
					e = s.firewallLogLocked(inst, self, r, str(o, "direction"), src, dst, p)
				}
			}
		}
	}
	s.mu.Unlock()
	s.writeFirewallLog(e)
}

// gkePolicyLogLocked is the record of the node's logged policy rule whose
// set is set, found among the node's stages in both directions.
func (s *Server) gkePolicyLogLocked(inst obj, self vmNet, set string, src, dst netip.AddrPort, proto string) *FirewallLogEntry {
	for _, dir := range []string{"INGRESS", "EGRESS"} {
		for _, st := range s.fwStagesLocked(self, dir, nil) {
			if st.policy == nil {
				continue
			}
			for _, r := range st.rules {
				if r.o["enableLogging"] == true && fpLogSet(st.policy, r.prio) == set {
					return s.policyLogLocked(inst, self, st, r.o, dir, src, dst, proto)
				}
			}
		}
	}
	return nil
}

// gkeNodeNFT is a node's firewall: the same evaluation as a VM's
// (firewallStagesNFT's chains) for
//   - what crosses vpc0, the network's interface, whether the node's own
//     connections (input, output) or those it forwards for its pods
//     (forward);
//   - its pods' traffic with the cluster's other pods (podRange, the
//     node's own, and cluster, the cluster's), which crosses Docker's
//     network between the nodes as it crosses the VPC network between
//     GKE's nodes: this node's egress rules on what its pods send, its
//     ingress rules on what they receive (the -all rule allows it);
//   - the node's and its pods' traffic to the cluster's other nodes at
//     their addresses on Docker's network (which Kubernetes knows them
//     by): sent to their addresses on the network instead (x.siblings,
//     DNAT, and the node's own address as the source, SNAT), so it
//     crosses vpc0 under both ends' rules, as Google's nodes reach each
//     other at their VPC addresses (#2365, round 3);
//   - what the node and its pods send to any other address over Docker's
//     network (the internet, and private addresses outside the network),
//     under its egress rules, but the VXLAN underlay and x.exempt.
//
// The node's traffic with its control plane and this machine stays the
// cluster's own and is not filtered.
func gkeNodeNFT(self vmNet, members []vmNet, inStages, egStages []fwStage, podRange, cluster string, x gkeNodeExtras) string {
	var b strings.Builder
	b.WriteString("table inet cloudburrow {\n")
	gkeLogSetsNFT(&b, inStages, egStages)
	fwPolicyChainsNFT(&b, self, inStages, egStages)
	if x.master != nil {
		gkeMasterChainsNFT(&b, x.master, x.masterBase)
	}
	b.WriteString("  chain vpc-ingress {\n")
	fwIngressNFT(&b, inStages, members)
	b.WriteString("    counter drop comment \"implied deny ingress\"\n  }\n")
	b.WriteString("  chain vpc-egress {\n")
	fwEgressNFT(&b, self, egStages)
	b.WriteString("    accept comment \"implied allow egress\"\n  }\n")
	if len(x.siblings) > 0 && x.underlay != "" {
		// The cluster's other nodes at their network addresses.
		var dn strings.Builder
		for _, sb := range x.siblings {
			fmt.Fprintf(&dn, "    ip daddr %s dnat ip to %s comment \"node at its network address\"\n", sb[0], sb[1])
		}
		b.WriteString("  chain node-dnat-out {\n    type nat hook output priority -101; policy accept;\n    udp dport 4789 return\n" + dn.String() + "  }\n")
		b.WriteString("  chain node-dnat-pre {\n    type nat hook prerouting priority -101; policy accept;\n    iifname { \"eth0\", \"vpc0\" } return\n" + dn.String() + "  }\n")
		fmt.Fprintf(&b, "  chain node-snat {\n    type nat hook postrouting priority 99; policy accept;\n    oifname \"vpc0\" ip saddr %s snat ip to %s\n  }\n", x.underlay, self.ip)
	}
	b.WriteString("  chain input {\n    type filter hook input priority filter; policy accept;\n")
	if x.master != nil {
		gkeMasterGateNFT(&b, x.master)
	}
	b.WriteString("    iifname != \"vpc0\" accept\n    ct state established,related accept\n    ct state invalid drop\n")
	if x.master != nil && x.master.IP != "" {
		fmt.Fprintf(&b, "    ip daddr %s jump gke-master\n", x.master.IP)
	}
	b.WriteString("    jump vpc-ingress\n  }\n")
	b.WriteString("  chain forward {\n    type filter hook forward priority filter; policy accept;\n")
	// The pods' interfaces' MTU is Docker's, vpc0's 50 bytes less.
	b.WriteString("    oifname \"vpc0\" tcp flags syn / syn,rst tcp option maxseg size set rt mtu\n")
	b.WriteString("    iifname \"vpc0\" tcp flags syn / syn,rst tcp option maxseg size set rt mtu\n")
	b.WriteString("    ct state established,related accept\n")
	b.WriteString("    iifname \"vpc0\" ct state invalid drop\n    iifname \"vpc0\" jump vpc-ingress\n    oifname \"vpc0\" jump vpc-egress\n")
	if podRange != "" && cluster != "" {
		fmt.Fprintf(&b, "    iifname \"eth0\" ip saddr %s ip daddr %s jump vpc-ingress\n", cluster, podRange)
		fmt.Fprintf(&b, "    oifname \"eth0\" ip saddr %s ip daddr %s jump vpc-egress\n", podRange, cluster)
	}
	exempt := gkeExemptSet(x.exempt)
	if podRange != "" {
		fmt.Fprintf(&b, "    oifname \"eth0\" ip saddr %s ip daddr != %s jump vpc-egress\n", podRange, exempt)
	}
	b.WriteString("  }\n")
	b.WriteString("  chain output {\n    type filter hook output priority filter; policy accept;\n")
	b.WriteString("    ct state established,related accept\n")
	b.WriteString("    oifname \"eth0\" udp dport 4789 accept comment \"the VXLAN underlay\"\n")
	fmt.Fprintf(&b, "    oifname \"eth0\" ip daddr != %s jump vpc-egress\n", exempt)
	b.WriteString("    oifname != \"vpc0\" accept\n    jump vpc-egress\n  }\n}\n")
	return b.String()
}

// gkeExemptSet is the set of addresses outside a node's firewall: the
// exempt addresses and loopback.
func gkeExemptSet(exempt []string) string {
	l := []string{"127.0.0.0/8"}
	for _, e := range exempt {
		if a, err := netip.ParseAddr(e); err == nil && a.Is4() {
			l = append(l, e)
		} else if p, err := netip.ParsePrefix(e); err == nil && p.Addr().Is4() {
			l = append(l, e)
		}
	}
	sort.Strings(l)
	return nftSet(dedupe(l))
}

// gkeNodeInstance answers the calls on a node's instance: get and
// getEffectiveFirewalls. Its node pool manages it, as on Google, where a
// node's instance is its pool's managed instance group's: every other
// call is refused.
func (s *Server) gkeNodeInstance(c call, rel string, n *gkeNode) (obj, error) {
	o := s.gkeNodeObjLocked(n)
	switch {
	case len(c.parts) == 4 && c.method == http.MethodGet:
		return o, nil
	case len(c.parts) == 5 && c.method == http.MethodGet && c.parts[4] == "getEffectiveFirewalls":
		return s.instanceEffectiveFirewalls(c, rel, o)
	}
	return nil, unimplemented("%s on instances/%s: the instance is a Kubernetes Engine node's, which its node pool manages", c.method, strings.Join(c.parts[3:], "/"))
}

// instancesWithNodesLocked is s.res with each Kubernetes Engine node's
// instance added at its relative name, for instances.list and
// aggregatedList: on Google a node pool's nodes are Compute Engine VMs of
// the project, listed with the others
// (kubernetes-engine/docs/concepts/node-pools, re-read 2026-12-02: "each
// node ... is a Compute Engine VM instance").
func (s *Server) instancesWithNodesLocked() map[string]obj {
	if len(s.gkeNodes) == 0 {
		return s.res
	}
	m := make(map[string]obj, len(s.res)+len(s.gkeNodes))
	for k, o := range s.res {
		m[k] = o
	}
	for rel, n := range s.gkeNodes {
		if _, ok := m[rel]; !ok {
			m[rel] = s.gkeNodeObjLocked(n)
		}
	}
	return m
}

// isGKENodeObj is whether o is a Kubernetes Engine node's instance
// (gkeNodeObjLocked's), which has no guest of this package's to decorate.
func isGKENodeObj(o obj) bool {
	l, _ := o["labels"].(obj)
	_, ok := l["goog-gke-node"]
	return ok
}

// GKEPodZone is the zone of the node of cluster (projects/P/locations/L/
// clusters/C) whose pod range holds ip, or whose own address ip is (a
// host-network pod's): the zone whose zonal Cloud DNS service the pod
// sees (#2350, round 7). "" when no node of the cluster has it.
func (s *Server) GKEPodZone(cluster string, ip net.IP) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, n := range s.gkeNodes {
		if n.Cluster != cluster {
			continue
		}
		if ip.Equal(net.ParseIP(n.IP)) || ip.Equal(net.ParseIP(n.Underlay)) {
			return n.Zone
		}
		if _, r, err := net.ParseCIDR(n.PodRange); err == nil && r.Contains(ip) {
			return n.Zone
		}
	}
	return ""
}

// podRangesNFT is ranges as one nft match: the range, or an anonymous set of
// them (a cluster's pod ranges, #2665); "" for none.
func podRangesNFT(ranges []string) string {
	var l []string
	for _, r := range ranges {
		if r != "" {
			l = append(l, r)
		}
	}
	switch len(l) {
	case 0:
		return ""
	case 1:
		return l[0]
	}
	return "{ " + strings.Join(l, ", ") + " }"
}
