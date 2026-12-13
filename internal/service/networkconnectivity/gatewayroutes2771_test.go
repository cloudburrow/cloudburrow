package networkconnectivity

import (
	"context"
	"path/filepath"
	"testing"

	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// TestGatewayAdvertisedRoutes2771: a gateway spoke and its advertised
// routes, their defaults, validation, update and deletion, kept on disk,
// and out of the hub's route table (no SSE gateway).
func TestGatewayAdvertisedRoutes2771(t *testing.T) {
	ctx := context.Background()
	s, _ := newHubTest(t)
	s.state = filepath.Join(t.TempDir(), "ncc.json")
	ok(s.CreateHub(ctx, &ncpb.CreateHubRequest{Parent: "projects/p/locations/global", HubId: "h", Hub: &ncpb.Hub{}}))
	r := "projects/p/locations/us-central1"
	gw := &ncpb.Gateway{Capacity: ncpb.Gateway_CAPACITY_10_GBPS,
		IpRangeReservations: []*ncpb.Gateway_IpRangeReservation{{IpRange: "10.200.0.0/23"}}}

	for name, g := range map[string]*ncpb.Gateway{
		"no capacity":     {IpRangeReservations: gw.IpRangeReservations},
		"no reservations": {Capacity: ncpb.Gateway_CAPACITY_1_GBPS},
		"a bad range":     {Capacity: ncpb.Gateway_CAPACITY_1_GBPS, IpRangeReservations: []*ncpb.Gateway_IpRangeReservation{{IpRange: "10.200.0.1/23"}}},
	} {
		if _, err := s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: r, SpokeId: "bad", Spoke: &ncpb.Spoke{Hub: "h", Gateway: g}}); grpcCode(err) != codes.InvalidArgument {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: "projects/p/locations/global", SpokeId: "g", Spoke: &ncpb.Spoke{Hub: "h", Gateway: gw}}); grpcCode(err) != codes.InvalidArgument {
		t.Errorf("a global gateway spoke: %v", err)
	}
	ok(s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: r, SpokeId: "gw", Spoke: &ncpb.Spoke{Hub: "h", Gateway: gw}}))
	sp := ok(s.GetSpoke(ctx, &ncpb.GetSpokeRequest{Name: r + "/spokes/gw"}))
	if sp.GetSpokeType() != ncpb.SpokeType_GATEWAY || sp.GetState() != ncpb.State_ACTIVE {
		t.Fatalf("gateway spoke: %v", sp)
	}
	ok(s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: "projects/p/locations/global", SpokeId: "vpc",
		Spoke: &ncpb.Spoke{Hub: "h", LinkedVpcNetwork: &ncpb.LinkedVpcNetwork{Uri: "projects/p/global/networks/a"}}}))

	parent := r + "/spokes/gw"
	create := func(id string, in *ncpb.GatewayAdvertisedRoute) (*ncpb.GatewayAdvertisedRoute, error) {
		op, err := s.CreateGatewayAdvertisedRoute(ctx, &ncpb.CreateGatewayAdvertisedRouteRequest{Parent: parent, GatewayAdvertisedRouteId: id, GatewayAdvertisedRoute: in})
		if err != nil {
			return nil, err
		}
		out := &ncpb.GatewayAdvertisedRoute{}
		return out, op.GetResponse().UnmarshalTo(out)
	}
	got := ok(create("r1", &ncpb.GatewayAdvertisedRoute{IpRange: "192.168.7.9", Recipient: ncpb.GatewayAdvertisedRoute_ADVERTISE_TO_HUB}))
	if got.GetIpRange() != "192.168.7.9/32" || got.GetPriority() != 100 || got.Priority == nil || got.GetState() != ncpb.State_ACTIVE ||
		got.GetUniqueId() == "" || got.GetCreateTime() == nil || got.GetName() != parent+"/gatewayAdvertisedRoutes/r1" {
		t.Fatalf("r1: %v", got)
	}
	if got := ok(create("r2", &ncpb.GatewayAdvertisedRoute{IpRange: "2001:db8::1", Priority: proto.Int32(0)})); got.GetIpRange() != "2001:db8::1/128" || got.Priority == nil || got.GetPriority() != 0 {
		t.Fatalf("r2: %v", got)
	}
	for name, c := range map[string]struct {
		parent, id string
		in         *ncpb.GatewayAdvertisedRoute
		code       codes.Code
	}{
		"duplicate":     {parent, "r1", &ncpb.GatewayAdvertisedRoute{IpRange: "10.0.0.0/8"}, codes.AlreadyExists},
		"no range":      {parent, "x", &ncpb.GatewayAdvertisedRoute{}, codes.InvalidArgument},
		"host bits":     {parent, "x", &ncpb.GatewayAdvertisedRoute{IpRange: "10.0.0.1/8"}, codes.InvalidArgument},
		"not an ip":     {parent, "x", &ncpb.GatewayAdvertisedRoute{IpRange: "nope"}, codes.InvalidArgument},
		"priority high": {parent, "x", &ncpb.GatewayAdvertisedRoute{IpRange: "10.0.0.0/8", Priority: proto.Int32(65336)}, codes.InvalidArgument},
		"priority low":  {parent, "x", &ncpb.GatewayAdvertisedRoute{IpRange: "10.0.0.0/8", Priority: proto.Int32(-1)}, codes.InvalidArgument},
		"bad id":        {parent, "X_", &ncpb.GatewayAdvertisedRoute{IpRange: "10.0.0.0/8"}, codes.InvalidArgument},
		"no spoke":      {r + "/spokes/none", "x", &ncpb.GatewayAdvertisedRoute{IpRange: "10.0.0.0/8"}, codes.NotFound},
		"a vpc spoke":   {"projects/p/locations/global/spokes/vpc", "x", &ncpb.GatewayAdvertisedRoute{IpRange: "10.0.0.0/8"}, codes.InvalidArgument},
		"bad parent":    {"projects/p/hubs/h", "x", &ncpb.GatewayAdvertisedRoute{IpRange: "10.0.0.0/8"}, codes.InvalidArgument},
	} {
		if _, err := s.CreateGatewayAdvertisedRoute(ctx, &ncpb.CreateGatewayAdvertisedRouteRequest{Parent: c.parent, GatewayAdvertisedRouteId: c.id, GatewayAdvertisedRoute: c.in}); grpcCode(err) != c.code {
			t.Errorf("%s: %v, want %v", name, err, c.code)
		}
	}
	l := ok(s.ListGatewayAdvertisedRoutes(ctx, &ncpb.ListGatewayAdvertisedRoutesRequest{Parent: parent, PageSize: 1}))
	if len(l.GetGatewayAdvertisedRoutes()) != 1 || l.GetNextPageToken() == "" {
		t.Fatalf("list page 1: %v", l)
	}
	if l := ok(s.ListGatewayAdvertisedRoutes(ctx, &ncpb.ListGatewayAdvertisedRoutesRequest{Parent: parent, Filter: `ip_range="192.168.7.9/32"`})); len(l.GetGatewayAdvertisedRoutes()) != 1 {
		t.Fatalf("filtered list: %v", l)
	}

	// Update: priority yes, ip_range no.
	op := ok(s.UpdateGatewayAdvertisedRoute(ctx, &ncpb.UpdateGatewayAdvertisedRouteRequest{
		GatewayAdvertisedRoute: &ncpb.GatewayAdvertisedRoute{Name: parent + "/gatewayAdvertisedRoutes/r1", Priority: proto.Int32(500), IpRange: "1.1.1.1/32"},
		UpdateMask:             &fieldmaskpb.FieldMask{Paths: []string{"priority"}}}))
	up := &ncpb.GatewayAdvertisedRoute{}
	if err := op.GetResponse().UnmarshalTo(up); err != nil || up.GetPriority() != 500 || up.GetIpRange() != "192.168.7.9/32" {
		t.Fatalf("update: %v %v", up, err)
	}
	if _, err := s.UpdateGatewayAdvertisedRoute(ctx, &ncpb.UpdateGatewayAdvertisedRouteRequest{
		GatewayAdvertisedRoute: &ncpb.GatewayAdvertisedRoute{Name: parent + "/gatewayAdvertisedRoutes/r1", IpRange: "1.1.1.1/32"},
		UpdateMask:             &fieldmaskpb.FieldMask{Paths: []string{"ip_range"}}}); grpcCode(err) != codes.InvalidArgument {
		t.Errorf("ip_range update: %v", err)
	}
	if _, err := s.UpdateGatewayAdvertisedRoute(ctx, &ncpb.UpdateGatewayAdvertisedRouteRequest{
		GatewayAdvertisedRoute: &ncpb.GatewayAdvertisedRoute{Name: parent + "/gatewayAdvertisedRoutes/none"}}); grpcCode(err) != codes.NotFound {
		t.Errorf("missing update: %v", err)
	}

	// No SSE gateway: nothing reaches the hub's route table.
	for _, rt := range s.routesLocked("projects/p/locations/global/hubs/h/routeTables/default") {
		if rt.GetIpCidrRange() == "192.168.7.9/32" {
			t.Fatalf("an advertised route is in the hub table without an SSE gateway: %v", rt)
		}
	}

	// Restored from disk.
	s2, err := NewServer(Options{State: s.state})
	if err != nil {
		t.Fatal(err)
	}
	if g := ok(s2.GetGatewayAdvertisedRoute(ctx, &ncpb.GetGatewayAdvertisedRouteRequest{Name: parent + "/gatewayAdvertisedRoutes/r1"})); g.GetPriority() != 500 {
		t.Fatalf("restored: %v", g)
	}

	ok(s.DeleteGatewayAdvertisedRoute(ctx, &ncpb.DeleteGatewayAdvertisedRouteRequest{Name: parent + "/gatewayAdvertisedRoutes/r1"}))
	if _, err := s.GetGatewayAdvertisedRoute(ctx, &ncpb.GetGatewayAdvertisedRouteRequest{Name: parent + "/gatewayAdvertisedRoutes/r1"}); grpcCode(err) != codes.NotFound {
		t.Errorf("get after delete: %v", err)
	}
	if _, err := s.DeleteGatewayAdvertisedRoute(ctx, &ncpb.DeleteGatewayAdvertisedRouteRequest{Name: parent + "/gatewayAdvertisedRoutes/r1"}); grpcCode(err) != codes.NotFound {
		t.Errorf("second delete: %v", err)
	}
	if _, err := s.GetGatewayAdvertisedRoute(ctx, &ncpb.GetGatewayAdvertisedRouteRequest{Name: parent + "/routes/r1"}); grpcCode(err) != codes.InvalidArgument {
		t.Errorf("bad name: %v", err)
	}
	// Deleting the spoke drops its routes.
	ok(s.DeleteSpoke(ctx, &ncpb.DeleteSpokeRequest{Name: parent}))
	if len(s.gatewayRoutes) != 0 {
		t.Fatalf("routes outlived their spoke: %v", s.gatewayRoutes)
	}
}
