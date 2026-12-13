package gke

import (
	"net"
	"sort"
	"strconv"
	"strings"

	"cloud.google.com/go/container/apiv1/containerpb"
)

// Pod ranges on the cluster's VPC network (#2365). A VPC-native cluster's
// pods take their addresses from a range of the network
// (cluster_ipv4_cidr, a /14 Google picks when none is given,
// kubernetes-engine/docs/concepts/alias-ips), routed to each node, so the
// network's VMs reach the pods and the network's firewall decides their
// traffic. Here each cluster's kind cluster is made with such a range as
// its pod subnet: a /14 of 10.0.0.0/8 below 10.96.0.0, none of which the
// project's subnets or another cluster's pods use, and never the
// instance's own cluster's ranges (10.244.0.0/16, its pods, which the VMs
// are, and 10.96.0.0/12, its Services). A cluster made when none is free
// keeps kind's 10.244.0.0/16, as before, and stays off the network
// (cmd/cloudburrow/computegkenodes.go leaves its nodes out).

// legacyPodRange is kind's pod range, every cluster's before #2365.
const legacyPodRange = "10.244.0.0/16"

// PodRanger is a Backend that makes a cluster with a given pod range.
type PodRanger interface {
	// SetPodRange is the pod range the next Create of kind makes it with.
	SetPodRange(kind, cidr string)
}

// pickPodRangeLocked is a free /14 for a new cluster in project, whose
// control plane, for a private cluster, is in master ("" for none).
func (s *Server) pickPodRangeLocked(project, master string) string {
	var used []*net.IPNet
	for _, r := range []string{master} {
		if _, n, err := net.ParseCIDR(r); err == nil {
			used = append(used, n)
		}
	}
	for _, e := range s.clusters {
		for _, r := range []string{e.cluster.GetClusterIpv4Cidr(), e.cluster.GetPrivateClusterConfig().GetMasterIpv4CidrBlock()} {
			if _, n, err := net.ParseCIDR(r); err == nil {
				used = append(used, n)
			}
		}
	}
	if s.opts.Networks != nil {
		if nets, ok := s.opts.Networks().(SubnetLister); ok {
			for _, sn := range nets.UsableSubnetworks(project) {
				ranges := []string{sn.IPCIDRRange}
				for _, r := range sn.Secondary {
					ranges = append(ranges, r[1])
				}
				for _, r := range ranges {
					if _, n, err := net.ParseCIDR(r); err == nil {
						used = append(used, n)
					}
				}
			}
		}
	}
	for second := 0; second < 96; second += 4 {
		_, c, _ := net.ParseCIDR("10." + strconv.Itoa(second) + ".0.0/14")
		free := true
		for _, u := range used {
			if u.Contains(c.IP) || c.Contains(u.IP) {
				free = false
				break
			}
		}
		if free {
			return c.String()
		}
	}
	return legacyPodRange
}

// NodeNetwork is a running cluster as its nodes join its VPC network.
type NodeNetwork struct {
	// Kind is the backing cluster's name; Cluster the resource name.
	Kind, Cluster string
	// Project is the cluster's; Network and Subnetwork its relative
	// names (projects/P/global/networks/N,
	// projects/P/regions/R/subnetworks/S).
	Project, Network, Subnetwork string
	// PodRange is cluster_ipv4_cidr; ExtraPodRanges the cluster's other
	// pod ranges, its additional ranges and its node pools' own (#2665).
	PodRange       string
	ExtraPodRanges []string
	// NodeTag is the network tag GKE gives every node of the cluster:
	// gke-CLUSTER-HASH-node.
	NodeTag string
	// Pools are the node pools, by name.
	Pools map[string]PoolNetwork
	// FirewallPrefix is gke-CLUSTER-HASH, the automatic firewall rules'
	// names' prefix (firewalls.go); MasterRange the control plane's /28,
	// for a private cluster.
	FirewallPrefix, MasterRange string
	// IPv6Range is a dual-stack cluster's subnetIpv6CidrBlock.
	IPv6Range string
	// ControlPlane is where its control plane answers on the network and
	// whom (controlplane.go).
	ControlPlane ControlPlane
	// Autopilot is an Autopilot cluster, whose one node is the control
	// plane's (the kind control plane, which takes workloads): it is the
	// pool AutopilotPool's node, in the zone AutopilotZone.
	Autopilot                    bool
	AutopilotPool, AutopilotZone string
	// Region is the cluster's region, where its Services' load balancers
	// are; ClusterID its ID, which cloud-provider's load balancer names
	// carry (k8s-ig--ID, k8s-ID-node: GKE's 16 hexadecimal characters;
	// UNVERIFIED, re-read 2026-12-02, kubernetes-engine/docs/concepts/firewall-rules:
	// that it is the cluster's own ID, as Google documents neither).
	Region, ClusterID string
	// L4Subsetting is GKE subsetting for internal LoadBalancer Services:
	// networkConfig.enableL4ilbSubsetting, or a control plane of 1.36 or
	// later, where it "is automatically enabled"
	// (kubernetes-engine/docs/concepts/service-load-balancer, read
	// 2026-12-02).
	L4Subsetting bool
	// MasterVersion is the control plane's version, which chooses the
	// form of a mixed-protocol Service's load balancer (#2365, round 5).
	MasterVersion string
	// MasqAgentAuto is a cluster GKE deploys the ip-masq-agent DaemonSet
	// in by itself (ipmasq.go, #2444), whose ConfigMap its nodes honour
	// without a DaemonSet of the user's.
	MasqAgentAuto bool
}

