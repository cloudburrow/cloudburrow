package compute

import (
	"fmt"
	"strings"
)

// Kubernetes Engine's automatically created firewall rules (#2365). When
// a cluster is made, GKE adds these ingress rules to the cluster's network
// (kubernetes-engine/docs/concepts/firewall-rules, "Cluster firewall
// rules", read 2026-12-02), named gke-CLUSTER-HASH-SUFFIX, each targeting
// the cluster's node tag (gke-CLUSTER-HASH-node), at priority 1000 but
// for -inkubelet's 999:
//   - -vms: from the node IP range (the subnet's primary IPv4 range; an
//     auto mode network's 10.128.0.0/9), icmp, tcp:1-65535, udp:1-65535;
//   - -all: from the cluster's pod range, tcp, udp, sctp, icmp, esp, ah;
//   - -master: for a cluster whose control plane is reached over VPC
//     Network Peering (a private cluster with a control plane /28,
//     privateClusterConfig.masterIpv4CidrBlock), from that range, tcp 443
//     and 10250;
//   - -inkubelet: from the pod range and the cluster's nodes (their tag),
//     tcp 10255 (the kubelet's read-only port), for clusters on 1.23.6 or
//     later;
//   - -exkubelet: a deny of tcp 10255 from 0.0.0.0/0, for the same;
//   - -ipv6-all: for a dual-stack cluster, from the subnet's IPv6 range
//     (the cluster's subnetIpv6CidrBlock), tcp, udp, sctp, ICMP for IPv6
//     (58), esp, ah (#2365, round 3).
//
// The rules are real firewall rules of the network, listed, changed and
// enforced as any other (on the cluster's nodes and pods, gkenodes.go);
// they are removed when the cluster is deleted. The page does not say
// whether -inkubelet's nodes are a source tag or a range, nor whether
// the two kubelet rules are still made past 1.26.4-gke.500 (which "use
// the Kubelet authenticated port (10250) instead"): here they are made for
// every cluster, -inkubelet's nodes by source tag (UNVERIFIED, re-read 2026-12-02).

// GKEClusterFirewalls is a cluster as its automatic rules name it.
type GKEClusterFirewalls struct {
	// Network and Subnetwork are relative names
	// (projects/P/global/networks/N, projects/P/regions/R/subnetworks/S).
	Network, Subnetwork string
	// Prefix is gke-CLUSTER-HASH; NodeTag gke-CLUSTER-HASH-node.
	Prefix, NodeTag string
	// PodRange is the cluster's cluster_ipv4_cidr; ExtraPodRanges its
	// other pod ranges, its additional ranges and its node pools' own
	// (#2665): the -all rule's sources "include all Pod IPv4 addresses"
	// (kubernetes-engine/docs/how-to/multi-pod-cidr, read 2026-12-13).
	PodRange       string
	ExtraPodRanges []string
	// MasterRange is the control plane's /28, for a private cluster
	// reached over VPC Network Peering; "" for none.
	MasterRange string
	// IPv6Range is a dual-stack cluster's subnetIpv6CidrBlock; "" for an
	// IPv4 cluster.
	IPv6Range string
}

// GKEFirewallSuffixes are the automatic rules' name suffixes.
var GKEFirewallSuffixes = []string{"-vms", "-all", "-master", "-inkubelet", "-exkubelet", "-ipv6-all"}

