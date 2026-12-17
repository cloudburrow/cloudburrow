package datastream

import (
	"context"
	"net/netip"
	"regexp"
	"strings"

	pb "cloud.google.com/go/datastream/apiv1/datastreampb"
	longrunningpb "cloud.google.com/go/longrunning/autogen/longrunningpb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// maxPrivateConnections is the quota of private connectivity
// configurations per project (https://docs.cloud.google.com/datastream/docs/quotas,
// read 2026-12-16: 5).
const maxPrivateConnections = 5

var networkRE = regexp.MustCompile(`^projects/([^/]+)/global/networks/([^/]+)$`)

// Datastream's peering subnet (VPC peering, read 2026-12-16:
// https://docs.cloud.google.com/datastream/docs/create-a-private-connectivity-configuration):
// "a free subnet for peering (CIDR of /29)" in RFC 1918, 100.64.0.0/10
// or 192.0.0.0/24, not overlapping Datastream's own 100.64.0.0/16 and
// 100.65.0.0/24.
var (
	peeringAllowed = []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("192.0.0.0/24")}
	peeringReserved = []netip.Prefix{netip.MustParsePrefix("100.64.0.0/16"), netip.MustParsePrefix("100.65.0.0/24")}
)

func checkPeeringSubnet(s string) error {
	p, err := netip.ParsePrefix(s)
	if err != nil || !p.Addr().Is4() {
		return apierror.InvalidArgument("vpc_peering_config.subnet %q is not an IPv4 CIDR range", s)
	}
	if p.Bits() != 29 {
		return apierror.InvalidArgument("vpc_peering_config.subnet %q must be a /29 range", s)
	}
	if p.Masked() != p {
		return apierror.InvalidArgument("vpc_peering_config.subnet %q is not the start of its /29 range", s)
	}
	in := false
	for _, a := range peeringAllowed {
		if a.Contains(p.Addr()) {
			in = true
		}
	}
	if !in {
		return apierror.InvalidArgument("vpc_peering_config.subnet %q must be in RFC 1918 space, 100.64.0.0/10 or 192.0.0.0/24", s)
	}
	for _, r := range peeringReserved {
		if r.Overlaps(p) {
			return apierror.InvalidArgument("vpc_peering_config.subnet %q overlaps %s, which Datastream reserves", s, r)
		}
	}
	return nil
}

func (s *Server) CreatePrivateConnection(ctx context.Context, req *pb.CreatePrivateConnectionRequest) (*longrunningpb.Operation, error) {
	project, _, err := checkParent("parent", req.GetParent())
	if err != nil {
		return nil, err
	}
	if err := checkID("private_connection", req.GetPrivateConnectionId()); err != nil {
		return nil, err
	}
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	in := req.GetPrivateConnection()
	if in == nil {
		return nil, apierror.InvalidArgument("private_connection is required")
	}
	switch {
	case in.GetVpcPeeringConfig() != nil:
		v := in.GetVpcPeeringConfig()
		m := networkRE.FindStringSubmatch(v.GetVpc())
		if m == nil {
			return nil, apierror.InvalidArgument("vpc_peering_config.vpc %q must be projects/{project}/global/networks/{network}", v.GetVpc())
		}
		if err := checkPeeringSubnet(v.GetSubnet()); err != nil {
			return nil, err
		}
		if !req.GetForce() && s.opts.Network != nil {
			if err := s.opts.Network(ctx, v.GetVpc()); err != nil {
				return nil, failedPrecondition("the VPC network %s: %v", v.GetVpc(), err)
			}
		}
	case in.GetPscInterfaceConfig() != nil:
		if !strings.Contains(in.GetPscInterfaceConfig().GetNetworkAttachment(), "/networkAttachments/") {
			return nil, apierror.InvalidArgument("psc_interface_config.network_attachment %q must be projects/{project}/regions/{region}/networkAttachments/{name}",
				in.GetPscInterfaceConfig().GetNetworkAttachment())
		}
	default:
		return nil, apierror.InvalidArgument("private_connection must set vpc_peering_config or psc_interface_config")
	}
	name := req.GetParent() + "/privateConnections/" + req.GetPrivateConnectionId()
	s.mu.Lock()
	defer s.mu.Unlock()
	if op, ok := s.replay(req.GetRequestId()); ok {
		return op, nil
	}
	if _, ok := s.privates[name]; ok {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", name)
	}
	if n := len(sortedKeys(s.privates, "projects/"+project+"/")); n >= maxPrivateConnections {
		return nil, quotaExceeded("a project has at most %d private connectivity configurations", maxPrivateConnections)
	}
	if v := in.GetVpcPeeringConfig(); v != nil {
		np, _ := netip.ParsePrefix(v.GetSubnet())
		for _, k := range sortedKeys(s.privates, "projects/"+project+"/") {
			o := s.privates[k].GetVpcPeeringConfig()
			if o.GetVpc() == v.GetVpc() {
				if op, err := netip.ParsePrefix(o.GetSubnet()); err == nil && op.Overlaps(np) {
					return nil, failedPrecondition("the subnet %s overlaps %s, the subnet of the private connection %s", v.GetSubnet(), o.GetSubnet(), k)
				}
			}
		}
	}
	pc := clone(in)
	pc.Name = name
	now := ts(s.now())
	pc.CreateTime, pc.UpdateTime, pc.State = now, now, pb.PrivateConnection_CREATED
	if req.GetValidateOnly() {
		return s.done(req.GetParent(), "create", name, "", pc, nil)
	}
	s.privates[name] = pc
	return s.done(req.GetParent(), "create", name, req.GetRequestId(), pc, nil)
}

