//go:build compat

package compat

import (
	"context"
	"fmt"
	"testing"
	"time"

	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/api/iterator"
	ncrest "google.golang.org/api/networkconnectivity/v1"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// TestNCCGatewayAdvertisedRoutes2771 drives the HubService methods the
// networkconnectivity 1.31.0 bump added (#2771) through the official
// networkconnectivity/apiv1 HubClient over gRPC, and the JSON API through
// google.golang.org/api/networkconnectivity/v1: a gateway spoke, its
// advertised routes created (a bare address kept as its /32, the default
// priority 100), read, listed, their priority updated, an IP range change
// refused, the documented refusals, and deleted.
//
// covers: google.cloud.networkconnectivity.v1.HubService/CreateGatewayAdvertisedRoute, google.cloud.networkconnectivity.v1.HubService/GetGatewayAdvertisedRoute, google.cloud.networkconnectivity.v1.HubService/ListGatewayAdvertisedRoutes, google.cloud.networkconnectivity.v1.HubService/UpdateGatewayAdvertisedRoute, google.cloud.networkconnectivity.v1.HubService/DeleteGatewayAdvertisedRoute, google.cloud.networkconnectivity.v1.HubService/CreateSpoke
func TestNCCGatewayAdvertisedRoutes2771(t *testing.T) {
	h := New(t)
	c := newNCCClients(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	sfx := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	region := "projects/" + p + "/locations/us-central1"

	hub := nccHub(ctx, t, c.hub, p, "gh-"+sfx, &ncpb.Hub{})
	if _, err := c.hub.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: region, SpokeId: "nocap-" + sfx,
		Spoke: &ncpb.Spoke{Hub: hub, Gateway: &ncpb.Gateway{IpRangeReservations: []*ncpb.Gateway_IpRangeReservation{{IpRange: "10.210.0.0/23"}}}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a gateway spoke without capacity: %v", err)
	}
	sp := nccSpoke(ctx, t, c.hub, region, "gw-"+sfx, &ncpb.Spoke{Hub: hub, Gateway: &ncpb.Gateway{Capacity: ncpb.Gateway_CAPACITY_10_GBPS,
		IpRangeReservations: []*ncpb.Gateway_IpRangeReservation{{IpRange: "10.210.0.0/23"}}}})
	if sp.GetSpokeType() != ncpb.SpokeType_GATEWAY || sp.GetState() != ncpb.State_ACTIVE {
		t.Fatalf("gateway spoke: %v", sp)
	}
	parent := sp.GetName()

	cop, err := c.hub.CreateGatewayAdvertisedRoute(ctx, &ncpb.CreateGatewayAdvertisedRouteRequest{Parent: parent, GatewayAdvertisedRouteId: "r1",
		GatewayAdvertisedRoute: &ncpb.GatewayAdvertisedRoute{IpRange: "192.168.70.9", Description: "one host",
			Recipient: ncpb.GatewayAdvertisedRoute_ADVERTISE_TO_HUB, Labels: map[string]string{"env": "test"}}})
	if err != nil {
		t.Fatalf("CreateGatewayAdvertisedRoute: %v", err)
	}
	r1, err := cop.Wait(ctx)
	if err != nil || r1.GetIpRange() != "192.168.70.9/32" || r1.GetPriority() != 100 || r1.GetState() != ncpb.State_ACTIVE ||
		r1.GetUniqueId() == "" || r1.GetRecipient() != ncpb.GatewayAdvertisedRoute_ADVERTISE_TO_HUB || r1.GetName() != parent+"/gatewayAdvertisedRoutes/r1" {
		t.Fatalf("created: %v, %v", r1, err)
	}
	cop, err = c.hub.CreateGatewayAdvertisedRoute(ctx, &ncpb.CreateGatewayAdvertisedRouteRequest{Parent: parent, GatewayAdvertisedRouteId: "r2",
		GatewayAdvertisedRoute: &ncpb.GatewayAdvertisedRoute{IpRange: "172.20.0.0/16", Priority: proto.Int32(10)}})
	if err == nil {
		_, err = cop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("create r2: %v", err)
	}
	for name, c2 := range map[string]struct {
		in   *ncpb.GatewayAdvertisedRoute
		id   string
		code codes.Code
	}{
		"duplicate":        {&ncpb.GatewayAdvertisedRoute{IpRange: "10.0.0.0/8"}, "r1", codes.AlreadyExists},
		"host bits":        {&ncpb.GatewayAdvertisedRoute{IpRange: "10.0.0.1/8"}, "x", codes.InvalidArgument},
		"priority 65336":   {&ncpb.GatewayAdvertisedRoute{IpRange: "10.0.0.0/8", Priority: proto.Int32(65336)}, "x", codes.InvalidArgument},
		"missing ip_range": {&ncpb.GatewayAdvertisedRoute{}, "x", codes.InvalidArgument},
	} {
		if _, err := c.hub.CreateGatewayAdvertisedRoute(ctx, &ncpb.CreateGatewayAdvertisedRouteRequest{Parent: parent, GatewayAdvertisedRouteId: c2.id,
			GatewayAdvertisedRoute: c2.in}); status.Code(err) != c2.code {
			t.Errorf("%s: %v, want %v", name, err, c2.code)
		}
	}
	if _, err := c.hub.CreateGatewayAdvertisedRoute(ctx, &ncpb.CreateGatewayAdvertisedRouteRequest{Parent: region + "/spokes/none-" + sfx,
		GatewayAdvertisedRouteId: "x", GatewayAdvertisedRoute: &ncpb.GatewayAdvertisedRoute{IpRange: "10.0.0.0/8"}}); status.Code(err) != codes.NotFound {
		t.Errorf("a missing spoke: %v", err)
	}

	if got, err := c.hub.GetGatewayAdvertisedRoute(ctx, &ncpb.GetGatewayAdvertisedRouteRequest{Name: r1.GetName()}); err != nil ||
		got.GetDescription() != "one host" || got.GetLabels()["env"] != "test" {
		t.Fatalf("GetGatewayAdvertisedRoute = %v, %v", got, err)
	}
	var names []string
	it := c.hub.ListGatewayAdvertisedRoutes(ctx, &ncpb.ListGatewayAdvertisedRoutesRequest{Parent: parent, PageSize: 1})
	for {
		r, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListGatewayAdvertisedRoutes: %v", err)
		}
		names = append(names, r.GetName())
	}
	if len(names) != 2 {
		t.Fatalf("listed %v", names)
	}

	uop, err := c.hub.UpdateGatewayAdvertisedRoute(ctx, &ncpb.UpdateGatewayAdvertisedRouteRequest{
		GatewayAdvertisedRoute: &ncpb.GatewayAdvertisedRoute{Name: r1.GetName(), Priority: proto.Int32(300)},
		UpdateMask:             &fieldmaskpb.FieldMask{Paths: []string{"priority"}}})
	if err != nil {
		t.Fatalf("UpdateGatewayAdvertisedRoute: %v", err)
	}
	if up, err := uop.Wait(ctx); err != nil || up.GetPriority() != 300 || up.GetIpRange() != "192.168.70.9/32" {
		t.Fatalf("updated: %v, %v", up, err)
	}
	if _, err := c.hub.UpdateGatewayAdvertisedRoute(ctx, &ncpb.UpdateGatewayAdvertisedRouteRequest{
		GatewayAdvertisedRoute: &ncpb.GatewayAdvertisedRoute{Name: r1.GetName(), IpRange: "10.9.0.0/16"},
		UpdateMask:             &fieldmaskpb.FieldMask{Paths: []string{"ip_range"}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("an ip_range update: %v", err)
	}

	// The JSON API.
	rs, err := ncrest.NewService(ctx, option.WithEndpoint("http://"+sqlComputeEndpoint(h)+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	jl, err := rs.Projects.Locations.Spokes.GatewayAdvertisedRoutes.List(parent).Context(ctx).Do()
	if err != nil || len(jl.GatewayAdvertisedRoutes) != 2 {
		t.Fatalf("JSON list: %v, %v", jl, err)
	}
	if jg, err := rs.Projects.Locations.Spokes.GatewayAdvertisedRoutes.Get(r1.GetName()).Context(ctx).Do(); err != nil || jg.Priority != 300 || jg.Recipient != "ADVERTISE_TO_HUB" {
		t.Fatalf("JSON get: %v, %v", jg, err)
	}

	dop, err := c.hub.DeleteGatewayAdvertisedRoute(ctx, &ncpb.DeleteGatewayAdvertisedRouteRequest{Name: r1.GetName()})
	if err == nil {
		err = dop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("DeleteGatewayAdvertisedRoute: %v", err)
	}
	if _, err := c.hub.GetGatewayAdvertisedRoute(ctx, &ncpb.GetGatewayAdvertisedRouteRequest{Name: r1.GetName()}); status.Code(err) != codes.NotFound {
		t.Errorf("get after delete: %v", err)
	}
}
