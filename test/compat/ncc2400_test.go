//go:build compat

package compat

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	networkconnectivity "cloud.google.com/go/networkconnectivity/apiv1"
	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/api/iterator"
	ncrest "google.golang.org/api/networkconnectivity/v1"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// nccClients are the official Network Connectivity gRPC clients for
// hubs, internal ranges and policy-based routes, on the Compute Engine
// port (#2400).
type nccClients struct {
	hub    *networkconnectivity.HubClient
	ranges *networkconnectivity.InternalRangeClient
	pbr    *networkconnectivity.PolicyBasedRoutingClient
}

func newNCCClients(t *testing.T, h *Harness) nccClients {
	t.Helper()
	addr := sqlComputeEndpoint(h) // skips without Compute Engine
	opts := []option.ClientOption{option.WithEndpoint(addr), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))}
	ctx := h.Context()
	var c nccClients
	var err error
	if c.hub, err = networkconnectivity.NewHubClient(ctx, opts...); err != nil {
		t.Fatal(err)
	}
	if c.ranges, err = networkconnectivity.NewInternalRangeClient(ctx, opts...); err != nil {
		t.Fatal(err)
	}
	if c.pbr, err = networkconnectivity.NewPolicyBasedRoutingClient(ctx, opts...); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = c.hub.Close()
		_ = c.ranges.Close()
		_ = c.pbr.Close()
	})
	return c
}

// nccNet makes custom mode network name in project with subnets (name,
// cidr) in us-central1, deleted at cleanup after the hub's spokes.
func nccNet(ctx context.Context, t *testing.T, h *Harness, project, name string, subnets ...[2]string) string {
	t.Helper()
	opts := computeOpts(t, h)
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	wait := func(what string) func(*computeapi.Operation, error) {
		return func(op *computeapi.Operation, err error) {
			t.Helper()
			if err == nil {
				err = op.Wait(ctx)
			}
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
	}
	wait("network " + name)(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: project, NetworkResource: &computepb.Network{
		Name: proto.String(name), AutoCreateSubnetworks: proto.Bool(false)}}))
	rel := "projects/" + project + "/global/networks/" + name
	t.Cleanup(func() {
		c := context.Background()
		if op, err := nets.Delete(c, &computepb.DeleteNetworkRequest{Project: project, Network: name}); err == nil {
			_ = op.Wait(c)
		}
	})
	for _, s := range subnets {
		wait("subnet " + s[0])(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: project, Region: "us-central1",
			SubnetworkResource: &computepb.Subnetwork{Name: proto.String(s[0]), Network: proto.String(rel), IpCidrRange: proto.String(s[1])}}))
		sn := s[0]
		t.Cleanup(func() {
			c := context.Background()
			if op, err := subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: project, Region: "us-central1", Subnetwork: sn}); err == nil {
				_ = op.Wait(c)
			}
		})
	}
	return rel
}

