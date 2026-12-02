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
}

// GKENodeState is a node with its address on the network.
type GKENodeState struct {
	GKENode
	IP string
}

type gkeNode struct {
	GKENodeState
	id string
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
			st.IP = o.IP
		}
		if st.IP == "" {
			st.IP = s.gkeNodeIPLocked(n.Subnetwork)
		}
		if st.IP == "" {
			continue
		}
		s.gkeNodes[rel] = &gkeNode{GKENodeState: st, id: gkeNodeID(rel)}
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
// ranges over Docker's network, as kind does).
func (s *Server) gkePodRoutesLocked(self vmNet, reach map[string]bool) string {
	cluster := ""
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
	subnets, _ := s.vpcSubnetsLocked(self.network, reach)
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
	b.WriteString(s.gkePodRoutesLocked(self, reach))
	now := s.opts.Now()
	var peerPods []string
	for _, m := range reachable {
		if m.rel == rel || !m.running || m.ip == "" {
			continue
		}
		if p, ok := s.pods[m.rel]; ok && now.Sub(p.seen) < podFresh {
			fmt.Fprintf(&b, "peer %s %s %s\n", m.ip, m.mac(), p.ip)
			peerPods = append(peerPods, p.ip)
		}
	}
	b.WriteString("nft\n")
	in, eg := gkeLogged(s.fwStagesLocked(self, "INGRESS", members)), gkeLogged(s.fwStagesLocked(self, "EGRESS", members))
	b.WriteString(gkeNodeNFT(self, members, in, eg, n.PodRange, n.ClusterPodRange))
	return b.String(), true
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
//   - what the node and its pods send to the internet (any address
//     outside PrivateRanges), under its egress rules.
//
// The node's other traffic over Docker's network (its control plane, the
// cluster's other nodes' own addresses, the VXLAN underlay, this
// machine's endpoints) is the cluster's own and not filtered.
func gkeNodeNFT(self vmNet, members []vmNet, inStages, egStages []fwStage, podRange, cluster string) string {
	var b strings.Builder
	b.WriteString("table inet cloudburrow {\n")
	gkeLogSetsNFT(&b, inStages, egStages)
	fwPolicyChainsNFT(&b, self, inStages, egStages)
	b.WriteString("  chain vpc-ingress {\n")
	fwIngressNFT(&b, inStages, members)
	b.WriteString("    counter drop comment \"implied deny ingress\"\n  }\n")
	b.WriteString("  chain vpc-egress {\n")
	fwEgressNFT(&b, self, egStages)
	b.WriteString("    accept comment \"implied allow egress\"\n  }\n")
	b.WriteString("  chain input {\n    type filter hook input priority filter; policy accept;\n")
	b.WriteString("    iifname != \"vpc0\" accept\n    ct state established,related accept\n    ct state invalid drop\n    jump vpc-ingress\n  }\n")
	b.WriteString("  chain forward {\n    type filter hook forward priority filter; policy accept;\n")
	// The pods' interfaces' MTU is Docker's, vpc0's 50 bytes less.
	b.WriteString("    oifname \"vpc0\" tcp flags syn / syn,rst tcp option maxseg size set rt mtu\n")
	b.WriteString("    iifname \"vpc0\" tcp flags syn / syn,rst tcp option maxseg size set rt mtu\n")
	b.WriteString("    ct state established,related accept\n")
	b.WriteString("    iifname \"vpc0\" ct state invalid drop\n    iifname \"vpc0\" jump vpc-ingress\n    oifname \"vpc0\" jump vpc-egress\n")
	private := nftSet(PrivateRanges)
	if podRange != "" && cluster != "" {
		fmt.Fprintf(&b, "    iifname \"eth0\" ip saddr %s ip daddr %s jump vpc-ingress\n", cluster, podRange)
		fmt.Fprintf(&b, "    oifname \"eth0\" ip saddr %s ip daddr %s jump vpc-egress\n", podRange, cluster)
	}
	if podRange != "" {
		fmt.Fprintf(&b, "    oifname \"eth0\" ip saddr %s ip daddr != %s jump vpc-egress\n", podRange, private)
	}
	b.WriteString("  }\n")
	b.WriteString("  chain output {\n    type filter hook output priority filter; policy accept;\n")
	b.WriteString("    ct state established,related accept\n")
	fmt.Fprintf(&b, "    oifname \"eth0\" ip daddr != %s jump vpc-egress\n", private)
	b.WriteString("    oifname != \"vpc0\" accept\n    jump vpc-egress\n  }\n}\n")
	return b.String()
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
