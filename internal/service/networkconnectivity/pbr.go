package networkconnectivity

import (
	"context"
	"net/netip"
	"sort"
	"strings"

	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Policy-based routes (#2400): PolicyBasedRoutingService
// (https://docs.cloud.google.com/network-connectivity/docs/reference/networkconnectivity/rest/v1/projects.locations.global.policyBasedRoutes
// and https://docs.cloud.google.com/vpc/docs/policy-based-routes, re-read
// 2026-12-02). A route is global, of one network, created and deleted (it
// has no update). Its filter's protocol_version (IPV4) is required; its
// ip_protocol is TCP, UDP or ALL (the default), its src_range and
// dest_range default to 0.0.0.0/0; its priority is 1 to 65535, 1000 by
// default, the lowest winning. It applies to every VM, VPN and
// Interconnect of the network, to VMs with one of its tags, or to the
// VLAN attachments of a region ("all" for every region). Its next hop is
// an internal passthrough Network Load Balancer's IPv4 address
// (next_hop_ilb_ip) or DEFAULT_ROUTING (next_hop_other_routes), which
// exempts the traffic it matches from lower-priority policy-based routes.
// A next hop that is no internal passthrough load balancer's forwarding
// rule of the network gets the warning RESOURCE_NOT_ACTIVE (its wording
// is UNVERIFIED, re-read 2026-12-02).
//
// On the data plane (compute/ncc.go) a VM's matching traffic is routed,
// by a routing policy rule in its guest, to the load balancer's healthy
// backends (all of them when none is), one chosen per flow by a hash of
// the fields of the backend service's session affinity, as an internal
// passthrough Network Load Balancer distributes connections; a backend
// must forward IP. What arrives over a VPN tunnel or VLAN attachment is
// routed the same way by the tunnel's or attachment's endpoint.

const pbrColl = "policyBasedRoutes"

// PolicyRoute is a policy-based route as Compute Engine programs it
// (compute.PolicyRoute).
type PolicyRoute struct {
	Name, Network      string
	Priority           int
	Protocol, Src, Dst string
	Tags               []string
	AllVMs             bool
	Hybrid             bool
	AttachmentRegion   string
	NextHopILB         string
	DefaultRouting     bool
}

func pbrName(name string) (parentName, project string, err error) {
	i := strings.LastIndex(name, "/"+pbrColl+"/")
	if i < 0 || name[i+len(pbrColl)+2:] == "" || strings.Contains(name[i+len(pbrColl)+2:], "/") {
		return "", "", apierror.InvalidArgument("name %q must be projects/{project}/locations/global/policyBasedRoutes/{policy_based_route}", name)
	}
	project, err = globalParent("name", name[:i])
	return name[:i], project, err
}

func (s *Server) CreatePolicyBasedRoute(_ context.Context, req *ncpb.CreatePolicyBasedRouteRequest) (*longrunningpb.Operation, error) {
	project, err := globalParent("parent", req.GetParent())
	if err != nil {
		return nil, err
	}
	if err := checkID("policy_based_route_id", req.GetPolicyBasedRouteId()); err != nil {
		return nil, err
	}
	in := req.GetPolicyBasedRoute()
	if in == nil {
		return nil, apierror.InvalidArgument("policy_based_route is required")
	}
	r := clone(in)
	r.Name = req.GetParent() + "/" + pbrColl + "/" + req.GetPolicyBasedRouteId()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.pbrs[r.Name]; ok {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", r.Name)
	}
	if r.GetNetwork() == "" {
		return nil, apierror.InvalidArgument("policy_based_route.network is required")
	}
	net := rangeNetwork(r.GetNetwork(), project)
	if _, ok := networkRel(net); !ok {
		return nil, apierror.InvalidArgument("policy_based_route.network %q must be projects/{project}/global/networks/{network}", r.GetNetwork())
	}
	if c := s.computeAPI(); c != nil && !c.HasNetwork(net, project) {
		return nil, apierror.InvalidArgument("The network %s was not found", net)
	}
	r.Network = net
	f := r.GetFilter()
	if f == nil {
		return nil, apierror.InvalidArgument("policy_based_route.filter is required")
	}
	if f.GetProtocolVersion() != ncpb.PolicyBasedRoute_Filter_IPV4 {
		return nil, apierror.InvalidArgument("filter.protocol_version is required: IPV4")
	}
	switch strings.ToUpper(f.GetIpProtocol()) {
	case "":
		f.IpProtocol = "ALL"
	case "TCP", "UDP", "ALL":
		f.IpProtocol = strings.ToUpper(f.GetIpProtocol())
	default:
		return nil, apierror.InvalidArgument("filter.ip_protocol %q must be TCP, UDP or ALL", f.GetIpProtocol())
	}
	for _, fr := range []*string{&f.SrcRange, &f.DestRange} {
		if *fr == "" {
			*fr = "0.0.0.0/0"
		}
		p, err := netip.ParsePrefix(*fr)
		if err != nil || !p.Addr().Is4() {
			return nil, apierror.InvalidArgument("filter ranges must be IPv4 CIDR ranges: %q", *fr)
		}
		*fr = p.Masked().String()
	}
	switch {
	case r.Priority == 0:
		r.Priority = 1000
	case r.Priority < 1 || r.Priority > 65535:
		return nil, apierror.InvalidArgument("priority %d must be from 1 to 65535", r.Priority)
	}
	switch {
	case r.GetNextHopIlbIp() != "":
		a, err := netip.ParseAddr(r.GetNextHopIlbIp())
		if err != nil || !a.Is4() {
			return nil, apierror.InvalidArgument("next_hop_ilb_ip %q is not an IPv4 address", r.GetNextHopIlbIp())
		}
	case r.GetNextHop() != nil:
		if r.GetNextHopOtherRoutes() != ncpb.PolicyBasedRoute_DEFAULT_ROUTING {
			return nil, apierror.InvalidArgument("next_hop_other_routes must be DEFAULT_ROUTING")
		}
	default:
		return nil, apierror.InvalidArgument("a next hop is required: next_hop_ilb_ip or next_hop_other_routes")
	}
	if a := r.GetInterconnectAttachment(); a != nil && a.GetRegion() != "all" && !validRegion(a.GetRegion()) {
		return nil, apierror.InvalidArgument("interconnect_attachment.region %q is not a region or all", a.GetRegion())
	}
	now := timestamppb.New(s.now())
	r.CreateTime, r.UpdateTime = now, now
	r.Kind = "networkconnectivity#policyBasedRoute"
	r.SelfLink = "https://networkconnectivity.googleapis.com/v1/" + r.Name
	r.Warnings = nil
	s.pbrs[r.Name] = r
	s.syncPBRLocked()
	return s.opLocked(req.GetParent(), r.Name, "create", s.pbrOutLocked(r))
}

// pbrOutLocked is r with its warnings: RESOURCE_NOT_ACTIVE for a next
// hop that is no internal passthrough load balancer of its network.
func (s *Server) pbrOutLocked(r *ncpb.PolicyBasedRoute) *ncpb.PolicyBasedRoute {
	out := clone(r)
	out.Warnings = nil
	if ip := r.GetNextHopIlbIp(); ip != "" {
		if pc, ok := s.computeAPI().(PolicyCompute); ok && !pc.InternalLB(r.GetNetwork(), ip) {
			out.Warnings = []*ncpb.PolicyBasedRoute_Warnings{{Code: ncpb.PolicyBasedRoute_Warnings_RESOURCE_NOT_ACTIVE,
				Data:           map[string]string{"next_hop_ilb_ip": ip},
				WarningMessage: "The next hop " + ip + " is not the address of an internal passthrough Network Load Balancer of the network: the route is not applied."}}
		}
	}
	return out
}

// PolicyCompute is Compute Engine as policy-based routes ask it.
type PolicyCompute interface {
	// InternalLB is whether ip is an internal passthrough Network Load
	// Balancer's forwarding rule address on network.
	InternalLB(network, ip string) bool
	// SetPolicyRoutes programs the routes.
	SetPolicyRoutes([]PolicyRoute)
}

func (s *Server) syncPBRLocked() {
	pc, ok := s.computeAPI().(PolicyCompute)
	if !ok {
		return
	}
	var out []PolicyRoute
	for _, k := range sortedKeys(s.pbrs, "") {
		r := s.pbrs[k]
		pr := PolicyRoute{Name: k, Network: r.GetNetwork(), Priority: int(r.GetPriority()), Protocol: strings.ToLower(r.GetFilter().GetIpProtocol()),
			Src: r.GetFilter().GetSrcRange(), Dst: r.GetFilter().GetDestRange(), NextHopILB: r.GetNextHopIlbIp(),
			DefaultRouting: r.GetNextHopOtherRoutes() == ncpb.PolicyBasedRoute_DEFAULT_ROUTING}
		switch {
		case r.GetVirtualMachine() != nil:
			pr.Tags = r.GetVirtualMachine().GetTags()
			pr.AllVMs = len(pr.Tags) == 0
		case r.GetInterconnectAttachment() != nil:
			// VLAN attachments only: their endpoints install it.
			pr.AttachmentRegion = r.GetInterconnectAttachment().GetRegion()
		default:
			// Every VM, VPN tunnel and VLAN attachment of the network.
			pr.AllVMs, pr.Hybrid = true, true
		}
		out = append(out, pr)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Priority < out[j].Priority })
	pc.SetPolicyRoutes(out)
}

func (s *Server) GetPolicyBasedRoute(_ context.Context, req *ncpb.GetPolicyBasedRouteRequest) (*ncpb.PolicyBasedRoute, error) {
	if _, _, err := pbrName(req.GetName()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.pbrs[req.GetName()]
	if !ok {
		return nil, s.hubNotFound(req.GetName())
	}
	return s.pbrOutLocked(r), nil
}

func (s *Server) ListPolicyBasedRoutes(_ context.Context, req *ncpb.ListPolicyBasedRoutesRequest) (*ncpb.ListPolicyBasedRoutesResponse, error) {
	if _, err := globalParent("parent", req.GetParent()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	all := []*ncpb.PolicyBasedRoute{}
	for _, k := range sortedKeys(s.pbrs, req.GetParent()+"/"+pbrColl+"/") {
		all = append(all, s.pbrOutLocked(s.pbrs[k]))
	}
	s.mu.Unlock()
	out, next, err := listPage("pbrs:"+req.GetParent(), all, req.GetFilter(), req.GetOrderBy(), req.GetPageToken(), req.GetPageSize(),
		func(r *ncpb.PolicyBasedRoute) string { return r.GetName() })
	if err != nil {
		return nil, err
	}
	return &ncpb.ListPolicyBasedRoutesResponse{PolicyBasedRoutes: out, NextPageToken: next}, nil
}

func (s *Server) DeletePolicyBasedRoute(_ context.Context, req *ncpb.DeletePolicyBasedRouteRequest) (*longrunningpb.Operation, error) {
	parentName, _, err := pbrName(req.GetName())
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.pbrs[req.GetName()]; !ok {
		return nil, s.hubNotFound(req.GetName())
	}
	delete(s.pbrs, req.GetName())
	s.syncPBRLocked()
	return s.opLocked(parentName, req.GetName(), "delete", nil)
}
