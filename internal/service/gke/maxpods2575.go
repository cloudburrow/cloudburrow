package gke

import (
	"context"
	"net/netip"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Maximum pods per node (#2575), as kubernetes-engine/docs/how-to/
// flexible-pod-cidr describes it (read 2026-12-07):
//
//   - "You can only configure the maximum Pods per node in VPC-native
//     clusters." A Standard cluster's default (defaultMaxPodsConstraint)
//     is 110 when not given ("If omitted, Kubernetes assigns the default
//     value of 110"), at most 512 ("Standard clusters can be configured
//     to allow up to 512 Pods per node"); a node pool's
//     (maxPodsConstraint) "overrides the cluster-level default maximum",
//     which applies when it is not given. Neither changes after creation
//     ("You cannot change this setting after the cluster or node pool is
//     created"): no update request carries them.
//   - Each node takes a range of the cluster's pod range of
//     M = 31 - ceil(log2(Q)) bits for Q pods ("The block always contains
//     at least twice as many addresses as the maximum number of Pods per
//     node"): /28 for 8, /27 for 9 to 16, ..., /24 for 65 to 128 (110,
//     the default), /23 for 129 to 256, /22 for 257 to 512. The node
//     pool reports it as podIpv4CidrSize.
//   - "Node creation is limited by the number of available addresses in
//     the Pod address range": a /21 holds 8 nodes of 110 pods, or 128 of
//     8. GKE's message for a node it cannot make is "Instance [node name]
//     creation failed: IP space of [cluster subnet] is exhausted"
//     (concepts/alias-ips, read 2026-12-07).
//   - "The smallest IP address range you can create without using
//     discontiguous multi-Pod CIDR is /28 ... 1 node with a maximum of 8
//     Pods" (concepts/alias-ips).
//   - Autopilot "choose[s] the maximum Pods per node" itself, "Set
//     dynamically to any value between 8 and 256" (kubernetes-engine/
//     quotas, read 2026-12-07): an Autopilot cluster's is not given. Here
//     its one node keeps a /24 of 110 pods.
//
// UNVERIFIED (re-read 2026-12-07; Google documents the rules, not their
// errors): the refusals' codes and texts, 8 as the smallest maximum (the
// table's and Autopilot's), and that an Autopilot cluster given
// defaultMaxPodsConstraint is refused. A request whose node ranges do not
// fit the pod range is refused when made, with GKE's exhaustion message,
// rather than making the nodes that fit.

// DefaultMaxPodsPerNode is a Standard node's maximum pods by default.
const DefaultMaxPodsPerNode = 110

// The smallest and largest maximum pods per node.
const (
	minMaxPodsPerNode = 8
	maxMaxPodsPerNode = 512
)

// PodsPerNodeConfigurer is a Backend whose nodes take pod ranges sized by
// their pools' maximum pods per node (#2575).
type PodsPerNodeConfigurer interface {
	// ConfigurePodsPerNode records pool's maximum pods per node and its
	// nodes' pod range size (/bits) for the nodes it gets from now on.
	ConfigurePodsPerNode(ctx context.Context, kind, pool string, maxPods, bits int) error
	// AssignsPodRanges is whether kind's nodes take ranges of their
	// pools' sizes: a cluster made before #2575 gives each a /24.
	AssignsPodRanges(kind string) bool
}

// ControlPlanePodRanger is a Backend whose next Create of kind gives a
// Standard cluster's control plane node a pod range outside the
// cluster's (#2575): GKE's control plane takes none of it.
type ControlPlanePodRanger interface {
	SetControlPlanePodRange(kind, cidr string)
}

// podRangeBits is M = 31 - ceil(log2(q)), a node's pod range size for q
// pods.
func podRangeBits(q int64) int {
	b := 0
	for int64(1)<<b < q {
		b++
	}
	return 31 - b
}

func checkMaxPods(field string, q int64) error {
	if q < minMaxPodsPerNode || q > maxMaxPodsPerNode {
		return status.Errorf(codes.InvalidArgument, "Invalid value for %s: %d; the maximum pods per node must be between %d and %d.",
			field, q, minMaxPodsPerNode, maxMaxPodsPerNode)
	}
	return nil
}

// usesRoutes is whether c is a routes-based cluster.
func usesRoutes(c *containerpb.Cluster) bool { return c.GetIpAllocationPolicy().GetUseRoutes() }

// setClusterMaxPods checks and completes a new cluster's maximum pods per
// node and its node pools'.
func setClusterMaxPods(c *containerpb.Cluster) error {
	d := c.GetDefaultMaxPodsConstraint()
	given := d.GetMaxPodsPerNode() != 0
	if c.GetAutopilot().GetEnabled() {
		if given {
			return status.Error(codes.InvalidArgument, "Autopilot clusters do not support default_max_pods_constraint: GKE chooses an Autopilot node's maximum pods.")
		}
		c.DefaultMaxPodsConstraint = nil
		return nil
	}
	switch {
	case given && usesRoutes(c):
		return status.Error(codes.InvalidArgument, "default_max_pods_constraint can be set only for a VPC-native cluster: ip_allocation_policy.use_routes must be false.")
	case given:
		if err := checkMaxPods("cluster.default_max_pods_constraint.max_pods_per_node", d.GetMaxPodsPerNode()); err != nil {
			return err
		}
	case usesRoutes(c):
		c.DefaultMaxPodsConstraint = nil
	default:
		c.DefaultMaxPodsConstraint = &containerpb.MaxPodsConstraint{MaxPodsPerNode: DefaultMaxPodsPerNode}
	}
	for _, np := range c.NodePools {
		if err := setPoolMaxPods(c, np, "cluster.node_pools[].max_pods_constraint.max_pods_per_node"); err != nil {
			return err
		}
	}
	return nil
}

// setPoolMaxPods checks and completes np's maximum pods per node, the
// cluster's default when not given, and its podIpv4CidrSize.
func setPoolMaxPods(c *containerpb.Cluster, np *containerpb.NodePool, field string) error {
	q := np.GetMaxPodsConstraint().GetMaxPodsPerNode()
	if usesRoutes(c) {
		if q != 0 {
			return status.Errorf(codes.InvalidArgument, "Node pool %q: max_pods_constraint can be set only for a VPC-native cluster: ip_allocation_policy.use_routes must be false.", np.GetName())
		}
		np.MaxPodsConstraint, np.PodIpv4CidrSize = nil, 24
		return nil
	}
	if q == 0 {
		q = c.GetDefaultMaxPodsConstraint().GetMaxPodsPerNode()
		if q == 0 {
			q = DefaultMaxPodsPerNode
		}
	} else if err := checkMaxPods(field, q); err != nil {
		return err
	}
	np.MaxPodsConstraint = &containerpb.MaxPodsConstraint{MaxPodsPerNode: q}
	np.PodIpv4CidrSize = int32(podRangeBits(q))
	return nil
}

// poolRangeBits is np's nodes' pod range size: its podIpv4CidrSize, /24
// for a pool made before #2575.
func poolRangeBits(np *containerpb.NodePool) int {
	if b := np.GetPodIpv4CidrSize(); b > 0 {
		return int(b)
	}
	return 24
}

// podSpaceErr refuses node ranges that do not fit c's pod range: each
// node of c's pools (with a node count of nodes[pool] when given) and an
// Autopilot cluster's node, ranges of their pools' sizes. GKE packs them
// in order of size, so they fit when their sizes add up to the range's at
// most and none is larger than it.
func podSpaceErr(c *containerpb.Cluster, nodes map[string]int) error {
	p, err := netip.ParsePrefix(c.GetClusterIpv4Cidr())
	if err != nil || !p.Addr().Is4() {
		return nil
	}
	room := uint64(1) << (32 - p.Bits())
	var need uint64
	add := func(pool string, n, bits int) error {
		if n <= 0 {
			return nil
		}
		if bits < p.Bits() {
			return status.Errorf(codes.ResourceExhausted, "Instance creation failed: IP space of %s is exhausted: node pool %q's nodes each need a /%d.", p, pool, bits)
		}
		need += uint64(n) << (32 - bits)
		return nil
	}
	if c.GetAutopilot().GetEnabled() {
		if err := add("", 1, 24); err != nil {
			return err
		}
	}
	for _, np := range c.GetNodePools() {
		n, ok := nodes[np.GetName()]
		if !ok {
			n = poolNodes(np, len(np.GetLocations()))
		}
		if err := add(np.GetName(), n, poolRangeBits(np)); err != nil {
			return err
		}
	}
	if need > room {
		return status.Errorf(codes.ResourceExhausted, "Instance creation failed: IP space of %s is exhausted: the cluster's nodes need %d of its %d addresses (each node takes a range of its node pool's maximum pods per node).", p, need, room)
	}
	return nil
}

// controlPlanePodRangeLocked is a /24 for a new Standard cluster's kind
// control plane node's pods, which GKE's control plane does not have
// (gkemaxpods.go in internal/cluster): none of the cluster's ranges, of
// project's networks' (every network's, as a cluster's pod range is
// picked) or of the instance's own Services' 10.96.0.0/16, from the
// rest of the instance's reserved 10.96.0.0/12, which no cluster's pods
// may have (instanceRanges), the highest first; "" if none is free.
func (s *Server) controlPlanePodRangeLocked(c *containerpb.Cluster, project string) string {
	used := s.usedRangesLocked(project, c.GetPrivateClusterConfig().GetMasterIpv4CidrBlock(), "")
	for _, r := range []string{c.GetClusterIpv4Cidr(), c.GetServicesIpv4Cidr(), "10.96.0.0/16"} {
		if p, err := netip.ParsePrefix(r); err == nil {
			used = append(used, p.Masked())
		}
	}
	for v := uint32(10)<<24 | 111<<16 | 255<<8; v >= uint32(10)<<24|97<<16; v -= 1 << 8 {
		p := netip.PrefixFrom(netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), 0}), 24)
		if _, ok := overlapsAny(p, used); !ok {
			return p.String()
		}
	}
	return ""
}

