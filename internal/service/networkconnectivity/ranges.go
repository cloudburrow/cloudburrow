package networkconnectivity

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/netip"
	"sort"
	"strings"

	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Internal ranges (#2400): InternalRangeService
// (https://docs.cloud.google.com/network-connectivity/docs/reference/networkconnectivity/rest/v1/projects.locations.internalRanges
// and https://docs.cloud.google.com/vpc/docs/internal-ranges, re-read
// 2026-12-02). A range is global, of one network: an explicit
// ip_cidr_range, or prefix_length, which finds a free block of that size
// in target_cidr_range (by default 10.0.0.0/8, 172.16.0.0/12 and
// 192.168.0.0/16; 10.0.0.0/9 for 10/8 on an auto mode network), outside
// exclude_cidr_ranges, the network's subnets and its other ranges, by the
// allocation strategy (RANDOM by default). Usage is FOR_VPC (the
// default), EXTERNAL_TO_VPC or FOR_MIGRATION (with FOR_SELF peering and a
// migration whose range holds the source subnet's); peering FOR_SELF (the
// default), FOR_PEER or NOT_SHARED. Without OVERLAP_EXISTING_SUBNET_RANGE
// a range may not overlap the network's subnets, and Compute Engine then
// refuses a subnet in it that does not name it (reservedInternalRange,
// compute/ncc.go); a subnet naming it is one of its users, and a range
// with users cannot be deleted. A range may hold a smaller (child) range
// but not partly overlap another (UNVERIFIED, re-read 2026-12-02: the page
// speaks of child ranges, not of partial overlaps). An immutable range
// changes only its labels and description. FIRST_SMALLEST_FITTING
// takes the first range of the smallest free block it fits (#2425,
// smallestFitting). IPv6 ranges are
// EXTERNAL_TO_VPC and FOR_SELF only, with an explicit range.

const rangesColl = "internalRanges"

var defaultTargets = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"}

func rangeName(name string) (parentName, project string, err error) {
	i := strings.LastIndex(name, "/"+rangesColl+"/")
	if i < 0 || name[i+len(rangesColl)+2:] == "" || strings.Contains(name[i+len(rangesColl)+2:], "/") {
		return "", "", apierror.InvalidArgument("name %q must be projects/{project}/locations/global/internalRanges/{internal_range}", name)
	}
	project, err = globalParent("name", name[:i])
	return name[:i], project, err
}

// rangeNetwork is an internal range's network as a relative name: a URL,
// a relative name (with locations/global or global) or a bare name.
func rangeNetwork(ref, project string) string {
	rel := computeRel(ref)
	rel = strings.Replace(rel, "/locations/global/", "/global/", 1)
	if !strings.Contains(rel, "/") {
		return "projects/" + project + "/global/networks/" + rel
	}
	return rel
}

func (s *Server) CreateInternalRange(_ context.Context, req *ncpb.CreateInternalRangeRequest) (*longrunningpb.Operation, error) {
	project, err := globalParent("parent", req.GetParent())
	if err != nil {
		return nil, err
	}
	if err := checkID("internal_range_id", req.GetInternalRangeId()); err != nil {
		return nil, err
	}
	in := req.GetInternalRange()
	if in == nil {
		return nil, apierror.InvalidArgument("internal_range is required")
	}
	r := clone(in)
	r.Name = req.GetParent() + "/" + rangesColl + "/" + req.GetInternalRangeId()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.ranges[r.Name]; ok {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", r.Name)
	}
	if r.GetNetwork() == "" {
		return nil, apierror.InvalidArgument("internal_range.network is required")
	}
	r.Network = rangeNetwork(r.GetNetwork(), project)
	if c := s.computeAPI(); c != nil && !c.HasNetwork(r.Network, project) {
		return nil, apierror.InvalidArgument("The network %s was not found", r.Network)
	}
	if r.GetUsage() == ncpb.InternalRange_USAGE_UNSPECIFIED {
		r.Usage = ncpb.InternalRange_FOR_VPC
	}
	if r.GetPeering() == ncpb.InternalRange_PEERING_UNSPECIFIED {
		r.Peering = ncpb.InternalRange_FOR_SELF
	}
	if err := s.allocateLocked(r, true); err != nil {
		return nil, err
	}
	now := timestamppb.New(s.now())
	r.CreateTime, r.UpdateTime = now, now
	r.Users = nil
	s.ranges[r.Name] = r
	s.syncRangesLocked()
	return s.opLocked(req.GetParent(), r.Name, "create", s.rangeOutLocked(r))
}

// allocateLocked checks r's fields and, for prefix_length alone, finds its
// ip_cidr_range.
func (s *Server) allocateLocked(r *ncpb.InternalRange, create bool) error {
	if r.GetUsage() == ncpb.InternalRange_FOR_MIGRATION {
		if r.GetPeering() != ncpb.InternalRange_FOR_SELF {
			return apierror.InvalidArgument("an internal range with usage FOR_MIGRATION must have peering FOR_SELF")
		}
		if r.GetMigration().GetSource() == "" || r.GetMigration().GetTarget() == "" {
			return apierror.InvalidArgument("migration.source and migration.target are required when usage is FOR_MIGRATION")
		}
		if r.GetIpCidrRange() == "" {
			return apierror.InvalidArgument("ip_cidr_range is required when usage is FOR_MIGRATION")
		}
	} else if r.GetMigration() != nil {
		return apierror.InvalidArgument("migration can be set only when usage is FOR_MIGRATION")
	}
	if r.GetIpCidrRange() == "" && r.GetPrefixLength() == 0 {
		return apierror.InvalidArgument("one of ip_cidr_range and prefix_length is required")
	}
	if r.GetIpCidrRange() != "" {
		p, err := netip.ParsePrefix(r.GetIpCidrRange())
		if err != nil || p.Masked() != p {
			return apierror.InvalidArgument("ip_cidr_range %q is not a CIDR range without host bits", r.GetIpCidrRange())
		}
		if r.GetPrefixLength() != 0 && int(r.GetPrefixLength()) != p.Bits() {
			return apierror.InvalidArgument("ip_cidr_range %s and prefix_length %d do not match", p, r.GetPrefixLength())
		}
		if create && (len(r.GetTargetCidrRange()) > 0 || r.GetAllocationOptions() != nil) {
			return apierror.InvalidArgument("target_cidr_range and allocation_options can be set only when the range is allocated (prefix_length without ip_cidr_range)")
		}
		if p.Addr().Is6() && (r.GetUsage() != ncpb.InternalRange_EXTERNAL_TO_VPC || r.GetPeering() != ncpb.InternalRange_FOR_SELF) {
			return apierror.InvalidArgument("IPv6 internal ranges are limited to usage EXTERNAL_TO_VPC and peering FOR_SELF")
		}
		// prefix_length stays as given: Google leaves it unset on a range
		// made from ip_cidr_range (hashicorp/google 8.12.0's
		// prefix_length is optional, not computed, and plans clean).
		return s.checkOverlapsLocked(r, p)
	}
	if r.GetPrefixLength() < 8 || r.GetPrefixLength() > 30 {
		return apierror.InvalidArgument("prefix_length %d must be from 8 to 30 for an allocated IPv4 range", r.GetPrefixLength())
	}
	targets := r.GetTargetCidrRange()
	if len(targets) == 0 {
		targets = defaultTargets
		if hc := s.hubCompute(); hc != nil {
			if ni, ok := hc.Network(r.Network); ok && ni.AutoMode {
				targets = []string{"10.0.0.0/9", "172.16.0.0/12", "192.168.0.0/16"}
			}
		}
	}
	var used []netip.Prefix
	for _, sr := range s.rangesOfLocked(r.Network) {
		if p, err := netip.ParsePrefix(sr.cidr); err == nil {
			used = append(used, p)
		}
	}
	for _, o := range s.ranges {
		if o.GetNetwork() == r.Network && o.GetName() != r.GetName() {
			if p, err := netip.ParsePrefix(o.GetIpCidrRange()); err == nil {
				used = append(used, p)
			}
		}
	}
	for i, c := range r.GetExcludeCidrRanges() {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			return apierror.InvalidArgument("exclude_cidr_ranges[%d] %q is not a CIDR range", i, c)
		}
		used = append(used, p.Masked())
	}
	var free []netip.Prefix
	strategy := r.GetAllocationOptions().GetAllocationStrategy()
	want := 1
	switch strategy {
	case ncpb.InternalRange_RANDOM_FIRST_N_AVAILABLE:
		want = int(r.GetAllocationOptions().GetFirstAvailableRangesLookupSize())
		if want < 1 {
			return apierror.InvalidArgument("allocation_options.first_available_ranges_lookup_size must be positive with RANDOM_FIRST_N_AVAILABLE")
		}
	case ncpb.InternalRange_RANDOM, ncpb.InternalRange_ALLOCATION_STRATEGY_UNSPECIFIED:
		want = 4096
	case ncpb.InternalRange_FIRST_SMALLEST_FITTING:
		want = 1 << 16
	}
	bits := int(r.GetPrefixLength())
	for i, t := range targets {
		tp, err := netip.ParsePrefix(t)
		if err != nil || !tp.Addr().Is4() {
			return apierror.InvalidArgument("target_cidr_range[%d] %q is not an IPv4 CIDR range", i, t)
		}
		tp = tp.Masked()
		if tp.Bits() > bits {
			continue
		}
		step := uint32(1) << (32 - bits)
		base := ipv4Uint(tp.Addr())
		n := uint64(1) << (bits - tp.Bits())
		for k := uint64(0); k < n && len(free) < want; k++ {
			cand := netip.PrefixFrom(uintIPv4(base+uint32(k)*step), bits)
			clash := false
			for _, u := range used {
				if cand.Overlaps(u) {
					clash = true
					break
				}
			}
			if !clash {
				free = append(free, cand)
			}
		}
	}
	if len(free) == 0 {
		return &apierror.Error{Code: codes.ResourceExhausted, Reason: "rateLimitExceeded", Message: fmt.Sprintf("No free /%d range is left in %s of the network %s", bits, strings.Join(targets, ", "), r.Network)}
	}
	pick := free[0]
	if strategy == ncpb.InternalRange_FIRST_SMALLEST_FITTING {
		pick = smallestFitting(free, used, targets)
	}
	if strategy == ncpb.InternalRange_RANDOM || strategy == ncpb.InternalRange_ALLOCATION_STRATEGY_UNSPECIFIED || strategy == ncpb.InternalRange_RANDOM_FIRST_N_AVAILABLE {
		pick = free[rand.IntN(len(free))]
	}
	r.IpCidrRange = pick.String()
	return nil
}