// gkeFirewalls are the cluster's automatic rules; nodeRange is the node
// IP range (-vms's source).
func gkeFirewalls(c GKEClusterFirewalls, nodeRange string) []obj {
	rule := func(suffix string, prio float64, b obj) obj {
		b["name"], b["network"], b["direction"], b["priority"] = c.Prefix+suffix, c.Network, "INGRESS", prio
		b["targetTags"] = []any{c.NodeTag}
		return b
	}
	var out []obj
	if nodeRange != "" {
		out = append(out, rule("-vms", 1000, obj{"sourceRanges": []any{nodeRange}, "allowed": []any{
			obj{"IPProtocol": "icmp"}, obj{"IPProtocol": "tcp", "ports": []any{"1-65535"}}, obj{"IPProtocol": "udp", "ports": []any{"1-65535"}}}}))
	}
	if c.PodRange != "" {
		src := []any{c.PodRange}
		for _, r := range c.ExtraPodRanges {
			src = append(src, r)
		}
		out = append(out, rule("-all", 1000, obj{"sourceRanges": src, "allowed": []any{
			obj{"IPProtocol": "tcp"}, obj{"IPProtocol": "udp"}, obj{"IPProtocol": "icmp"}, obj{"IPProtocol": "esp"},
			obj{"IPProtocol": "ah"}, obj{"IPProtocol": "sctp"}}}))
	}
	if c.MasterRange != "" {
		out = append(out, rule("-master", 1000, obj{"sourceRanges": []any{c.MasterRange}, "allowed": []any{
			obj{"IPProtocol": "tcp", "ports": []any{"443", "10250"}}}}))
	}
	in := obj{"sourceTags": []any{c.NodeTag}, "allowed": []any{obj{"IPProtocol": "tcp", "ports": []any{"10255"}}}}
	if c.PodRange != "" {
		in["sourceRanges"] = []any{c.PodRange}
	}
	out = append(out, rule("-inkubelet", 999, in))
	out = append(out, rule("-exkubelet", 1000, obj{"sourceRanges": []any{"0.0.0.0/0"},
		"denied": []any{obj{"IPProtocol": "tcp", "ports": []any{"10255"}}}}))
	if c.IPv6Range != "" {
		out = append(out, rule("-ipv6-all", 1000, obj{"sourceRanges": []any{c.IPv6Range}, "allowed": []any{
			obj{"IPProtocol": "tcp"}, obj{"IPProtocol": "udp"}, obj{"IPProtocol": "sctp"}, obj{"IPProtocol": "58"},
			obj{"IPProtocol": "esp"}, obj{"IPProtocol": "ah"}}}))
	}
	return out
}

// SetGKEClusterFirewalls makes a new cluster's automatic firewall rules in
// its network, and returns their names. A rule of the same name that
// already exists is left as it is, as GKE leaves a rule it made before.
func (s *Server) SetGKEClusterFirewalls(c GKEClusterFirewalls) ([]string, error) {
	parts := strings.Split(c.Network, "/")
	if len(parts) != 5 || c.Prefix == "" || c.NodeTag == "" {
		return nil, nil
	}
	project := parts[1]
	s.mu.Lock()
	defer s.mu.Unlock()
	nw, ok := s.res[c.Network]
	if !ok {
		return nil, notFound(c.Network)
	}
	nodeRange := ""
	if sub, ok := s.res[c.Subnetwork]; ok && str(sub, "network") == c.Network {
		nodeRange = str(sub, "ipCidrRange")
	}
	if nw["autoCreateSubnetworks"] == true {
		// An auto mode network's: every region's subnet is in 10.128.0.0/9.
		nodeRange = "10.128.0.0/9"
	}
	var names []string
	for _, b := range gkeFirewalls(c, nodeRange) {
		name := str(b, "name")
		names = append(names, name)
		if o, ok := s.res[firewallRel(project, name)]; ok {
			// GKE updates its -all rule when the cluster's pod ranges
			// change (#2665); any other rule it made stays as it is.
			if strings.HasSuffix(name, "-all") && c.PodRange != "" && fmt.Sprint(o["sourceRanges"]) != fmt.Sprint(b["sourceRanges"]) {
				o["sourceRanges"] = b["sourceRanges"]
			}
			continue
		}
		if _, err := s.createFirewallLocked(project, b); err != nil {
			return nil, err
		}
	}
	return names, s.saveLocked()
}

// DeleteGKEClusterFirewalls removes a deleted cluster's automatic rules
// (named prefix and one of GKEFirewallSuffixes) from network.
func (s *Server) DeleteGKEClusterFirewalls(network, prefix string) error {
	parts := strings.Split(network, "/")
	if len(parts) != 5 || prefix == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for _, sfx := range GKEFirewallSuffixes {
		rel := firewallRel(parts[1], prefix+sfx)
		if o, ok := s.res[rel]; ok && str(o, "network") == network {
			delete(s.res, rel)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return s.saveLocked()
}
