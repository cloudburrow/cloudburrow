package gke

import (
	"net/netip"
	"sort"
	"strconv"
	"strings"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// A cluster's pod and Services ranges as it asks for them (#2546),
// as kubernetes-engine/docs/concepts/alias-ips and how-to/alias-ips
// describe them (read 2026-12-05):
//
//   - The Services take their ClusterIPs from "a GKE-managed range:
//     34.118.224.0/20 by default" in Autopilot clusters of 1.27 or later
//     and Standard clusters of 1.29 or later (every version served here),
//     for which "GKE doesn't create a separate secondary IP address range
//     for Services". A size alone (servicesIpv4CidrBlock "/N") still
//     "uses the GKE-managed range to obtain the sub-range of addresses":
//     here its first /N, N from 20 (the managed range's own size; a
//     larger size is refused, UNVERIFIED wording) to 27 ("the smallest
//     possible Service address range when the secondary range assignment
//     method is managed by GKE"). A range (servicesIpv4CidrBlock
//     "10.4.0.0/19") "creates the subnet's secondary range for Services",
//     named gke-CLUSTER-services-HASH (the ^gke-.*-services-[abcdef0-9]{8}
//     names Google says can't be shared), /16 ("largest possible") to /28
//     ("smallest possible ... user-managed"); a range name
//     (servicesSecondaryRangeName) uses an existing secondary range of the
//     cluster's subnet, which no other cluster may use ("service ranges
//     are unique to a given cluster").
//   - The pods take theirs from the given clusterIpv4CidrBlock (a range,
//     or "/N" for a free range of that size GKE picks), made a
//     GKE-managed secondary range (podsecondary.go), or from the whole of
//     clusterSecondaryRangeName, "an existing secondary IP address range
//     in the specified SUBNET_NAME"; with neither, the /14 of podrange.go.
//
// Error texts are UNVERIFIED (re-read 2026-12-05: Google documents the
// rules, not their messages).
//
// Since #2575 a pod range may be as small as /28, and its nodes take
// ranges sized by their pools' maximum pods per node (maxpods2575.go);
// the control plane takes none of it.
//
// CloudBurrow's limit, refused 501: a pod range that overlaps the
// instance's own cluster's ranges. A user-managed pod range shared by
// clusters and additional pod ranges are podranges2665.go's (#2665).

// smallestPodRange is the smallest pod range: "The smallest IP address
// range you can create without using discontiguous multi-Pod CIDR is
// /28" (kubernetes-engine/docs/concepts/alias-ips, read 2026-12-07).
const smallestPodRange = 28

// managedServicesRange is GKE's managed Services range.
const managedServicesRange = "34.118.224.0/20"

// instanceRanges are the instance's own kind cluster's pod and Service
// ranges (compute.ClusterCIDRs), which a cluster's pods cannot have.
var instanceRanges = []string{"10.244.0.0/16", "10.96.0.0/12"}

// servicesRangeName is the name of c's GKE-managed Services secondary
// range, gke-CLUSTER-services-HASH, HASH as the pods' (podRangeName).
func servicesRangeName(c *containerpb.Cluster) string {
	return strings.TrimSuffix(podRangeName(c), "-pods-"+idHash(c)) + "-services-" + idHash(c)
}

// idHash is the first eight characters of c's ID.
func idHash(c *containerpb.Cluster) string {
	id := c.GetId()
	if len(id) > 8 {
		id = id[:8]
	}
	return id
}

// managedServicesRangeOf is c's GKE-managed Services secondary range's
// name, "" if it has none.
func managedServicesRangeOf(c *containerpb.Cluster) string {
	if n := c.GetIpAllocationPolicy().GetServicesSecondaryRangeName(); n != "" && n == servicesRangeName(c) {
		return n
	}
	return ""
}

// subnetOf is the subnetwork rel (projects/P/regions/R/subnetworks/S)
// as the Networks list it: its primary range and secondary ranges by
// name, and whether it was found.
func (s *Server) subnetOf(rel string) (primary string, secondary map[string]string, ok bool) {
	p := strings.Split(rel, "/")
	if len(p) < 2 || s.opts.Networks == nil {
		return "", nil, false
	}
	l, isLister := s.opts.Networks().(SubnetLister)
	if !isLister {
		return "", nil, false
	}
	for _, sn := range l.UsableSubnetworks(p[1]) {
		if relName(sn.Subnetwork) != rel {
			continue
		}
		secondary = map[string]string{}
		for _, r := range sn.Secondary {
			secondary[r[0]] = r[1]
		}
		return sn.IPCIDRRange, secondary, true
	}
	return "", nil, false
}

// usedRangesLocked are the ranges a given range of a new cluster on
// network (a relative name) must not overlap: the control plane's /28
// master, every cluster's pod and control plane ranges, and the
// network's subnets' ranges (a subnet's ranges are unique within its
// network, not its project); "" for every network of the project.
func (s *Server) usedRangesLocked(project, master, network string) []netip.Prefix {
	var used []netip.Prefix
	add := func(r string) {
		if p, err := netip.ParsePrefix(r); err == nil {
			used = append(used, p.Masked())
		}
	}
	add(master)
	for _, e := range s.clusters {
		add(e.cluster.GetClusterIpv4Cidr())
		add(e.cluster.GetPrivateClusterConfig().GetMasterIpv4CidrBlock())
	}
	if s.opts.Networks != nil {
		if nets, ok := s.opts.Networks().(SubnetLister); ok {
			for _, sn := range nets.UsableSubnetworks(project) {
				if network != "" && relName(sn.Network) != network {
					continue
				}
				add(sn.IPCIDRRange)
				for _, r := range sn.Secondary {
					add(r[1])
				}
			}
		}
	}
	return used
}

func overlapsAny(p netip.Prefix, l []netip.Prefix) (netip.Prefix, bool) {
	for _, u := range l {
		if u.Overlaps(p) {
			return u, true
		}
	}
	return netip.Prefix{}, false
}

// parseRange parses a range field: a CIDR (a network address), or "/N"
// (bits N, a zero prefix).
func parseRange(field, v string) (netip.Prefix, int, error) {
	v = strings.TrimSpace(v)
	if rest, ok := strings.CutPrefix(v, "/"); ok {
		n, err := strconv.Atoi(rest)
		if err != nil || n < 0 || n > 32 {
			return netip.Prefix{}, 0, status.Errorf(codes.InvalidArgument, "Invalid value for %s: %q is not a CIDR range or /N size.", field, v)
		}
		return netip.Prefix{}, n, nil
	}
	p, err := netip.ParsePrefix(v)
	if err != nil || !p.Addr().Is4() {
		return netip.Prefix{}, 0, status.Errorf(codes.InvalidArgument, "Invalid value for %s: %q is not an IPv4 CIDR range.", field, v)
	}
	if p.Masked() != p {
		return netip.Prefix{}, 0, status.Errorf(codes.InvalidArgument, "Invalid value for %s: %q is not a network address; did you mean %s?", field, v, p.Masked())
	}
	return p, p.Bits(), nil
}

func firstOf(v ...string) string {
	for _, s := range v {
		if strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

// rangeUsersLocked names the clusters (other than self) of subnet that use
// its secondary range name, and whether one uses it for its Services.
func (s *Server) rangeUsersLocked(subnet, name, self string) (users []string, services bool) {
	for n, e := range s.clusters {
		if n == self {
			continue
		}
		c := e.cluster
		if relName(c.GetNetworkConfig().GetSubnetwork()) != subnet {
			continue
		}
		for _, r := range clusterRangeNames(c) {
			if r == name {
				users = append(users, n)
				if c.GetIpAllocationPolicy().GetServicesSecondaryRangeName() == name {
					services = true
				}
				break
			}
		}
	}
	sort.Strings(users)
	return users, services
}

// clusterRangeNames are the secondary ranges of its subnet c uses: its
// pods', its Services', its additional pod ranges and its node pools'.
func clusterRangeNames(c *containerpb.Cluster) []string {
	ip := c.GetIpAllocationPolicy()
	var out []string
	for _, n := range []string{ip.GetClusterSecondaryRangeName(), ip.GetServicesSecondaryRangeName()} {
		if n != "" {
			out = append(out, n)
		}
	}
	out = append(out, ip.GetAdditionalPodRangesConfig().GetPodRangeNames()...)
	for _, np := range c.GetNodePools() {
		if r := np.GetNetworkConfig().GetPodRange(); r != "" {
			out = append(out, r)
		}
	}
	return out
}

// SecondaryRangeUsers names the clusters that use the secondary range
// name of the subnetwork subnet (a relative name), which Compute Engine
// refuses to remove or change while they exist (#2546).
//
// It reads saveLocked's copy, never s.mu (see Server.rangeUses).
func (s *Server) SecondaryRangeUsers(subnet, name string) []string {
	m := s.rangeUses.Load()
	if m == nil {
		return nil
	}
	return append([]string(nil), (*m)[relName(subnet)+"#"+name]...)
}

// refreshRangeUsesLocked rebuilds s.rangeUses from the clusters.
func (s *Server) refreshRangeUsesLocked() {
	m := map[string][]string{}
	for n, e := range s.clusters {
		sub := relName(e.cluster.GetNetworkConfig().GetSubnetwork())
		for _, r := range clusterRangeNames(e.cluster) {
			m[sub+"#"+r] = append(m[sub+"#"+r], n)
		}
	}
	for k := range m {
		sort.Strings(m[k])
	}
	s.rangeUses.Store(&m)
}

// chooseRangesLocked sets the new cluster c's pod and Services ranges
// from what it asks for (#2546): c.ClusterIpv4Cidr, c.ServicesIpv4Cidr
// and its ipAllocationPolicy. c's networkConfig is complete; s.mu is held.
func (s *Server) chooseRangesLocked(c *containerpb.Cluster, project, self string) error {
	ip := c.GetIpAllocationPolicy()
	routes := ip.GetUseRoutes()
	podName, svcName := strings.TrimSpace(ip.GetClusterSecondaryRangeName()), strings.TrimSpace(ip.GetServicesSecondaryRangeName())
	podIn := firstOf(ip.GetClusterIpv4CidrBlock(), ip.GetClusterIpv4Cidr(), c.GetClusterIpv4Cidr())
	svcIn := firstOf(ip.GetServicesIpv4CidrBlock(), ip.GetServicesIpv4Cidr())
	if routes && (podName != "" || svcName != "") {
		return status.Error(codes.InvalidArgument, "Secondary range names may be set only for a VPC-native cluster: ip_allocation_policy.use_routes must be false.")
	}
	if podName != "" && podIn != "" {
		return status.Error(codes.InvalidArgument, "Only one of ip_allocation_policy.cluster_secondary_range_name and ip_allocation_policy.cluster_ipv4_cidr_block may be set.")
	}
	if svcName != "" && svcIn != "" {
		return status.Error(codes.InvalidArgument, "Only one of ip_allocation_policy.services_secondary_range_name and ip_allocation_policy.services_ipv4_cidr_block may be set.")
	}
	if podName != "" && podName == svcName {
		return status.Errorf(codes.InvalidArgument, "The pods and the Services cannot use the same secondary range %q.", podName)
	}
	subnet := relName(c.GetNetworkConfig().GetSubnetwork())
	var secondary map[string]string
	if podName != "" || svcName != "" {
		var ok bool
		if _, secondary, ok = s.subnetOf(subnet); !ok {
			return status.Errorf(codes.InvalidArgument, "Subnetwork %q does not exist.", subnet)
		}
	}
	used := s.usedRangesLocked(project, c.GetPrivateClusterConfig().GetMasterIpv4CidrBlock(), relName(c.GetNetworkConfig().GetNetwork()))
	var inst []netip.Prefix
	for _, r := range instanceRanges {
		inst = append(inst, netip.MustParsePrefix(r))
	}
	// Whether the range holds the cluster's nodes' ranges, each sized by
	// its pool's maximum pods per node, is podSpaceErr's (#2575).
	checkPods := func(p netip.Prefix, field string) error {
		if p.Bits() < 9 {
			return status.Errorf(codes.InvalidArgument, "Invalid value for %s: %s is larger than /9, the largest pod range.", field, p)
		}
		if p.Bits() > smallestPodRange {
			return status.Errorf(codes.InvalidArgument, "Invalid value for %s: %s is smaller than /%d, the smallest pod range.", field, p, smallestPodRange)
		}
		if u, ok := overlapsAny(p, inst); ok {
			return status.Errorf(codes.Unimplemented, "The pod range %s overlaps %s, which the CloudBurrow instance's own cluster uses.", p, u)
		}
		return nil
	}

	// The pods.
	switch {
	case podName != "":
		r, ok := secondary[podName]
		if !ok {
			return status.Errorf(codes.InvalidArgument, "Secondary range %q does not exist in subnetwork %q.", podName, subnet)
		}
		p, err := netip.ParsePrefix(r)
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "Secondary range %q of subnetwork %q is not an IPv4 range.", podName, subnet)
		}
		// A user-managed pod range may be shared: "To share a secondary
		// IP address range, pass it on the command line with
		// --cluster-secondary-range"; "both the GKE-managed and additional
		// Pod ranges are not shareable across clusters" (#2665).
		switch use, by := s.rangeUseLocked(subnet, podName, self); use {
		case "services":
			return status.Errorf(codes.InvalidArgument, "Secondary range %q is already in use by cluster %q for its Services.", podName, by)
		case "additional", "pool":
			return status.Errorf(codes.InvalidArgument, "Secondary range %q is an additional or node pool pod range of cluster %q; additional Pod ranges are not shareable across clusters.", podName, by)
		case "default":
			if isManagedRangeName(podName) {
				return status.Errorf(codes.InvalidArgument, "Secondary range %q is the GKE-managed pod range of cluster %q; GKE-managed Pod ranges are not shareable across clusters.", podName, by)
			}
		}
		if err := checkPods(p, "ip_allocation_policy.cluster_secondary_range_name"); err != nil {
			return err
		}
		if c.IpAllocationPolicy == nil {
			c.IpAllocationPolicy = &containerpb.IPAllocationPolicy{}
		}
		c.IpAllocationPolicy.UseIpAliases = true
		c.IpAllocationPolicy.ClusterIpv4Cidr, c.IpAllocationPolicy.ClusterIpv4CidrBlock = p.String(), p.String()
		c.ClusterIpv4Cidr = p.String()
	case podIn != "":
		p, bits, err := parseRange("ip_allocation_policy.cluster_ipv4_cidr_block", podIn)
		if err != nil {
			return err
		}
		if !p.IsValid() {
			// A size: a free range of it in 10.0.0.0/8.
			if bits < 9 {
				return status.Errorf(codes.InvalidArgument, "Invalid value for ip_allocation_policy.cluster_ipv4_cidr_block: /%d is larger than /9, the largest pod range.", bits)
			}
			if bits > smallestPodRange {
				return status.Errorf(codes.InvalidArgument, "Invalid value for ip_allocation_policy.cluster_ipv4_cidr_block: /%d is smaller than /%d, the smallest pod range.", bits, smallestPodRange)
			}
			// Picked as pickPodRangeLocked picks: clear of every network.
			all := s.usedRangesLocked(project, c.GetPrivateClusterConfig().GetMasterIpv4CidrBlock(), "")
			p, ok := freeRange(bits, append(all, inst...))
			if !ok {
				return status.Errorf(codes.ResourceExhausted, "No free /%d range for the pods in 10.0.0.0/8.", bits)
			}
			if err := checkPods(p, "ip_allocation_policy.cluster_ipv4_cidr_block"); err != nil {
				return err
			}
			c.ClusterIpv4Cidr = p.String()
			break
		}
		if err := checkPods(p, "ip_allocation_policy.cluster_ipv4_cidr_block"); err != nil {
			return err
		}
		if u, ok := overlapsAny(p, used); ok {
			return status.Errorf(codes.InvalidArgument, "Invalid IPCidrRange: %s conflicts with %s, already in use in the network.", p, u)
		}
		c.ClusterIpv4Cidr = p.String()
	default:
		c.ClusterIpv4Cidr = s.pickPodRangeLocked(project, c.GetPrivateClusterConfig().GetMasterIpv4CidrBlock())
	}

	// The Services.
	svc := managedServicesRange
	makeRange := false
	switch {
	case svcName != "":
		r, ok := secondary[svcName]
		if !ok {
			return status.Errorf(codes.InvalidArgument, "Secondary range %q does not exist in subnetwork %q.", svcName, subnet)
		}
		p, err := netip.ParsePrefix(r)
		if err != nil {
			return status.Errorf(codes.InvalidArgument, "Secondary range %q of subnetwork %q is not an IPv4 range.", svcName, subnet)
		}
		if users, _ := s.rangeUsersLocked(subnet, svcName, self); len(users) > 0 {
			return status.Errorf(codes.InvalidArgument, "Secondary range %q is already in use by cluster %q; a Services range cannot be shared.", svcName, users[0])
		}
		if p.Bits() < 16 || p.Bits() > 28 {
			return status.Errorf(codes.InvalidArgument, "The Services range %s must be between /16 and /28.", p)
		}
		svc = p.String()
	case svcIn != "":
		p, bits, err := parseRange("ip_allocation_policy.services_ipv4_cidr_block", svcIn)
		if err != nil {
			return err
		}
		if !p.IsValid() {
			if bits < 20 || bits > 27 {
				return status.Errorf(codes.InvalidArgument, "Invalid value for ip_allocation_policy.services_ipv4_cidr_block: /%d; a size alone is a range of GKE's managed Services range %s, from /20 to /27.", bits, managedServicesRange)
			}
			svc = netip.PrefixFrom(netip.MustParsePrefix(managedServicesRange).Addr(), bits).String()
			break
		}
		if p.Bits() < 16 || p.Bits() > 28 {
			return status.Errorf(codes.InvalidArgument, "The Services range %s must be between /16 and /28.", p)
		}
		if pr, err := netip.ParsePrefix(c.ClusterIpv4Cidr); err == nil && pr.Overlaps(p) {
			return status.Errorf(codes.InvalidArgument, "Invalid IPCidrRange: the Services range %s conflicts with the pod range %s.", p, pr)
		}
		if !routes {
			if u, ok := overlapsAny(p, used); ok {
				return status.Errorf(codes.InvalidArgument, "Invalid IPCidrRange: %s conflicts with %s, already in use in the network.", p, u)
			}
			makeRange = true
		}
		svc = p.String()
	}
	c.ServicesIpv4Cidr = svc
	if ip == nil && !routes {
		c.IpAllocationPolicy = &containerpb.IPAllocationPolicy{}
	}
	if c.IpAllocationPolicy != nil {
		c.IpAllocationPolicy.ServicesIpv4Cidr, c.IpAllocationPolicy.ServicesIpv4CidrBlock = svc, svc
		if makeRange {
			c.IpAllocationPolicy.ServicesSecondaryRangeName = servicesRangeName(c)
		}
	}
	return nil
}

// freeRange is the first /bits of 10.0.0.0/8 that overlaps nothing of used.
func freeRange(bits int, used []netip.Prefix) (netip.Prefix, bool) {
	if bits < 8 || bits > 32 {
		return netip.Prefix{}, false
	}
	step := uint32(1) << (32 - bits)
	for a := uint32(10) << 24; a < uint32(11)<<24; a += step {
		p := netip.PrefixFrom(netip.AddrFrom4([4]byte{byte(a >> 24), byte(a >> 16), byte(a >> 8), byte(a)}), bits)
		if _, ok := overlapsAny(p, used); !ok {
			return p, true
		}
	}
	return netip.Prefix{}, false
}

// ServiceRangeSetter is a Backend whose next Create of kind makes its
// Services' IPv4 range the cluster's servicesIpv4Cidr (#2546).
type ServiceRangeSetter interface {
	SetServiceRange(kind, cidr string)
}

// BackfillPodRanges gives each running VPC-native cluster made before
// #2444, whose pod range is no secondary range of its subnet, its
// GKE-managed range (podsecondary.go), as one made since has. Compute
// Engine's process calls it once its networks are loaded.
func (s *Server) BackfillPodRanges() {
	sr := s.subnetRanges()
	if sr == nil {
		return
	}
	type want struct{ cluster, subnet, name, cidr string }
	var wants []want
	s.mu.Lock()
	for n, e := range s.clusters {
		c := e.cluster
		if c.GetStatus() != containerpb.Cluster_RUNNING && c.GetStatus() != containerpb.Cluster_RECONCILING {
			continue
		}
		if c.GetIpAllocationPolicy().GetClusterSecondaryRangeName() != "" {
			continue
		}
		cp := proto.Clone(c).(*containerpb.Cluster)
		if !managePodRange(cp) {
			continue
		}
		wants = append(wants, want{n, relName(c.GetNetworkConfig().GetSubnetwork()), managedPodRange(cp), cp.GetClusterIpv4Cidr()})
	}
	s.mu.Unlock()
	if len(wants) == 0 {
		return
	}
	done := map[string]bool{}
	for _, w := range wants {
		if err := sr.AddPodRange(w.subnet, w.name, w.cidr); err == nil {
			done[w.cluster] = true
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for n := range done {
		if e, ok := s.clusters[n]; ok && e.cluster.GetIpAllocationPolicy().GetClusterSecondaryRangeName() == "" {
			managePodRange(e.cluster)
		}
	}
	_ = s.saveLocked()
}