// smallestFitting is FIRST_SMALLEST_FITTING's pick (#2425): "the
// smallest but fitting available range" (InternalRange.AllocationStrategy,
// re-read 2026-12-03). Each free candidate's available range is the
// largest aligned block holding it, within its target range, that
// overlaps nothing used; the first candidate of the smallest such block
// is taken.
func smallestFitting(free, used []netip.Prefix, targets []string) netip.Prefix {
	best, bestBits := free[0], -1
	for _, c := range free {
		floor := 0
		for _, t := range targets {
			if tp, err := netip.ParsePrefix(t); err == nil && tp.Masked().Overlaps(c) && tp.Bits() <= c.Bits() {
				floor = tp.Bits()
				break
			}
		}
		bits := c.Bits()
		for bits > floor {
			up := netip.PrefixFrom(c.Addr(), bits-1).Masked()
			clash := false
			for _, u := range used {
				if up.Overlaps(u) {
					clash = true
					break
				}
			}
			if clash {
				break
			}
			bits--
		}
		// A larger prefix length is a smaller block.
		if bits > bestBits {
			best, bestBits = c, bits
		}
	}
	return best
}

func ipv4Uint(a netip.Addr) uint32 {
	b := a.As4()
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

func uintIPv4(v uint32) netip.Addr {
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)})
}