// nccSpoke creates a spoke and waits on its operation.
func nccSpoke(ctx context.Context, t *testing.T, c *networkconnectivity.HubClient, parent, id string, sp *ncpb.Spoke) *ncpb.Spoke {
	t.Helper()
	op, err := c.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: parent, SpokeId: id, Spoke: sp})
	if err != nil {
		t.Fatalf("CreateSpoke %s: %v", id, err)
	}
	out, err := op.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateSpoke %s: %v", id, err)
	}
	t.Cleanup(func() {
		if op, err := c.DeleteSpoke(context.Background(), &ncpb.DeleteSpokeRequest{Name: parent + "/spokes/" + id}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	return out
}

// nccHub creates a hub, deleted at cleanup after its spokes.
func nccHub(ctx context.Context, t *testing.T, c *networkconnectivity.HubClient, project, id string, hub *ncpb.Hub) string {
	t.Helper()
	parent := "projects/" + project + "/locations/global"
	op, err := c.CreateHub(ctx, &ncpb.CreateHubRequest{Parent: parent, HubId: id, Hub: hub})
	if err != nil {
		t.Fatalf("CreateHub: %v", err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatalf("CreateHub: %v", err)
	}
	name := parent + "/hubs/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteHub(context.Background(), &ncpb.DeleteHubRequest{Name: name}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	return name
}

func nccRoutes(ctx context.Context, t *testing.T, c *networkconnectivity.HubClient, table string) map[string]*ncpb.Route {
	t.Helper()
	out := map[string]*ncpb.Route{}
	it := c.ListRoutes(ctx, &ncpb.ListRoutesRequest{Parent: table})
	for {
		r, err := it.Next()
		if err == iterator.Done {
			return out
		}
		if err != nil {
			t.Fatalf("ListRoutes %s: %v", table, err)
		}
		out[r.GetIpCidrRange()] = r
	}
}

// covers: google.cloud.networkconnectivity.v1.HubService/CreateHub, google.cloud.networkconnectivity.v1.HubService/GetHub, google.cloud.networkconnectivity.v1.HubService/ListHubs, google.cloud.networkconnectivity.v1.HubService/UpdateHub, google.cloud.networkconnectivity.v1.HubService/DeleteHub, google.cloud.networkconnectivity.v1.HubService/ListHubSpokes, google.cloud.networkconnectivity.v1.HubService/QueryHubStatus, google.cloud.networkconnectivity.v1.HubService/ListSpokes, google.cloud.networkconnectivity.v1.HubService/GetSpoke, google.cloud.networkconnectivity.v1.HubService/CreateSpoke, google.cloud.networkconnectivity.v1.HubService/UpdateSpoke, google.cloud.networkconnectivity.v1.HubService/RejectHubSpoke, google.cloud.networkconnectivity.v1.HubService/AcceptHubSpoke, google.cloud.networkconnectivity.v1.HubService/AcceptSpokeUpdate, google.cloud.networkconnectivity.v1.HubService/RejectSpokeUpdate, google.cloud.networkconnectivity.v1.HubService/DeleteSpoke, google.cloud.networkconnectivity.v1.HubService/GetRouteTable, google.cloud.networkconnectivity.v1.HubService/GetRoute, google.cloud.networkconnectivity.v1.HubService/ListRoutes, google.cloud.networkconnectivity.v1.HubService/ListRouteTables, google.cloud.networkconnectivity.v1.HubService/GetGroup, google.cloud.networkconnectivity.v1.HubService/ListGroups, google.cloud.networkconnectivity.v1.HubService/UpdateGroup, google.cloud.networkconnectivity.v1.InternalRangeService/CreateInternalRange, google.cloud.networkconnectivity.v1.InternalRangeService/GetInternalRange, google.cloud.networkconnectivity.v1.InternalRangeService/ListInternalRanges, google.cloud.networkconnectivity.v1.InternalRangeService/UpdateInternalRange, google.cloud.networkconnectivity.v1.InternalRangeService/DeleteInternalRange, google.cloud.networkconnectivity.v1.PolicyBasedRoutingService/CreatePolicyBasedRoute, google.cloud.networkconnectivity.v1.PolicyBasedRoutingService/GetPolicyBasedRoute, google.cloud.networkconnectivity.v1.PolicyBasedRoutingService/ListPolicyBasedRoutes, google.cloud.networkconnectivity.v1.PolicyBasedRoutingService/DeletePolicyBasedRoute
//
// TestNCCHubsThroughTheGoClient2400 (#2400), the official
// networkconnectivity/apiv1 gRPC clients and the JSON API through
// google.golang.org/api/networkconnectivity/v1, as
// network-connectivity-center/how-to/working-with-hubs-spokes describes
// them: a mesh hub (its default group and route table), two VPC spokes of
// its project, one excluding a subnet, the table's routes (primary and
// secondary subnet ranges, not the excluded one), a spoke of another
// project pending review, accepted and later rejected, an export range
// update of that spoke proposed and accepted, another rejected, the
// refusals Google documents (a network a spoke of two hubs, a hub with
// spokes deleted, its topology changed, a star hub's spoke without a
// group); an internal range reserved by size and one by range, a subnet
// that takes its range from one by naming it, refused without; and
// policy-based routes with their defaults and warnings.
func TestNCCHubsThroughTheGoClient2400(t *testing.T) {
	h := New(t)
	c := newNCCClients(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	q := p + "q"
	sfx := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	g, gq := "projects/"+p+"/locations/global", "projects/"+q+"/locations/global"

	hub := nccHub(ctx, t, c.hub, p, "nh-"+sfx, &ncpb.Hub{Description: "mesh hub"})
	na := nccNet(ctx, t, h, p, "nna-"+sfx, [2]string{"nna-" + sfx, "10.101.0.0/24"})
	nb := nccNet(ctx, t, h, p, "nnb-"+sfx, [2]string{"nnb-" + sfx, "10.102.0.0/24"}, [2]string{"nnb2-" + sfx, "10.102.1.0/24"})
	nq := nccNet(ctx, t, h, q, "nnq-"+sfx, [2]string{"nnq-" + sfx, "10.103.0.0/24"})

	got, err := c.hub.GetHub(ctx, &ncpb.GetHubRequest{Name: hub})
	if err != nil || got.GetState() != ncpb.State_ACTIVE || got.GetPresetTopology() != ncpb.PresetTopology_MESH ||
		len(got.GetRouteTables()) != 1 || !strings.HasSuffix(got.GetRouteTables()[0], "/routeTables/default") {
		t.Fatalf("GetHub = %v, %v", got, err)
	}
	gr, err := c.hub.GetGroup(ctx, &ncpb.GetGroupRequest{Name: hub + "/groups/default"})
	if err != nil || gr.GetRouteTable() != hub+"/routeTables/default" {
		t.Fatalf("GetGroup = %v, %v", gr, err)
	}
	if rt, err := c.hub.GetRouteTable(ctx, &ncpb.GetRouteTableRequest{Name: hub + "/routeTables/default"}); err != nil || rt.GetState() != ncpb.State_ACTIVE {
		t.Fatalf("GetRouteTable = %v, %v", rt, err)
	}
	uop, err := c.hub.UpdateHub(ctx, &ncpb.UpdateHubRequest{Hub: &ncpb.Hub{Name: hub, Description: "edited"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
	if err == nil {
		got, err = uop.Wait(ctx)
	}
	if err != nil || got.GetDescription() != "edited" {
		t.Fatalf("UpdateHub = %v, %v", got, err)
	}
	if _, err := c.hub.UpdateHub(ctx, &ncpb.UpdateHubRequest{Hub: &ncpb.Hub{Name: hub, PresetTopology: ncpb.PresetTopology_STAR},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"preset_topology"}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a topology change: %v", err)
	}

	sa := nccSpoke(ctx, t, c.hub, g, "sa-"+sfx, &ncpb.Spoke{Hub: hub, LinkedVpcNetwork: &ncpb.LinkedVpcNetwork{Uri: na}})
	if sa.GetState() != ncpb.State_ACTIVE || sa.GetSpokeType() != ncpb.SpokeType_VPC_NETWORK || sa.GetGroup() != hub+"/groups/default" {
		t.Fatalf("spoke a: %v", sa)
	}
	nccSpoke(ctx, t, c.hub, g, "sb-"+sfx, &ncpb.Spoke{Hub: hub, LinkedVpcNetwork: &ncpb.LinkedVpcNetwork{Uri: nb,
		ExcludeExportRanges: []string{"10.102.1.0/24"}}})
	if _, err := c.hub.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: g, SpokeId: "dup-" + sfx,
		Spoke: &ncpb.Spoke{Hub: hub, LinkedVpcNetwork: &ncpb.LinkedVpcNetwork{Uri: na}}}); status.Code(err) != codes.AlreadyExists {
		t.Errorf("a network a spoke twice: %v", err)
	}
	if _, err := c.hub.DeleteHub(ctx, &ncpb.DeleteHubRequest{Name: hub}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("DeleteHub with spokes: %v", err)
	}
	routes := nccRoutes(ctx, t, c.hub, hub+"/routeTables/default")
	if r := routes["10.101.0.0/24"]; r == nil || r.GetType() != ncpb.RouteType_VPC_PRIMARY_SUBNET || r.GetNextHopVpcNetwork().GetUri() == "" ||
		r.GetLocation() != "projects/"+p+"/locations/us-central1" {
		t.Fatalf("a's route: %v (all %v)", r, routes)
	}
	if routes["10.102.0.0/24"] == nil || routes["10.102.1.0/24"] != nil {
		t.Fatalf("b's routes, 10.102.1.0/24 excluded: %v", routes)
	}
	if r, err := c.hub.GetRoute(ctx, &ncpb.GetRouteRequest{Name: routes["10.101.0.0/24"].GetName()}); err != nil || r.GetUid() == "" {
		t.Fatalf("GetRoute = %v, %v", r, err)
	}
	tables := c.hub.ListRouteTables(ctx, &ncpb.ListRouteTablesRequest{Parent: hub})
	if rt, err := tables.Next(); err != nil || rt.GetName() != hub+"/routeTables/default" {
		t.Fatalf("ListRouteTables = %v, %v", rt, err)
	}
	if gl, err := c.hub.ListGroups(ctx, &ncpb.ListGroupsRequest{Parent: hub}).Next(); err != nil || gl.GetName() != hub+"/groups/default" {
		t.Fatalf("ListGroups = %v, %v", gl, err)
	}

	// Another project's spoke: a proposal for the hub's administrator.
	sq := nccSpoke(ctx, t, c.hub, gq, "sq-"+sfx, &ncpb.Spoke{Hub: hub, LinkedVpcNetwork: &ncpb.LinkedVpcNetwork{Uri: nq}})
	if sq.GetState() != ncpb.State_INACTIVE || len(sq.GetReasons()) != 1 || sq.GetReasons()[0].GetCode() != ncpb.Spoke_StateReason_PENDING_REVIEW {
		t.Fatalf("a proposal: %v", sq)
	}
	if _, ok := nccRoutes(ctx, t, c.hub, hub+"/routeTables/default")["10.103.0.0/24"]; ok {
		t.Fatal("a pending spoke's subnet is in the route table")
	}
	aop, err := c.hub.AcceptHubSpoke(ctx, &ncpb.AcceptHubSpokeRequest{Name: hub, SpokeUri: sq.GetName()})
	if err == nil {
		_, err = aop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("AcceptHubSpoke: %v", err)
	}
	if sp, err := c.hub.GetSpoke(ctx, &ncpb.GetSpokeRequest{Name: sq.GetName()}); err != nil || sp.GetState() != ncpb.State_ACTIVE {
		t.Fatalf("accepted: %v, %v", sp, err)
	}
	if _, ok := nccRoutes(ctx, t, c.hub, hub+"/routeTables/default")["10.103.0.0/24"]; !ok {
		t.Fatal("an accepted spoke's subnet is not in the route table")
	}
	// Its export filter changes are proposals too.
	propose := func(exclude string) *ncpb.Spoke {
		t.Helper()
		op, err := c.hub.UpdateSpoke(ctx, &ncpb.UpdateSpokeRequest{Spoke: &ncpb.Spoke{Name: sq.GetName(),
			LinkedVpcNetwork: &ncpb.LinkedVpcNetwork{ExcludeExportRanges: []string{exclude}}},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"linked_vpc_network.exclude_export_ranges"}}})
		if err != nil {
			t.Fatalf("UpdateSpoke: %v", err)
		}
		sp, err := op.Wait(ctx)
		if err != nil {
			t.Fatalf("UpdateSpoke: %v", err)
		}
		if len(sp.GetLinkedVpcNetwork().GetProposedExcludeExportRanges()) != 1 || len(sp.GetFieldPathsPendingUpdate()) == 0 {
			t.Fatalf("a proposed update: %v", sp)
		}
		return sp
	}
	sp := propose("10.103.0.0/24")
	uaop, err := c.hub.AcceptSpokeUpdate(ctx, &ncpb.AcceptSpokeUpdateRequest{Name: hub, SpokeUri: sq.GetName(), SpokeEtag: sp.GetEtag()})
	if err == nil {
		_, err = uaop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("AcceptSpokeUpdate: %v", err)
	}
	if _, ok := nccRoutes(ctx, t, c.hub, hub+"/routeTables/default")["10.103.0.0/24"]; ok {
		t.Fatal("the accepted exclude range is still routed")
	}
	sp = propose("10.200.0.0/24")
	urop, err := c.hub.RejectSpokeUpdate(ctx, &ncpb.RejectSpokeUpdateRequest{Name: hub, SpokeUri: sq.GetName(), SpokeEtag: sp.GetEtag(), Details: "no"})
	if err == nil {
		_, err = urop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("RejectSpokeUpdate: %v", err)
	}
	if sp, _ = c.hub.GetSpoke(ctx, &ncpb.GetSpokeRequest{Name: sq.GetName()}); strings.Join(sp.GetLinkedVpcNetwork().GetExcludeExportRanges(), ",") != "10.103.0.0/24" {
		t.Fatalf("after a rejected update: %v", sp)
	}
	rop, err := c.hub.RejectHubSpoke(ctx, &ncpb.RejectHubSpokeRequest{Name: hub, SpokeUri: sq.GetName(), Details: "not this one"})
	if err == nil {
		_, err = rop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("RejectHubSpoke: %v", err)
	}
	if sp, _ = c.hub.GetSpoke(ctx, &ncpb.GetSpokeRequest{Name: sq.GetName()}); sp.GetState() != ncpb.State_INACTIVE ||
		sp.GetReasons()[0].GetCode() != ncpb.Spoke_StateReason_REJECTED || sp.GetReasons()[0].GetUserDetails() != "not this one" {
		t.Fatalf("rejected: %v", sp)
	}
	n := 0
	hs := c.hub.ListHubSpokes(ctx, &ncpb.ListHubSpokesRequest{Name: hub, View: ncpb.ListHubSpokesRequest_DETAILED})
	for {
		_, err := hs.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		n++
	}
	if n != 3 {
		t.Errorf("ListHubSpokes: %d spokes, want 3", n)
	}
	ls := c.hub.ListSpokes(ctx, &ncpb.ListSpokesRequest{Parent: g})
	if s, err := ls.Next(); err != nil || !strings.HasPrefix(s.GetName(), g+"/spokes/") {
		t.Fatalf("ListSpokes = %v, %v", s, err)
	}
	qs := c.hub.QueryHubStatus(ctx, &ncpb.QueryHubStatusRequest{Name: hub})
	if _, err := qs.Next(); err != iterator.Done {
		t.Errorf("QueryHubStatus: %v", err)
	}
	// The JSON API lists the hub too.
	rs, err := ncrest.NewService(ctx, option.WithEndpoint("http://"+sqlComputeEndpoint(h)+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	if l, err := rs.Projects.Locations.Global.Hubs.List(g).Do(); err != nil || len(l.Hubs) == 0 {
		t.Fatalf("hubs.list over JSON = %v, %v", l, err)
	}

	// Star: a spoke names its group.
	star := nccHub(ctx, t, c.hub, p, "ns-"+sfx, &ncpb.Hub{PresetTopology: ncpb.PresetTopology_STAR})
	ns := nccNet(ctx, t, h, p, "nns-"+sfx, [2]string{"nns-" + sfx, "10.104.0.0/24"})
	if _, err := c.hub.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: g, SpokeId: "ss-" + sfx,
		Spoke: &ncpb.Spoke{Hub: star, LinkedVpcNetwork: &ncpb.LinkedVpcNetwork{Uri: ns}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a star spoke without a group: %v", err)
	}
	gop, err := c.hub.UpdateGroup(ctx, &ncpb.UpdateGroupRequest{Group: &ncpb.Group{Name: star + "/groups/edge",
		AutoAccept: &ncpb.AutoAccept{AutoAcceptProjects: []string{q}}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"auto_accept"}}})
	if err == nil {
		_, err = gop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("UpdateGroup: %v", err)
	}

	// Internal ranges.
	irop, err := c.ranges.CreateInternalRange(ctx, &ncpb.CreateInternalRangeRequest{Parent: g, InternalRangeId: "ir-" + sfx,
		InternalRange: &ncpb.InternalRange{Network: na, PrefixLength: 24, TargetCidrRange: []string{"10.110.0.0/16"},
			AllocationOptions: &ncpb.InternalRange_AllocationOptions{AllocationStrategy: ncpb.InternalRange_FIRST_AVAILABLE}}})
	var ir *ncpb.InternalRange
	if err == nil {
		ir, err = irop.Wait(ctx)
	}
	if err != nil || ir.GetIpCidrRange() != "10.110.0.0/24" || ir.GetUsage() != ncpb.InternalRange_FOR_VPC || ir.GetPeering() != ncpb.InternalRange_FOR_SELF {
		t.Fatalf("CreateInternalRange by size = %v, %v", ir, err)
	}
	t.Cleanup(func() {
		if op, err := c.ranges.DeleteInternalRange(context.Background(), &ncpb.DeleteInternalRangeRequest{Name: ir.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	if _, err := c.ranges.CreateInternalRange(ctx, &ncpb.CreateInternalRangeRequest{Parent: g, InternalRangeId: "iro-" + sfx,
		InternalRange: &ncpb.InternalRange{Network: na, IpCidrRange: "10.101.0.0/16"}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a range over a subnet: %v", err)
	}
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, computeOpts(t, h)...)
	sub := func(name, cidr, reserved string) error {
		sn := &computepb.Subnetwork{Name: proto.String(name), Network: proto.String(na)}
		if cidr != "" {
			sn.IpCidrRange = proto.String(cidr)
		}
		if reserved != "" {
			sn.ReservedInternalRange = proto.String(reserved)
		}
		op, err := subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: "us-central1", SubnetworkResource: sn})
		if err == nil {
			err = op.Wait(ctx)
			t.Cleanup(func() {
				if op, err := subs.Delete(context.Background(), &computepb.DeleteSubnetworkRequest{Project: p, Region: "us-central1", Subnetwork: name}); err == nil {
					_ = op.Wait(context.Background())
				}
			})
		}
		return err
	}
	if err := sub("irx-"+sfx, "10.110.0.0/25", ""); err == nil {
		t.Error("a subnet in a reserved range without naming it")
	}
	if err := sub("iru-"+sfx, "", "https://networkconnectivity.googleapis.com/v1/"+ir.GetName()); err != nil {
		t.Fatalf("a subnet naming the range: %v", err)
	}
	if s, err := subs.Get(ctx, &computepb.GetSubnetworkRequest{Project: p, Region: "us-central1", Subnetwork: "iru-" + sfx}); err != nil ||
		s.GetIpCidrRange() != "10.110.0.0/24" || !strings.HasSuffix(s.GetReservedInternalRange(), "/internalRanges/ir-"+sfx) {
		t.Fatalf("the range's subnet = %v, %v", s, err)
	}
	if r, err := c.ranges.GetInternalRange(ctx, &ncpb.GetInternalRangeRequest{Name: ir.GetName()}); err != nil || len(r.GetUsers()) != 1 {
		t.Fatalf("the range's users = %v, %v", r, err)
	}
	if _, err := c.ranges.DeleteInternalRange(ctx, &ncpb.DeleteInternalRangeRequest{Name: ir.GetName()}); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("a range with users deleted: %v", err)
	}
	ir2op, err := c.ranges.CreateInternalRange(ctx, &ncpb.CreateInternalRangeRequest{Parent: g, InternalRangeId: "ir2-" + sfx,
		InternalRange: &ncpb.InternalRange{Network: na, IpCidrRange: "172.20.0.0/24", Immutable: true, Description: "fixed"}})
	if err == nil {
		_, err = ir2op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("CreateInternalRange by range: %v", err)
	}
	if _, err := c.ranges.UpdateInternalRange(ctx, &ncpb.UpdateInternalRangeRequest{InternalRange: &ncpb.InternalRange{Name: g + "/internalRanges/ir2-" + sfx,
		IpCidrRange: "172.20.0.0/23"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"ip_cidr_range"}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("an immutable range's range changed: %v", err)
	}
	upop, err := c.ranges.UpdateInternalRange(ctx, &ncpb.UpdateInternalRangeRequest{InternalRange: &ncpb.InternalRange{Name: g + "/internalRanges/ir2-" + sfx,
		Description: "still fixed"}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}})
	if err == nil {
		_, err = upop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("UpdateInternalRange description: %v", err)
	}
	if l, err := c.ranges.ListInternalRanges(ctx, &ncpb.ListInternalRangesRequest{Parent: g}).Next(); err != nil || l.GetName() == "" {
		t.Fatalf("ListInternalRanges = %v, %v", l, err)
	}
	if op, err := c.ranges.DeleteInternalRange(ctx, &ncpb.DeleteInternalRangeRequest{Name: g + "/internalRanges/ir2-" + sfx}); err != nil {
		t.Fatalf("DeleteInternalRange: %v", err)
	} else if err := op.Wait(ctx); err != nil {
		t.Fatalf("DeleteInternalRange: %v", err)
	}

	// Policy-based routes.
	pop, err := c.pbr.CreatePolicyBasedRoute(ctx, &ncpb.CreatePolicyBasedRouteRequest{Parent: g, PolicyBasedRouteId: "pbr-" + sfx,
		PolicyBasedRoute: &ncpb.PolicyBasedRoute{Network: na,
			Filter:  &ncpb.PolicyBasedRoute_Filter{ProtocolVersion: ncpb.PolicyBasedRoute_Filter_IPV4, DestRange: "10.102.0.0/16"},
			Target:  &ncpb.PolicyBasedRoute_VirtualMachine_{VirtualMachine: &ncpb.PolicyBasedRoute_VirtualMachine{Tags: []string{"pbr"}}},
			NextHop: &ncpb.PolicyBasedRoute_NextHopIlbIp{NextHopIlbIp: "10.101.0.250"}}})
	var pr *ncpb.PolicyBasedRoute
	if err == nil {
		pr, err = pop.Wait(ctx)
	}
	if err != nil || pr.GetPriority() != 1000 || pr.GetFilter().GetIpProtocol() != "ALL" || pr.GetFilter().GetSrcRange() != "0.0.0.0/0" ||
		pr.GetKind() != "networkconnectivity#policyBasedRoute" {
		t.Fatalf("CreatePolicyBasedRoute = %v, %v", pr, err)
	}
	t.Cleanup(func() {
		if op, err := c.pbr.DeletePolicyBasedRoute(context.Background(), &ncpb.DeletePolicyBasedRouteRequest{Name: pr.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	if r, err := c.pbr.GetPolicyBasedRoute(ctx, &ncpb.GetPolicyBasedRouteRequest{Name: pr.GetName()}); err != nil || len(r.GetWarnings()) != 1 ||
		r.GetWarnings()[0].GetCode() != ncpb.PolicyBasedRoute_Warnings_RESOURCE_NOT_ACTIVE {
		t.Fatalf("a route to no load balancer: %v, %v", r, err)
	}
	if _, err := c.pbr.CreatePolicyBasedRoute(ctx, &ncpb.CreatePolicyBasedRouteRequest{Parent: g, PolicyBasedRouteId: "pbx-" + sfx,
		PolicyBasedRoute: &ncpb.PolicyBasedRoute{Network: na, Priority: 70000, Filter: &ncpb.PolicyBasedRoute_Filter{ProtocolVersion: ncpb.PolicyBasedRoute_Filter_IPV4},
			NextHop: &ncpb.PolicyBasedRoute_NextHopOtherRoutes{NextHopOtherRoutes: ncpb.PolicyBasedRoute_DEFAULT_ROUTING}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("priority 70000: %v", err)
	}
	if l, err := c.pbr.ListPolicyBasedRoutes(ctx, &ncpb.ListPolicyBasedRoutesRequest{Parent: g}).Next(); err != nil || l.GetName() != pr.GetName() {
		t.Fatalf("ListPolicyBasedRoutes = %v, %v", l, err)
	}
	if l, err := c.hub.ListHubs(ctx, &ncpb.ListHubsRequest{Parent: g}).Next(); err != nil || l.GetName() == "" {
		t.Fatalf("ListHubs = %v, %v", l, err)
	}
}