// configurePodsPerNode records np's maximum pods per node with the
// backend, for the nodes it makes.
func (s *Server) configurePodsPerNode(ctx context.Context, kind string, np *containerpb.NodePool) error {
	pc, ok := s.backend.(PodsPerNodeConfigurer)
	q := np.GetMaxPodsConstraint().GetMaxPodsPerNode()
	if !ok || q == 0 {
		return nil
	}
	if err := pc.ConfigurePodsPerNode(ctx, kind, np.GetName(), int(q), poolRangeBits(np)); err != nil {
		return status.Errorf(codes.Internal, "Setting node pool %q's maximum pods per node failed: %v", np.GetName(), err)
	}
	return nil
}

// checkPoolOnOldCluster refuses a node pool of other than 110 pods per
// node on a cluster made before #2575, whose nodes each take a /24.
func (s *Server) checkPoolOnOldCluster(kind string, np *containerpb.NodePool) error {
	pc, ok := s.backend.(PodsPerNodeConfigurer)
	if !ok || pc.AssignsPodRanges(kind) || poolRangeBits(np) == 24 {
		return nil
	}
	return status.Errorf(codes.Unimplemented, "Node pool %q: this cluster was made before CloudBurrow served maximum pods per node, and its nodes each take a /24; make the cluster again to use %d pods per node.",
		np.GetName(), np.GetMaxPodsConstraint().GetMaxPodsPerNode())
}