// checkOverlapsLocked refuses an explicit range that overlaps the
// network's subnets (unless it allows that, or is a migration's) or
// partly overlaps another range of the network.
func (s *Server) checkOverlapsLocked(r *ncpb.InternalRange, p netip.Prefix) error {
	overlapSubnets := false
	for _, o := range r.GetOverlaps() {
		if o == ncpb.InternalRange_OVERLAP_EXISTING_SUBNET_RANGE {
			overlapSubnets = true
		}
	}
	if r.GetUsage() == ncpb.InternalRange_FOR_MIGRATION {
		src := computeRel(r.GetMigration().GetSource())
		found := false
		for _, sr := range s.rangesOfLocked(r.Network) {
			if sr.subnet == src && sr.typ == ncpb.RouteType_VPC_PRIMARY_SUBNET && !strings.Contains(sr.cidr, ":") {
				found = true
				if sp, err := netip.ParsePrefix(sr.cidr); err == nil && !within(sp, p) {
					return apierror.InvalidArgument("ip_cidr_range %s must match or contain the source subnet's range, %s", p, sp)
				}
			}
		}
		if !found && s.hubCompute() != nil {
			return apierror.InvalidArgument("migration.source %s is not a subnet of the network %s", src, r.Network)
		}
		overlapSubnets = true
	}
	users := s.rangeUsersLocked(r.GetName())
	if !overlapSubnets {
		for _, sr := range s.rangesOfLocked(r.Network) {
			sp, err := netip.ParsePrefix(sr.cidr)
			if err != nil || !sp.Overlaps(p) || hasString(users, subnetURL(sr.subnet)) {
				continue
			}
			return apierror.InvalidArgument("The internal range %s overlaps the range %s of the subnetwork %s: set overlaps to OVERLAP_EXISTING_SUBNET_RANGE to allow it", p, sp, sr.subnet)
		}
	}
	for _, o := range s.ranges {
		if o.GetNetwork() != r.Network || o.GetName() == r.GetName() {
			continue
		}
		op, err := netip.ParsePrefix(o.GetIpCidrRange())
		if err != nil || !op.Overlaps(p) || (within(p, op) && p != op) || (within(op, p) && p != op) {
			continue
		}
		return apierror.InvalidArgument("The internal range %s overlaps the internal range %s (%s)", p, o.GetName(), op)
	}
	return nil
}

