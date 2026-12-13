package gke

import (
	"context"
	"net/netip"
	"sort"
	"strconv"
	"strings"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Additional pod ranges and shared pod ranges (#2665), as
// kubernetes-engine/docs/how-to/multi-pod-cidr and concepts/alias-ips
// describe them (read 2026-12-13):
//
//   - Discontiguous multi-Pod CIDR: a cluster's additional pod ranges
//     (ipAllocationPolicy.additionalPodRangesConfig.podRangeNames,
//     existing secondary ranges of its subnet, added and removed with
//     UpdateCluster's additionalPodRangesConfig and
//     removedAdditionalPodRangesConfig, gcloud's
//     --additional-pod-ipv4-ranges and --remove-additional-pod-ipv4-ranges),
//     and a node pool's own range (networkConfig.podRange, an existing
//     range, gcloud's --pod-ipv4-range; or createPodRange with
//     podIpv4CidrBlock, a range GKE makes, "/14 that doesn't conflict"
//     when none is given, gcloud's --create-pod-ipv4-range). "A node
//     pool's custom Pod IPv4 address range overrides all Pod IPv4 address
//     ranges defined at the cluster level"; "Adding new Pod IPv4 address
//     ranges to a cluster does not automatically make them available to
//     existing node pools", but a new pool given no range of its own takes
//     its nodes' ranges from one ("These pod ranges can be used by new node
//     pools to allocate pod IPs automatically", the API's reference): here
//     the cluster's default range when its nodes fit there, else the first
//     additional range they fit in. "Routes-based clusters don't support
//     additional Pod ranges or node pool custom Pod ranges."
//   - Each node of such a pool takes its range (sized by the pool's
//     maximum pods per node, maxpods2575.go) of the pool's range, and the
//     automatic gke-CLUSTER-HASH-all rule's sources "include all Pod IPv4
//     addresses"; the pods keep their addresses to every pod range (the
//     node agent's masquerade, kindnet's and kube-proxy's).
//   - Utilization: "Usage/[Total number of IPs in the secondary range],
//     Usage=numNodes*numZones*podIPsPerNode": the cluster's default range's
//     (defaultPodIpv4RangeUtilization), each additional range's
//     (additionalPodRangesConfig.podRangeInfo) and each pool's range's
//     (networkConfig.podIpv4RangeUtilization).
//   - Shared pod ranges: "To share a secondary IP address range, pass it
//     on the command line with --cluster-secondary-range" ("each Pod still
//     gets a unique IP address"); "both the GKE-managed and additional Pod
//     ranges are not shareable across clusters". A shared range is
//     IN_USE_SHAREABLE_POD in ListUsableSubnetworks. Its nodes' ranges
//     come from one allocator for the range, whichever cluster's node asks
//     (internal/cluster's assignNodePodRanges).
//
// UNVERIFIED (re-read 2026-12-13, kubernetes-engine/docs/how-to/multi-pod-cidr:
// Google documents the rules, not their errors): the
// refusals' codes and texts, except the node pool range's minimum, "Pod
// secondary range 'NAME' must have a CIDR block of at least /24"
// (how-to/flexible-pod-cidr); the name GKE gives a pool's range it makes
// (gke-CLUSTER-POOL-pods-HASH here); and that removing a range a node pool
// uses is refused (the pool's range "is immutable").

// smallestPoolPodRange is a node pool range's smallest size: "GKE
// requires a minimum CIDR block of /24 per node pool"
// (how-to/flexible-pod-cidr).
const smallestPoolPodRange = 24

// defaultPoolRangeBits is the size of a pool range GKE makes when none is
// given: "GKE attempts to create a /14 range".
const defaultPoolRangeBits = 14

// PoolPodRanger is a Backend whose nodes take their pod ranges from their
// pool's range, and whose pods keep their addresses to every pod range of
// the cluster (#2665).
type PoolPodRanger interface {
	// ConfigurePoolPodRange is the range pool's nodes take their ranges
	// of from now on ("" for the cluster's).
	ConfigurePoolPodRange(ctx context.Context, kind, pool, cidr string) error
	// SetClusterPodRanges are every pod range of kind's cluster, which
	// its pods' traffic between keeps their addresses.
	SetClusterPodRanges(ctx context.Context, kind string, ranges []string) error
}

// poolPodCIDR is the range np's nodes take theirs of: its own, else c's.
func poolPodCIDR(c *containerpb.Cluster, np *containerpb.NodePool) string {
	if b := np.GetNetworkConfig().GetPodIpv4CidrBlock(); b != "" {
		return b
	}
	return c.GetClusterIpv4Cidr()
}

// isManagedRangeName is whether name is a range GKE makes: a cluster's
// gke-CLUSTER-pods-HASH or Services', or a pool's.
func isManagedRangeName(name string) bool {
	return strings.HasPrefix(name, "gke-") && (strings.Contains(name, "-pods-") || strings.Contains(name, "-services-"))
}

// poolRangeName is the name of the range GKE makes for np of c.
func poolRangeName(c *containerpb.Cluster, np *containerpb.NodePool) string {
	n := "gke-" + c.GetName() + "-" + np.GetName()
	if len(n) > 50 {
		n = n[:50]
	}
	return strings.TrimRight(n, "-") + "-pods-" + idHash(c)
}

// rangeUseLocked says how clusters other than self use subnet's secondary
// range name: "services", "default" (a cluster's own pod range, by
// cluster_secondary_range_name), "additional" or "pool"; and which.
func (s *Server) rangeUseLocked(subnet, name, self string) (use, by string) {
	keys := make([]string, 0, len(s.clusters))
	for n := range s.clusters {
		keys = append(keys, n)
	}
	sort.Strings(keys)
	for _, n := range keys {
		if n == self {
			continue
		}
		c := s.clusters[n].cluster
		if relName(c.GetNetworkConfig().GetSubnetwork()) != subnet {
			continue
		}
		ip := c.GetIpAllocationPolicy()
		switch {
		case ip.GetServicesSecondaryRangeName() == name:
			return "services", n
		case ip.GetClusterSecondaryRangeName() == name:
			return "default", n
		}
		for _, r := range ip.GetAdditionalPodRangesConfig().GetPodRangeNames() {
			if r == name {
				return "additional", n
			}
		}
		for _, np := range c.GetNodePools() {
			if np.GetNetworkConfig().GetPodRange() == name && name != ip.GetClusterSecondaryRangeName() {
				return "pool", n
			}
		}
	}
	return "", ""
}

// checkOwnPodRangeLocked refuses name, a secondary range (cidr) of c's
// subnet, as one of c's additional or node pool ranges (field).
func (s *Server) checkOwnPodRangeLocked(c *containerpb.Cluster, self, field, name, cidr string) error {
	ip := c.GetIpAllocationPolicy()
	subnet := relName(c.GetNetworkConfig().GetSubnetwork())
	if name == ip.GetServicesSecondaryRangeName() {
		return status.Errorf(codes.InvalidArgument, "Invalid value for %s: secondary range %q is the cluster's Services range.", field, name)
	}
	if use, by := s.rangeUseLocked(subnet, name, self); use == "services" {
		return status.Errorf(codes.InvalidArgument, "Invalid value for %s: secondary range %q is already in use by cluster %q for its Services.", field, name, by)
	} else if use != "" {
		return status.Errorf(codes.InvalidArgument, "Invalid value for %s: secondary range %q is already a pod range of cluster %q; additional and node pool pod ranges are not shareable across clusters.", field, name, by)
	}
	p, err := netip.ParsePrefix(cidr)
	if err != nil || !p.Addr().Is4() {
		return status.Errorf(codes.InvalidArgument, "Invalid value for %s: secondary range %q of subnetwork %q is not an IPv4 range.", field, name, subnet)
	}
	for _, r := range instanceRanges {
		if u := netip.MustParsePrefix(r); u.Overlaps(p) {
			return status.Errorf(codes.Unimplemented, "The pod range %s overlaps %s, which the CloudBurrow instance's own cluster uses.", p, u)
		}
	}
	return nil
}

// setAdditionalPodRangesLocked checks a new cluster's additional pod
// ranges and records their info.
func (s *Server) setAdditionalPodRangesLocked(c *containerpb.Cluster, self string) error {
	names := c.GetIpAllocationPolicy().GetAdditionalPodRangesConfig().GetPodRangeNames()
	if len(names) == 0 {
		if c.GetIpAllocationPolicy() != nil {
			c.IpAllocationPolicy.AdditionalPodRangesConfig = nil
		}
		return nil
	}
	names = append([]string(nil), names...)
	c.IpAllocationPolicy.AdditionalPodRangesConfig = nil
	next, err := s.nextAdditionalRangesLocked(c, self, names, nil)
	if err != nil {
		return err
	}
	c.IpAllocationPolicy.AdditionalPodRangesConfig = next
	return nil
}

// nextAdditionalRangesLocked is c's additional pod ranges with add added
// and remove removed.
func (s *Server) nextAdditionalRangesLocked(c *containerpb.Cluster, self string, add, remove []string) (*containerpb.AdditionalPodRangesConfig, error) {
	ip := c.GetIpAllocationPolicy()
	if ip.GetUseRoutes() {
		return nil, status.Error(codes.InvalidArgument, "Routes-based clusters don't support additional Pod ranges: ip_allocation_policy.use_routes must be false.")
	}
	cur := append([]string(nil), ip.GetAdditionalPodRangesConfig().GetPodRangeNames()...)
	has := func(n string) int {
		for i, r := range cur {
			if r == n {
				return i
			}
		}
		return -1
	}
	for _, n := range remove {
		i := has(n)
		if i < 0 {
			return nil, status.Errorf(codes.InvalidArgument, "Pod range %q is not an additional pod range of the cluster.", n)
		}
		for _, np := range c.GetNodePools() {
			if np.GetNetworkConfig().GetPodRange() == n {
				return nil, status.Errorf(codes.FailedPrecondition, "Pod range %q cannot be removed: node pool %q uses it; delete the node pool first.", n, np.GetName())
			}
		}
		cur = append(cur[:i], cur[i+1:]...)
	}
	var secondary map[string]string
	if len(add) > 0 {
		subnet := relName(c.GetNetworkConfig().GetSubnetwork())
		var ok bool
		if _, secondary, ok = s.subnetOf(subnet); !ok {
			return nil, status.Errorf(codes.InvalidArgument, "Subnetwork %q does not exist.", subnet)
		}
		for _, n := range add {
			n = strings.TrimSpace(n)
			const field = "additional_pod_ranges_config.pod_range_names"
			if n == "" {
				return nil, status.Errorf(codes.InvalidArgument, "Invalid value for %s: an empty range name.", field)
			}
			if has(n) >= 0 {
				return nil, status.Errorf(codes.InvalidArgument, "Invalid value for %s: pod range %q is already an additional pod range of the cluster.", field, n)
			}
			if n == ip.GetClusterSecondaryRangeName() {
				return nil, status.Errorf(codes.InvalidArgument, "Invalid value for %s: pod range %q is the cluster's default pod range.", field, n)
			}
			cidr, ok := secondary[n]
			if !ok {
				return nil, status.Errorf(codes.InvalidArgument, "Invalid value for %s: secondary range %q does not exist in subnetwork %q.", field, n, subnet)
			}
			if err := s.checkOwnPodRangeLocked(c, self, field, n, cidr); err != nil {
				return nil, err
			}
			p := netip.MustParsePrefix(cidr)
			if p.Bits() > smallestPodRange {
				return nil, status.Errorf(codes.InvalidArgument, "Invalid value for %s: %s is smaller than /%d, the smallest pod range.", field, p, smallestPodRange)
			}
			cur = append(cur, n)
		}
	}
	if len(cur) == 0 {
		return nil, nil
	}
	out := &containerpb.AdditionalPodRangesConfig{PodRangeNames: cur}
	for _, n := range cur {
		out.PodRangeInfo = append(out.PodRangeInfo, &containerpb.RangeInfo{RangeName: n})
	}
	return out, nil
}

// setPoolPodRangeLocked checks and completes np's pod range, of c's
// (a new cluster's, when creating) subnet; c's other pools are placed.
// A range GKE is to make (createPodRange) is added to the subnet by
// addPoolPodRanges.
func (s *Server) setPoolPodRangeLocked(c *containerpb.Cluster, np *containerpb.NodePool, project, self string) error {
	nc := np.GetNetworkConfig()
	r, b, create := strings.TrimSpace(nc.GetPodRange()), strings.TrimSpace(nc.GetPodIpv4CidrBlock()), nc.GetCreatePodRange()
	ip := c.GetIpAllocationPolicy()
	own := ip.GetClusterSecondaryRangeName()
	custom := create || (r != "" && r != own) || (b != "" && b != c.GetClusterIpv4Cidr())
	if !custom {
		if nc != nil {
			nc.PodRange, nc.PodIpv4CidrBlock = "", ""
		}
		return s.placeDefaultPoolLocked(c, np)
	}
	if usesRoutes(c) {
		return status.Errorf(codes.InvalidArgument, "Node pool %q: routes-based clusters don't support node pool custom Pod ranges: ip_allocation_policy.use_routes must be false.", np.GetName())
	}
	if c.GetAutopilot().GetEnabled() {
		return status.Errorf(codes.InvalidArgument, "Node pool %q: node pool custom Pod ranges require a Standard cluster.", np.GetName())
	}
	subnet := relName(c.GetNetworkConfig().GetSubnetwork())
	_, secondary, ok := s.subnetOf(subnet)
	if !ok {
		return status.Errorf(codes.InvalidArgument, "Subnetwork %q does not exist.", subnet)
	}
	field := "node_pool.network_config.pod_range"
	var p netip.Prefix
	if create {
		field = "node_pool.network_config.pod_ipv4_cidr_block"
		if r == "" {
			r = poolRangeName(c, np)
		}
		if _, exists := secondary[r]; exists {
			return status.Errorf(codes.AlreadyExists, "Node pool %q: secondary range %q already exists in subnetwork %q; use it with network_config.pod_range and create_pod_range false.", np.GetName(), r, subnet)
		}
		if b == "" {
			b = "/" + strconv.Itoa(defaultPoolRangeBits)
		}
		q, bits, err := parseRange(field, b)
		if err != nil {
			return err
		}
		if bits < 9 || bits > smallestPoolPodRange {
			return status.Errorf(codes.InvalidArgument, "Pod secondary range '%s' must have a CIDR block of at least /%d (and at most /9).", r, smallestPoolPodRange)
		}
		inst := make([]netip.Prefix, 0, len(instanceRanges))
		for _, x := range instanceRanges {
			inst = append(inst, netip.MustParsePrefix(x))
		}
		used := append(s.usedRangesLocked(project, c.GetPrivateClusterConfig().GetMasterIpv4CidrBlock(), relName(c.GetNetworkConfig().GetNetwork())), inst...)
		used = append(used, clusterOwnPrefixes(c)...)
		if !q.IsValid() {
			all := append(s.usedRangesLocked(project, c.GetPrivateClusterConfig().GetMasterIpv4CidrBlock(), ""), inst...)
			all = append(all, clusterOwnPrefixes(c)...)
			var ok bool
			if q, ok = freeRange(bits, all); !ok {
				return status.Errorf(codes.ResourceExhausted, "No free /%d range for node pool %q's pods in 10.0.0.0/8.", bits, np.GetName())
			}
		} else if u, hit := overlapsAny(q, used); hit {
			return status.Errorf(codes.InvalidArgument, "Invalid IPCidrRange: %s conflicts with %s, already in use in the network.", q, u)
		}
		p = q
	} else {
		if b != "" {
			return status.Errorf(codes.InvalidArgument, "Node pool %q: network_config.pod_ipv4_cidr_block may be given only with create_pod_range; name an existing range with network_config.pod_range.", np.GetName())
		}
		cidr, ok := secondary[r]
		if !ok {
			return status.Errorf(codes.InvalidArgument, "Node pool %q: secondary range %q does not exist in subnetwork %q.", np.GetName(), r, subnet)
		}
		if err := s.checkOwnPodRangeLocked(c, self, field, r, cidr); err != nil {
			return err
		}
		p = netip.MustParsePrefix(cidr)
		if p.Bits() > smallestPoolPodRange {
			return status.Errorf(codes.InvalidArgument, "Pod secondary range '%s' must have a CIDR block of at least /%d.", r, smallestPoolPodRange)
		}
	}
	if np.NetworkConfig == nil {
		np.NetworkConfig = &containerpb.NodeNetworkConfig{}
	}
	np.NetworkConfig.PodRange, np.NetworkConfig.PodIpv4CidrBlock, np.NetworkConfig.CreatePodRange = r, p.String(), create
	// The pool's nodes, and every other pool's on the range, fit in it.
	return podSpaceErr(withPool(c, np), nil)
}

// clusterOwnPrefixes are c's pod ranges a new range must not overlap:
// its default and its pools' (a new cluster's are in no subnet yet).
func clusterOwnPrefixes(c *containerpb.Cluster) []netip.Prefix {
	var out []netip.Prefix
	for _, r := range append([]string{c.GetClusterIpv4Cidr()}, poolCIDRs(c)...) {
		if p, err := netip.ParsePrefix(r); err == nil {
			out = append(out, p.Masked())
		}
	}
	return out
}

// poolCIDRs are c's pools' own ranges.
func poolCIDRs(c *containerpb.Cluster) []string {
	var out []string
	for _, np := range c.GetNodePools() {
		if b := np.GetNetworkConfig().GetPodIpv4CidrBlock(); b != "" {
			out = append(out, b)
		}
	}
	return out
}

// withPool is c with np among its pools (in place of one of its name).
func withPool(c *containerpb.Cluster, np *containerpb.NodePool) *containerpb.Cluster {
	cp := &containerpb.Cluster{ClusterIpv4Cidr: c.GetClusterIpv4Cidr(), Autopilot: c.GetAutopilot()}
	for _, o := range c.GetNodePools() {
		if o.GetName() != np.GetName() {
			cp.NodePools = append(cp.NodePools, o)
		}
	}
	cp.NodePools = append(cp.NodePools, np)
	return cp
}

// placeDefaultPoolLocked gives np, a pool asking for no range of its own,
// the cluster's default range when its nodes fit there, else the first
// of the cluster's additional ranges they fit in ("These pod ranges can be
// used by new node pools to allocate pod IPs automatically").
func (s *Server) placeDefaultPoolLocked(c *containerpb.Cluster, np *containerpb.NodePool) error {
	first := podSpaceErr(withPool(c, np), nil)
	names := c.GetIpAllocationPolicy().GetAdditionalPodRangesConfig().GetPodRangeNames()
	if first == nil || len(names) == 0 {
		return first
	}
	_, secondary, ok := s.subnetOf(relName(c.GetNetworkConfig().GetSubnetwork()))
	if !ok {
		return first
	}
	for _, n := range names {
		cidr, ok := secondary[n]
		if !ok {
			continue
		}
		try := proto.Clone(np).(*containerpb.NodePool)
		if try.NetworkConfig == nil {
			try.NetworkConfig = &containerpb.NodeNetworkConfig{}
		}
		try.NetworkConfig.PodRange, try.NetworkConfig.PodIpv4CidrBlock = n, cidr
		if podSpaceErr(withPool(c, try), nil) == nil {
			if np.NetworkConfig == nil {
				np.NetworkConfig = &containerpb.NodeNetworkConfig{}
			}
			np.NetworkConfig.PodRange, np.NetworkConfig.PodIpv4CidrBlock = n, cidr
			return nil
		}
	}
	return first
}

// clusterPodRangesLocked are every pod range of c: its default, its
// additional ranges' and its pools' own, each once.
func (s *Server) clusterPodRangesLocked(c *containerpb.Cluster) []string {
	seen := map[string]bool{}
	var out []string
	add := func(r string) {
		if r != "" && r != legacyPodRange && !seen[r] {
			seen[r] = true
			out = append(out, r)
		}
	}
	add(c.GetClusterIpv4Cidr())
	if names := c.GetIpAllocationPolicy().GetAdditionalPodRangesConfig().GetPodRangeNames(); len(names) > 0 {
		if _, secondary, ok := s.subnetOf(relName(c.GetNetworkConfig().GetSubnetwork())); ok {
			for _, n := range names {
				add(secondary[n])
			}
		}
	}
	for _, r := range poolCIDRs(c) {
		add(r)
	}
	return out
}

// withPodRangeView completes c (a copy) as the API returns it: each
// pool's range (the cluster's default for one of no range of its own)
// and every range's utilization.
func withPodRangeView(c *containerpb.Cluster) {
	ip := c.GetIpAllocationPolicy()
	if ip == nil || ip.GetUseRoutes() || c.GetClusterIpv4Cidr() == "" {
		return
	}
	used := map[string]uint64{}
	for _, np := range c.GetNodePools() {
		used[poolPodCIDR(c, np)] += uint64(poolNodes(np, len(np.GetLocations()))) << (32 - poolRangeBits(np))
	}
	util := func(cidr string) float64 {
		p, err := netip.ParsePrefix(cidr)
		if err != nil || !p.Addr().Is4() {
			return 0
		}
		return float64(used[cidr]) / float64(uint64(1)<<(32-p.Bits()))
	}
	ip.DefaultPodIpv4RangeUtilization = util(c.GetClusterIpv4Cidr())
	byName := map[string]string{}
	for _, np := range c.GetNodePools() {
		if np.NetworkConfig == nil {
			np.NetworkConfig = &containerpb.NodeNetworkConfig{}
		}
		nc := np.NetworkConfig
		if nc.PodIpv4CidrBlock == "" {
			nc.PodRange, nc.PodIpv4CidrBlock = ip.GetClusterSecondaryRangeName(), c.GetClusterIpv4Cidr()
		}
		byName[nc.PodRange] = nc.PodIpv4CidrBlock
		nc.PodIpv4RangeUtilization = util(nc.PodIpv4CidrBlock)
	}
	for _, ri := range ip.GetAdditionalPodRangesConfig().GetPodRangeInfo() {
		ri.Utilization = util(byName[ri.GetRangeName()])
	}
}

// updateAdditionalPodRanges adds and removes c's additional pod ranges
// (UpdateCluster's additional_pod_ranges_config and
// removed_additional_pod_ranges_config).
func (s *Server) updateAdditionalPodRanges(p parsed, add, remove []string) (*containerpb.Operation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, err := s.readyLocked(p)
	if err != nil {
		return nil, err
	}
	c := e.cluster
	next, err := s.nextAdditionalRangesLocked(c, resourceName(p.project, p.location, p.cluster), add, remove)
	if err != nil {
		return nil, err
	}
	kind := e.kind
	return s.startSettingLocked(p, e, containerpb.Operation_UPDATE_CLUSTER, func(ctx context.Context) error {
		s.mu.Lock()
		c.IpAllocationPolicy.AdditionalPodRangesConfig = next
		s.mu.Unlock()
		return s.syncPodRanges(ctx, kind)
	}, func() { c.IpAllocationPolicy.AdditionalPodRangesConfig = next }), nil
}

// syncPodRanges gives kind's cluster's firewall rules and backend its pod
// ranges as they are: the gke-CLUSTER-HASH-all rule's sources "include all
// Pod IPv4 addresses".
func (s *Server) syncPodRanges(ctx context.Context, kind string) error {
	s.mu.Lock()
	var c *containerpb.Cluster
	for _, e := range s.clusters {
		if e.kind == kind {
			c = e.cluster
		}
	}
	if c == nil || usesRoutes(c) {
		s.mu.Unlock()
		return nil
	}
	ranges := s.clusterPodRangesLocked(c)
	spec := firewallSpec(c)
	s.mu.Unlock()
	if len(ranges) > 1 {
		spec.ExtraPodRanges = ranges[1:]
	}
	if fw := s.clusterFirewalls(); fw != nil && spec.PodRange != "" {
		if err := fw.SetClusterFirewalls(spec); err != nil {
			return status.Errorf(codes.Internal, "Updating the cluster's firewall rules failed: %v", err)
		}
	}
	if pr, ok := s.backend.(PoolPodRanger); ok {
		if err := pr.SetClusterPodRanges(ctx, kind, ranges); err != nil {
			return status.Errorf(codes.Internal, "Setting the cluster's pod ranges failed: %v", err)
		}
	}
	return nil
}

// configurePoolPodRange records np's range with the backend and the
// cluster's ranges with its firewall rules and backend, before np's nodes
// are made.
func (s *Server) configurePoolPodRange(ctx context.Context, kind string, np *containerpb.NodePool) error {
	pr, ok := s.backend.(PoolPodRanger)
	if !ok {
		return nil
	}
	if err := pr.ConfigurePoolPodRange(ctx, kind, np.GetName(), np.GetNetworkConfig().GetPodIpv4CidrBlock()); err != nil {
		return status.Errorf(codes.Internal, "Setting node pool %q's pod range failed: %v", np.GetName(), err)
	}
	if np.GetNetworkConfig().GetPodIpv4CidrBlock() == "" {
		return nil
	}
	return s.syncPodRanges(ctx, kind)
}

// addPoolPodRanges adds the ranges GKE makes for pools (createPodRange)
// to subnet.
func (s *Server) addPoolPodRanges(subnet string, pools ...*containerpb.NodePool) error {
	sr := s.subnetRanges()
	if sr == nil {
		return nil
	}
	for _, np := range pools {
		nc := np.GetNetworkConfig()
		if nc.GetCreatePodRange() && nc.GetPodRange() != "" {
			if err := sr.AddPodRange(subnet, nc.GetPodRange(), nc.GetPodIpv4CidrBlock()); err != nil {
				return status.Errorf(codes.Internal, "Adding node pool %q's pod range to the subnetwork failed: %v", np.GetName(), err)
			}
		}
	}
	return nil
}

// removePoolPodRanges removes the ranges GKE made for pools from subnet.
func (s *Server) removePoolPodRanges(subnet string, pools ...*containerpb.NodePool) error {
	sr := s.subnetRanges()
	if sr == nil {
		return nil
	}
	for _, np := range pools {
		nc := np.GetNetworkConfig()
		if nc.GetCreatePodRange() && nc.GetPodRange() != "" {
			if err := sr.RemovePodRange(subnet, nc.GetPodRange()); err != nil {
				return status.Errorf(codes.Internal, "Removing node pool %q's pod range from the subnetwork failed: %v", np.GetName(), err)
			}
		}
	}
	return nil
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