func (s *Server) GetPrivateConnection(_ context.Context, req *pb.GetPrivateConnectionRequest) (*pb.PrivateConnection, error) {
	if privateRE.FindStringSubmatch(req.GetName()) == nil {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/privateConnections/{id}", req.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.privates[req.GetName()]
	if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetName())
	}
	return clone(p), nil
}

func (s *Server) ListPrivateConnections(_ context.Context, req *pb.ListPrivateConnectionsRequest) (*pb.ListPrivateConnectionsResponse, error) {
	if _, _, err := checkParent("parent", req.GetParent()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	var all []*pb.PrivateConnection
	for _, k := range sortedKeys(s.privates, req.GetParent()+"/privateConnections/") {
		all = append(all, clone(s.privates[k]))
	}
	s.mu.Unlock()
	out, next, err := listPage("datastream-privates:"+req.GetParent(), req.GetFilter(), req.GetOrderBy(), all, req.GetPageToken(), pageSize(req.GetPageSize()))
	if err != nil {
		return nil, err
	}
	return &pb.ListPrivateConnectionsResponse{PrivateConnections: out, NextPageToken: next}, nil
}

// DeletePrivateConnection deletes a private connection no connection
// profile uses; its routes go with it only with force ("If set to true,
// any child routes that belong to this PrivateConnection will also be
// deleted").
func (s *Server) DeletePrivateConnection(_ context.Context, req *pb.DeletePrivateConnectionRequest) (*longrunningpb.Operation, error) {
	if privateRE.FindStringSubmatch(req.GetName()) == nil {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/privateConnections/{id}", req.GetName())
	}
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if op, ok := s.replay(req.GetRequestId()); ok {
		return op, nil
	}
	if _, ok := s.privates[req.GetName()]; !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetName())
	}
	for _, k := range sortedKeys(s.profiles, "") {
		if s.profiles[k].GetPrivateConnectivity().GetPrivateConnection() == req.GetName() {
			return nil, failedPrecondition("the private connection %s is used by the connection profile %s", req.GetName(), k)
		}
	}
	routes := sortedKeys(s.routes, req.GetName()+"/routes/")
	if len(routes) > 0 && !req.GetForce() {
		return nil, failedPrecondition("the private connection %s has routes; delete them, or delete with force", req.GetName())
	}
	for _, k := range routes {
		delete(s.routes, k)
	}
	delete(s.privates, req.GetName())
	return s.done(parentOf(req.GetName()), "delete", req.GetName(), req.GetRequestId(), nil, nil)
}