func subnetURL(rel string) string { return "https://www.googleapis.com/compute/v1/" + rel }

// rangeUsersLocked are the subnets that name the range.
func (s *Server) rangeUsersLocked(name string) []string {
	hc := s.hubCompute()
	r := s.ranges[name]
	if hc == nil || r == nil {
		return nil
	}
	var out []string
	for _, sn := range hc.Subnets(r.GetNetwork()) {
		if sn.ReservedInternalRange != "" && strings.HasSuffix(sn.ReservedInternalRange, name) {
			out = append(out, subnetURL(sn.Name))
		}
	}
	sort.Strings(out)
	return out
}

func (s *Server) rangeOutLocked(r *ncpb.InternalRange) *ncpb.InternalRange {
	out := clone(r)
	out.Users = s.rangeUsersLocked(r.GetName())
	return out
}

// syncRangesLocked gives Compute Engine the ranges subnets are checked
// against.
func (s *Server) syncRangesLocked() {
	hc := s.hubCompute()
	if hc == nil {
		return
	}
	var out []RangeInfo
	for _, k := range sortedKeys(s.ranges, "") {
		r := s.ranges[k]
		ri := RangeInfo{Name: k, Network: r.GetNetwork(), CIDR: r.GetIpCidrRange(), Usage: r.GetUsage().String(), Peering: r.GetPeering().String()}
		for _, o := range r.GetOverlaps() {
			if o == ncpb.InternalRange_OVERLAP_EXISTING_SUBNET_RANGE {
				ri.OverlapSubnets = true
			}
		}
		if r.GetUsage() == ncpb.InternalRange_FOR_MIGRATION {
			ri.OverlapSubnets = true
		}
		out = append(out, ri)
	}
	hc.SetInternalRanges(out)
}

// RangeInfo is an internal range as Compute Engine checks subnets against
// it (compute.InternalRange).
type RangeInfo struct {
	Name, Network, CIDR, Usage, Peering string
	OverlapSubnets                      bool
}

