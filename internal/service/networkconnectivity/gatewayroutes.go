package networkconnectivity

import (
	"context"
	"net/netip"
	"strings"

	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"
	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Gateway advertised routes (#2771): the routes an NCC Gateway spoke
// advertises to its hub, projects/P/locations/REGION/spokes/S/
// gatewayAdvertisedRoutes/R (HubService Create/Get/List/Update/
// DeleteGatewayAdvertisedRoute, networkconnectivity 1.31.0; how-to/
// ncc-gateway/create-manage-advertised-routes, re-read 2026-12-13):
//
//   - only a gateway spoke (Spoke.gateway, SpokeType GATEWAY) has them;
//   - ip_range is immutable: a CIDR prefix, or a bare address, which is
//     its /32 (IPv4) or /128 (IPv6) range;
//   - priority is 0 to 65335; unset, it is 100 (the API reference; the
//     how-to says gcloud's default is 0, and gcloud sends it);
//   - an update changes only the priority, labels and description;
//   - "A route configured on the gateway spoke is not propagated to the
//     hub route table until there is an active SSE gateway". CloudBurrow
//     models no Secure Access Connect (SSE) gateway, so no gateway spoke
//     has one, and the routes stay out of the hub's route tables, as they
//     do on Google until a partner gateway is attached.
//
// Each write is a long-running operation, done when it is returned.

const gatewayRoutesColl = "gatewayAdvertisedRoutes"

// Priority bounds and default (the API reference's GatewayAdvertisedRoute).
const (
	gatewayRouteMaxPriority     = 65335
	gatewayRouteDefaultPriority = 100
)

// gatewayRouteName splits a route's name into its spoke and checks it.
func gatewayRouteName(name string) (spoke string, err error) {
	i := strings.LastIndex(name, "/"+gatewayRoutesColl+"/")
	if i < 0 || name[i+len(gatewayRoutesColl)+2:] == "" || strings.Contains(name[i+len(gatewayRoutesColl)+2:], "/") {
		return "", apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/spokes/{spoke}/gatewayAdvertisedRoutes/{gateway_advertised_route}", name)
	}
	if _, _, _, err := spokeName(name[:i]); err != nil {
		return "", apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/spokes/{spoke}/gatewayAdvertisedRoutes/{gateway_advertised_route}", name)
	}
	return name[:i], nil
}

// gatewaySpokeLocked is the gateway spoke spoke, or the error Google
// answers for a missing one or one of another type.
func (s *Server) gatewaySpokeLocked(spoke string) (*ncpb.Spoke, error) {
	sp, ok := s.spokes[spoke]
	if !ok {
		return nil, s.hubNotFound(spoke)
	}
	if sp.GetGateway() == nil {
		return nil, apierror.InvalidArgument("The spoke %s is a %s spoke: only a gateway spoke advertises gateway advertised routes", spoke, sp.GetSpokeType())
	}
	return sp, nil
}

// gatewayIPRange is ip_range as Google keeps it: a CIDR prefix, a bare
// address as its /32 or /128.
func gatewayIPRange(r string) (string, error) {
	r = strings.TrimSpace(r)
	if r == "" {
		return "", apierror.InvalidArgument("gateway_advertised_route.ip_range is required")
	}
	if !strings.Contains(r, "/") {
		a, err := netip.ParseAddr(r)
		if err != nil {
			return "", apierror.InvalidArgument("gateway_advertised_route.ip_range %q is not a valid IP address or CIDR range", r)
		}
		return netip.PrefixFrom(a, a.BitLen()).String(), nil
	}
	p, err := netip.ParsePrefix(r)
	if err != nil {
		return "", apierror.InvalidArgument("gateway_advertised_route.ip_range %q is not a valid CIDR range", r)
	}
	if p.Masked() != p {
		return "", apierror.InvalidArgument("gateway_advertised_route.ip_range %q has host bits set: use %s", r, p.Masked())
	}
	return p.String(), nil
}

func checkGatewayPriority(p *int32) error {
	if p != nil && (*p < 0 || *p > gatewayRouteMaxPriority) {
		return apierror.InvalidArgument("gateway_advertised_route.priority %d must be from 0 to %d", *p, gatewayRouteMaxPriority)
	}
	return nil
}

func (s *Server) CreateGatewayAdvertisedRoute(_ context.Context, req *ncpb.CreateGatewayAdvertisedRouteRequest) (*longrunningpb.Operation, error) {
	if _, _, _, err := spokeName(req.GetParent()); err != nil {
		return nil, apierror.InvalidArgument("parent %q must be projects/{project}/locations/{location}/spokes/{spoke}", req.GetParent())
	}
	if err := checkID("gateway_advertised_route_id", req.GetGatewayAdvertisedRouteId()); err != nil {
		return nil, err
	}
	in := req.GetGatewayAdvertisedRoute()
	if in == nil {
		return nil, apierror.InvalidArgument("gateway_advertised_route is required")
	}
	r := clone(in)
	r.Name = req.GetParent() + "/" + gatewayRoutesColl + "/" + req.GetGatewayAdvertisedRouteId()
	ipRange, err := gatewayIPRange(r.GetIpRange())
	if err != nil {
		return nil, err
	}
	if err := checkGatewayPriority(r.Priority); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.gatewaySpokeLocked(req.GetParent()); err != nil {
		return nil, err
	}
	if _, ok := s.gatewayRoutes[r.Name]; ok {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", r.Name)
	}
	r.IpRange = ipRange
	if r.Priority == nil {
		r.Priority = proto.Int32(gatewayRouteDefaultPriority)
	}
	now := timestamppb.New(s.now())
	r.CreateTime, r.UpdateTime = now, now
	r.UniqueId = newUUID()
	r.State = ncpb.State_ACTIVE
	s.gatewayRoutes[r.Name] = r
	return s.opLocked(strings.Join(strings.Split(r.Name, "/")[:4], "/"), r.Name, "create", clone(r))
}

func (s *Server) GetGatewayAdvertisedRoute(_ context.Context, req *ncpb.GetGatewayAdvertisedRouteRequest) (*ncpb.GatewayAdvertisedRoute, error) {
	if _, err := gatewayRouteName(req.GetName()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.gatewayRoutes[req.GetName()]
	if !ok {
		return nil, s.hubNotFound(req.GetName())
	}
	return clone(r), nil
}

func (s *Server) ListGatewayAdvertisedRoutes(_ context.Context, req *ncpb.ListGatewayAdvertisedRoutesRequest) (*ncpb.ListGatewayAdvertisedRoutesResponse, error) {
	if _, _, _, err := spokeName(req.GetParent()); err != nil {
		return nil, apierror.InvalidArgument("parent %q must be projects/{project}/locations/{location}/spokes/{spoke}", req.GetParent())
	}
	if req.GetPageSize() < 0 {
		return nil, apierror.InvalidArgument("page_size must not be negative")
	}
	s.mu.Lock()
	if _, ok := s.spokes[req.GetParent()]; !ok {
		s.mu.Unlock()
		return nil, s.hubNotFound(req.GetParent())
	}
	all := []*ncpb.GatewayAdvertisedRoute{}
	for _, k := range sortedKeys(s.gatewayRoutes, req.GetParent()+"/"+gatewayRoutesColl+"/") {
		all = append(all, clone(s.gatewayRoutes[k]))
	}
	s.mu.Unlock()
	out, next, err := listPage(gatewayRoutesColl+":"+req.GetParent(), all, req.GetFilter(), req.GetOrderBy(), req.GetPageToken(), req.GetPageSize(),
		func(r *ncpb.GatewayAdvertisedRoute) string { return r.GetName() })
	if err != nil {
		return nil, err
	}
	return &ncpb.ListGatewayAdvertisedRoutesResponse{GatewayAdvertisedRoutes: out, NextPageToken: next}, nil
}

// UpdateGatewayAdvertisedRoute changes a route's priority, labels or
// description; its IP range and recipient are fixed ("Only the priority
// can be changed", the how-to; labels and description are optional,
// mutable fields in the API reference). An empty mask overwrites every
// mutable field.
func (s *Server) UpdateGatewayAdvertisedRoute(_ context.Context, req *ncpb.UpdateGatewayAdvertisedRouteRequest) (*longrunningpb.Operation, error) {
	in := req.GetGatewayAdvertisedRoute()
	if in == nil {
		return nil, apierror.InvalidArgument("gateway_advertised_route is required")
	}
	if _, err := gatewayRouteName(in.GetName()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.gatewayRoutes[in.GetName()]
	if !ok {
		return nil, s.hubNotFound(in.GetName())
	}
	next := clone(cur)
	paths := req.GetUpdateMask().GetPaths()
	if len(paths) == 0 {
		paths = []string{"priority", "labels", "description"}
	}
	for _, p := range paths {
		switch p {
		case "priority":
			if err := checkGatewayPriority(in.Priority); err != nil {
				return nil, err
			}
			next.Priority = in.Priority
			if next.Priority == nil {
				next.Priority = proto.Int32(gatewayRouteDefaultPriority)
			}
		case "labels":
			next.Labels = in.GetLabels()
		case "description":
			next.Description = in.GetDescription()
		case "ip_range", "ipRange", "recipient":
			return nil, apierror.InvalidArgument("%s cannot be updated: delete the gateway advertised route and create a new one", p)
		case "name", "create_time", "createTime", "update_time", "updateTime", "unique_id", "uniqueId", "state":
			return nil, apierror.InvalidArgument("update_mask path %q is an output-only or identifier field", p)
		default:
			return nil, apierror.InvalidArgument("update_mask path %q is not a field of GatewayAdvertisedRoute", p)
		}
	}
	next.UpdateTime = timestamppb.New(s.now())
	s.gatewayRoutes[next.Name] = next
	return s.opLocked(strings.Join(strings.Split(next.Name, "/")[:4], "/"), next.Name, "update", clone(next))
}

func (s *Server) DeleteGatewayAdvertisedRoute(_ context.Context, req *ncpb.DeleteGatewayAdvertisedRouteRequest) (*longrunningpb.Operation, error) {
	if _, err := gatewayRouteName(req.GetName()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.gatewayRoutes[req.GetName()]; !ok {
		return nil, s.hubNotFound(req.GetName())
	}
	delete(s.gatewayRoutes, req.GetName())
	return s.opLocked(strings.Join(strings.Split(req.GetName(), "/")[:4], "/"), req.GetName(), "delete", nil)
}

// dropGatewayRoutesLocked forgets a deleted spoke's advertised routes.
func (s *Server) dropGatewayRoutesLocked(spoke string) {
	for k := range s.gatewayRoutes {
		if strings.HasPrefix(k, spoke+"/"+gatewayRoutesColl+"/") {
			delete(s.gatewayRoutes, k)
		}
	}
}

// checkGatewaySpoke checks a gateway spoke's fields (gcloud beta
// network-connectivity spokes gateways create, re-read 2026-12-13:
// --capacity, --ip-range-reservations and --region are required).
func checkGatewaySpoke(sp *ncpb.Spoke, location string) error {
	if location == "global" {
		return apierror.InvalidArgument("gateway spokes are regional: create the spoke in a region")
	}
	g := sp.GetGateway()
	if g.GetCapacity() == ncpb.Gateway_GATEWAY_CAPACITY_UNSPECIFIED {
		return apierror.InvalidArgument("gateway.capacity is required")
	}
	if len(g.GetIpRangeReservations()) == 0 {
		return apierror.InvalidArgument("gateway.ip_range_reservations is required")
	}
	for _, r := range g.GetIpRangeReservations() {
		p, err := netip.ParsePrefix(r.GetIpRange())
		if err != nil || p.Masked() != p {
			return apierror.InvalidArgument("gateway.ip_range_reservations ip_range %q is not a valid CIDR range", r.GetIpRange())
		}
	}
	// Output only.
	g.CloudRouters, g.SacAttachment = nil, ""
	sp.SpokeType = ncpb.SpokeType_GATEWAY
	return nil
}