// subsettingByDefault is whether a control plane of version v has GKE
// subsetting without asking: 1.36 and later.
func subsettingByDefault(v string) bool {
	p := strings.SplitN(v, ".", 3)
	if len(p) < 2 {
		return false
	}
	major, err1 := strconv.Atoi(p[0])
	minor, err2 := strconv.Atoi(p[1])
	return err1 == nil && err2 == nil && (major > 1 || minor >= 36)
}

// AutopilotPool is the node pool an Autopilot cluster's node is reported
// in, as Google names an Autopilot cluster's first pool
// (UNVERIFIED, re-read 2026-12-02: Google documents that it manages
// Autopilot's node pools, not their names).
const AutopilotPool = "default-pool"

// PoolNetwork is what a node pool's nodes are on the network: their
// network tags, service account, secure tags and machine type.
type PoolNetwork struct {
	Tags           []string
	ServiceAccount string
	SecureTags     []string
	MachineType    string
}

// NodeNetworks are the running clusters whose pods have a range of their
// own (not the legacy 10.244.0.0/16), for their nodes to join their
// networks.
func (s *Server) NodeNetworks() []NodeNetwork {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.nodeNetworksLocked("")
}

// nodeNetworksLocked are NodeNetworks, or with only the cluster only's
// whatever its status (#2493: before its create operation is DONE).
func (s *Server) nodeNetworksLocked(only string) []NodeNetwork {
	var out []NodeNetwork
	for name, e := range s.clusters {
		c := e.cluster
		if only != "" && name != only {
			continue
		}
		if only == "" && c.GetStatus() != containerpb.Cluster_RUNNING && c.GetStatus() != containerpb.Cluster_RECONCILING {
			continue
		}
		if c.GetClusterIpv4Cidr() == "" || c.GetClusterIpv4Cidr() == legacyPodRange {
			continue
		}
		nc := c.GetNetworkConfig()
		nn := NodeNetwork{Kind: e.kind, Cluster: name, Project: e.project, Network: relName(nc.GetNetwork()), Subnetwork: relName(nc.GetSubnetwork()),
			PodRange: c.GetClusterIpv4Cidr(), NodeTag: nodeTag(c), Pools: map[string]PoolNetwork{},
			FirewallPrefix: firewallPrefix(c), MasterRange: c.GetPrivateClusterConfig().GetMasterIpv4CidrBlock(),
			IPv6Range: c.GetIpAllocationPolicy().GetSubnetIpv6CidrBlock(), Region: regionOf(c.GetLocation()), ClusterID: c.GetId(),
			L4Subsetting:  c.GetNetworkConfig().GetEnableL4IlbSubsetting() || subsettingByDefault(c.GetCurrentMasterVersion()),
			MasterVersion: c.GetCurrentMasterVersion(), MasqAgentAuto: MasqAgentAuto(c)}
		if r := s.clusterPodRangesLocked(c); len(r) > 1 {
			nn.ExtraPodRanges = r[1:]
		}
		nodeRange := ""
		if s.opts.Networks != nil {
			if l, ok := s.opts.Networks().(SubnetLister); ok {
				for _, sn := range l.UsableSubnetworks(e.project) {
					if relName(sn.Subnetwork) == nn.Subnetwork {
						nodeRange = sn.IPCIDRRange
					}
				}
			}
		}
		nn.ControlPlane = controlPlaneOf(c, nodeRange)
		if c.GetAutopilot().GetEnabled() {
			// Google's service account and the node tag, as a Standard
			// pool's default.
			zone := regionOf(c.GetLocation()) + "-a"
			if len(c.GetLocations()) > 0 {
				zone = c.GetLocations()[0]
			}
			nn.Autopilot, nn.AutopilotPool, nn.AutopilotZone = true, AutopilotPool, zone
			nn.Pools[AutopilotPool] = PoolNetwork{Tags: []string{nn.NodeTag}, ServiceAccount: e.project + "-compute@developer.gserviceaccount.com",
				MachineType: "e2-standard-2"}
		}
		for _, np := range c.GetNodePools() {
			cfg := np.GetConfig()
			sa := cfg.GetServiceAccount()
			if sa == "" || sa == "default" {
				sa = e.project + "-compute@developer.gserviceaccount.com"
			}
			var tags []string
			tags = append(tags, cfg.GetTags()...)
			tags = append(tags, nn.NodeTag)
			var secure []string
			for _, v := range cfg.GetResourceManagerTags().GetTags() {
				if strings.HasPrefix(v, "tagValues/") {
					secure = append(secure, v)
				}
			}
			sort.Strings(secure)
			mt := cfg.GetMachineType()
			if mt == "" {
				mt = "e2-medium"
			}
			nn.Pools[np.GetName()] = PoolNetwork{Tags: tags, ServiceAccount: sa, SecureTags: secure, MachineType: mt}
		}
		out = append(out, nn)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Kind < out[j].Kind })
	return out
}

// nodeTag is the network tag GKE gives a cluster's nodes:
// gke-CLUSTER-HASH-node, the hash eight characters of the cluster's ID
// (kubernetes-engine/docs/concepts/firewall-rules, "Automatically
// created firewall rules").
func nodeTag(c *containerpb.Cluster) string {
	id := c.GetId()
	if len(id) > 8 {
		id = id[:8]
	}
	name := c.GetName()
	if len(name) > 40 {
		name = name[:40]
	}
	return strings.TrimRight("gke-"+name+"-"+id, "-") + "-node"
}

// relName is a network's or subnetwork's relative name, from its
// relative name, its partial or full URL or networkConfig's
// projects/P/... form.
func relName(ref string) string {
	if i := strings.Index(ref, "projects/"); i >= 0 {
		return ref[i:]
	}
	return ref
}