func (s *Server) CreateRoute(_ context.Context, req *pb.CreateRouteRequest) (*longrunningpb.Operation, error) {
	if privateRE.FindStringSubmatch(req.GetParent()) == nil {
		return nil, apierror.InvalidArgument("parent %q must be projects/{project}/locations/{location}/privateConnections/{id}", req.GetParent())
	}
	if err := checkID("route", req.GetRouteId()); err != nil {
		return nil, err
	}
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	in := req.GetRoute()
	if in.GetDestinationAddress() == "" {
		return nil, apierror.InvalidArgument("route.destination_address is required")
	}
	if p := in.GetDestinationPort(); p < 0 || p > 65535 {
		return nil, apierror.InvalidArgument("route.destination_port %d is not a port", p)
	}
	name := req.GetParent() + "/routes/" + req.GetRouteId()
	s.mu.Lock()
	defer s.mu.Unlock()
	if op, ok := s.replay(req.GetRequestId()); ok {
		return op, nil
	}
	if _, ok := s.privates[req.GetParent()]; !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetParent())
	}
	if _, ok := s.routes[name]; ok {
		return nil, apierror.AlreadyExists("Resource '%s' already exists", name)
	}
	r := clone(in)
	r.Name = name
	now := ts(s.now())
	r.CreateTime, r.UpdateTime = now, now
	s.routes[name] = r
	return s.done(parentOf(name), "create", name, req.GetRequestId(), r, nil)
}

func (s *Server) GetRoute(_ context.Context, req *pb.GetRouteRequest) (*pb.Route, error) {
	if routeRE.FindStringSubmatch(req.GetName()) == nil {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/privateConnections/{id}/routes/{id}", req.GetName())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.routes[req.GetName()]
	if !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetName())
	}
	return clone(r), nil
}

func (s *Server) ListRoutes(_ context.Context, req *pb.ListRoutesRequest) (*pb.ListRoutesResponse, error) {
	if privateRE.FindStringSubmatch(req.GetParent()) == nil {
		return nil, apierror.InvalidArgument("parent %q must be projects/{project}/locations/{location}/privateConnections/{id}", req.GetParent())
	}
	s.mu.Lock()
	if _, ok := s.privates[req.GetParent()]; !ok {
		s.mu.Unlock()
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetParent())
	}
	var all []*pb.Route
	for _, k := range sortedKeys(s.routes, req.GetParent()+"/routes/") {
		all = append(all, clone(s.routes[k]))
	}
	s.mu.Unlock()
	out, next, err := listPage("datastream-routes:"+req.GetParent(), req.GetFilter(), req.GetOrderBy(), all, req.GetPageToken(), pageSize(req.GetPageSize()))
	if err != nil {
		return nil, err
	}
	return &pb.ListRoutesResponse{Routes: out, NextPageToken: next}, nil
}

func (s *Server) DeleteRoute(_ context.Context, req *pb.DeleteRouteRequest) (*longrunningpb.Operation, error) {
	if routeRE.FindStringSubmatch(req.GetName()) == nil {
		return nil, apierror.InvalidArgument("name %q must be projects/{project}/locations/{location}/privateConnections/{id}/routes/{id}", req.GetName())
	}
	if err := checkRequestID(req.GetRequestId()); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if op, ok := s.replay(req.GetRequestId()); ok {
		return op, nil
	}
	if _, ok := s.routes[req.GetName()]; !ok {
		return nil, apierror.NotFound("Resource '%s' was not found", req.GetName())
	}
	delete(s.routes, req.GetName())
	return s.done(parentOf(req.GetName()), "delete", req.GetName(), req.GetRequestId(), nil, nil)
}

// FetchStaticIps answers the addresses a stream's connections leave
// from, which a source's allowlist names.
func (s *Server) FetchStaticIps(_ context.Context, req *pb.FetchStaticIpsRequest) (*pb.FetchStaticIpsResponse, error) {
	if _, _, err := checkParent("name", req.GetName()); err != nil {
		return nil, err
	}
	var ips []string
	if s.opts.StaticIPs != nil {
		ips = s.opts.StaticIPs()
	}
	if len(ips) == 0 {
		ips = []string{"127.0.0.1"}
	}
	page, next, err := pageStrings("datastream-ips:"+req.GetName(), ips, req.GetPageToken(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	return &pb.FetchStaticIpsResponse{StaticIps: page, NextPageToken: next}, nil
}

// PrivateConnectionNetwork is a private connection's VPC network
// (projects/P/global/networks/N), "" for none or a PSC interface's.
func (s *Server) PrivateConnectionNetwork(name string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.privates[name].GetVpcPeeringConfig().GetVpc()
}