// additionalPodRangesErr refuses additional pod ranges (discontiguous
// multi-Pod CIDR, kubernetes-engine/docs/how-to/multi-pod-cidr): a
// cluster's additionalPodRangesConfig, and a node pool's own pod range
// (networkConfig's podRange, createPodRange or podIpv4CidrBlock other than
// the cluster's), whose nodes CloudBurrow does not give ranges of it yet
// (#2665).
func additionalPodRangesErr(c *containerpb.Cluster, pools ...*containerpb.NodePool) error {
	if len(c.GetIpAllocationPolicy().GetAdditionalPodRangesConfig().GetPodRangeNames()) > 0 {
		return status.Error(codes.Unimplemented, "Additional pod ranges (ip_allocation_policy.additional_pod_ranges_config, discontiguous multi-Pod CIDR) are not served by CloudBurrow yet (#2665).")
	}
	own := c.GetIpAllocationPolicy().GetClusterSecondaryRangeName()
	for _, np := range pools {
		nc := np.GetNetworkConfig()
		r, b := nc.GetPodRange(), nc.GetPodIpv4CidrBlock()
		if nc.GetCreatePodRange() || (r != "" && r != own) || (b != "" && b != c.GetClusterIpv4Cidr()) {
			return status.Errorf(codes.Unimplemented, "Node pool %q: a node pool's own pod range (network_config.pod_range, create_pod_range, pod_ipv4_cidr_block; discontiguous multi-Pod CIDR) is not served by CloudBurrow yet (#2665).", np.GetName())
		}
	}
	return nil
}