func (s *Server) GetInternalRange(_ context.Context, req *ncpb.GetInternalRangeRequest) (*ncpb.InternalRange, error) {
	if _, _, err := rangeName(req.GetName()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.ranges[req.GetName()]
	if !ok {
		return nil, s.hubNotFound(req.GetName())
	}
	return s.rangeOutLocked(r), nil
}

func (s *Server) ListInternalRanges(_ context.Context, req *ncpb.ListInternalRangesRequest) (*ncpb.ListInternalRangesResponse, error) {
	if _, err := globalParent("parent", req.GetParent()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	all := []*ncpb.InternalRange{}
	for _, k := range sortedKeys(s.ranges, req.GetParent()+"/"+rangesColl+"/") {
		all = append(all, s.rangeOutLocked(s.ranges[k]))
	}
	s.mu.Unlock()
	out, next, err := listPage("ranges:"+req.GetParent(), all, req.GetFilter(), req.GetOrderBy(), req.GetPageToken(), req.GetPageSize(),
		func(r *ncpb.InternalRange) string { return r.GetName() })
	if err != nil {
		return nil, err
	}
	return &ncpb.ListInternalRangesResponse{InternalRanges: out, NextPageToken: next}, nil
}

func (s *Server) UpdateInternalRange(_ context.Context, req *ncpb.UpdateInternalRangeRequest) (*longrunningpb.Operation, error) {
	in := req.GetInternalRange()
	if in == nil {
		return nil, apierror.InvalidArgument("internal_range is required")
	}
	parentName, _, err := rangeName(in.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.ranges[in.GetName()]
	if !ok {
		return nil, s.hubNotFound(in.GetName())
	}
	next := clone(cur)
	paths := req.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = []string{"description", "labels"}
	}
	reallocate := false
	for _, p := range paths {
		switch p {
		case "description":
			next.Description = in.GetDescription()
		case "labels":
			next.Labels = in.GetLabels()
		case "ip_cidr_range", "ipCidrRange", "prefix_length", "prefixLength", "overlaps", "exclude_cidr_ranges", "excludeCidrRanges",
			"target_cidr_range", "targetCidrRange":
			if cur.GetImmutable() {
				return nil, apierror.InvalidArgument("%s cannot be updated: the internal range is immutable (only its labels and description can be)", p)
			}
			switch p {
			case "ip_cidr_range", "ipCidrRange":
				next.IpCidrRange, next.PrefixLength = in.GetIpCidrRange(), 0
			case "prefix_length", "prefixLength":
				if in.GetIpCidrRange() == "" {
					next.IpCidrRange = ""
				}
				next.PrefixLength = in.GetPrefixLength()
			case "overlaps":
				next.Overlaps = in.GetOverlaps()
			case "exclude_cidr_ranges", "excludeCidrRanges":
				next.ExcludeCidrRanges = in.GetExcludeCidrRanges()
			default:
				next.TargetCidrRange = in.GetTargetCidrRange()
			}
			reallocate = true
		case "network", "usage", "peering", "immutable", "migration":
			return nil, apierror.InvalidArgument("%s cannot be updated", p)
		default:
			return nil, apierror.InvalidArgument("update_mask path %q is not a field of InternalRange that can be updated", p)
		}
	}
	if reallocate {
		if err := s.allocateLocked(next, false); err != nil {
			return nil, err
		}
		np, _ := netip.ParsePrefix(next.GetIpCidrRange())
		for _, u := range s.rangeUsersLocked(next.GetName()) {
			for _, sr := range s.rangesOfLocked(next.Network) {
				if subnetURL(sr.subnet) == u && sr.typ == ncpb.RouteType_VPC_PRIMARY_SUBNET {
					if sp, err := netip.ParsePrefix(sr.cidr); err == nil && !within(sp, np) {
						return nil, apierror.FailedPrecondition("The internal range's new range %s does not hold %s, of its user %s", np, sp, sr.subnet)
					}
				}
			}
		}
	}
	next.UpdateTime = timestamppb.New(s.now())
	s.ranges[next.Name] = next
	s.syncRangesLocked()
	return s.opLocked(parentName, next.Name, "update", s.rangeOutLocked(next))
}

func (s *Server) DeleteInternalRange(_ context.Context, req *ncpb.DeleteInternalRangeRequest) (*longrunningpb.Operation, error) {
	parentName, _, err := rangeName(req.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.ranges[req.GetName()]; !ok {
		return nil, s.hubNotFound(req.GetName())
	}
	if u := s.rangeUsersLocked(req.GetName()); len(u) > 0 {
		return nil, apierror.FailedPrecondition("The internal range %s has users (%s): delete them first", req.GetName(), strings.Join(u, ", "))
	}
	delete(s.ranges, req.GetName())
	s.syncRangesLocked()
	return s.opLocked(parentName, req.GetName(), "delete", nil)
}
