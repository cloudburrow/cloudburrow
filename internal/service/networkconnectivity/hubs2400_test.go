package networkconnectivity

import (
	"context"
	"strings"
	"testing"
	"time"

	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// fakeHubs is Compute Engine as hubs see it: networks, subnets, links.
type fakeHubs struct {
	fakeCompute
	nets    map[string]Network
	subnets map[string][]Subnet
	links   map[string]Link
	learned map[string][]Learned
	dp      DataPlane
	ranges  []RangeInfo
	pbrs    []PolicyRoute
	ilbs    map[string]bool
}

func (f *fakeHubs) HasNetwork(ref, _ string) bool { _, ok := f.nets[ref]; return ok }
func (f *fakeHubs) Network(ref string) (Network, bool) {
	n, ok := f.nets[ref]
	return n, ok
}
func (f *fakeHubs) Subnets(n string) []Subnet { return f.subnets[n] }
func (f *fakeHubs) Link(ref string) (Link, bool) {
	l, ok := f.links[computeRel(ref)]
	return l, ok
}
func (f *fakeHubs) Learned(n string) []Learned      { return f.learned[n] }
func (f *fakeHubs) SetDataPlane(d DataPlane)        { f.dp = d }
func (f *fakeHubs) SetInternalRanges(l []RangeInfo) { f.ranges = l }
func (f *fakeHubs) InternalLB(_, ip string) bool    { return f.ilbs[ip] }
func (f *fakeHubs) SetPolicyRoutes(l []PolicyRoute) { f.pbrs = l }

func newHubTest(t *testing.T) (*Server, *fakeHubs) {
	t.Helper()
	f := &fakeHubs{fakeCompute: fakeCompute{made: map[string]string{}}, nets: map[string]Network{}, subnets: map[string][]Subnet{},
		links: map[string]Link{}, learned: map[string][]Learned{}, ilbs: map[string]bool{}}
	for i, n := range []string{"projects/p/global/networks/a", "projects/p/global/networks/b", "projects/q/global/networks/c",
		"projects/p/global/networks/d", "projects/p/global/networks/routing"} {
		f.nets[n] = Network{Rel: n, ID: string(rune('1' + i)), RoutingMode: "REGIONAL"}
	}
	f.nets["projects/p/global/networks/auto"] = Network{Rel: "projects/p/global/networks/auto", AutoMode: true}
	f.subnets["projects/p/global/networks/a"] = []Subnet{{Name: "projects/p/regions/us-central1/subnetworks/a1", Region: "us-central1",
		Range: "10.1.0.0/24", Secondary: []string{"10.11.0.0/24"}}}
	f.subnets["projects/p/global/networks/b"] = []Subnet{{Name: "projects/p/regions/us-central1/subnetworks/b1", Region: "us-central1", Range: "10.2.0.0/24"},
		{Name: "projects/p/regions/us-central1/subnetworks/b2", Region: "us-central1", Range: "10.2.1.0/24"}}
	f.subnets["projects/q/global/networks/c"] = []Subnet{{Name: "projects/q/regions/us-east1/subnetworks/c1", Region: "us-east1", Range: "10.3.0.0/24"}}
	f.subnets["projects/p/global/networks/d"] = []Subnet{{Name: "projects/p/regions/us-central1/subnetworks/d1", Region: "us-central1", Range: "10.4.0.0/24"}}
	f.links["projects/p/regions/us-central1/vpnTunnels/t1"] = Link{Rel: "projects/p/regions/us-central1/vpnTunnels/t1",
		Network: "projects/p/global/networks/routing", Region: "us-central1", HA: true}
	f.links["projects/p/regions/us-central1/vpnTunnels/classic"] = Link{Rel: "projects/p/regions/us-central1/vpnTunnels/classic",
		Network: "projects/p/global/networks/routing", Region: "us-central1"}
	f.learned["projects/p/global/networks/routing"] = []Learned{{Prefix: "192.168.50.0/24", Region: "us-central1",
		Link: "projects/p/regions/us-central1/vpnTunnels/t1", NextHop: "169.254.0.2", Priority: 100}}
	s, err := NewServer(Options{Compute: func() Compute { return f }})
	if err != nil {
		t.Fatal(err)
	}
	return s, f
}

func grpcCode(err error) codes.Code { return status.Code(err) }

// ok is v, panicking (failing the test) on err.
func ok[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func vpcSpoke(hub, net, group string) *ncpb.Spoke {
	return &ncpb.Spoke{Hub: hub, Group: group, LinkedVpcNetwork: &ncpb.LinkedVpcNetwork{Uri: "https://www.googleapis.com/compute/v1/" + net}}
}

func TestHubMeshRoutesAndDataPlane(t *testing.T) {
	ctx := context.Background()
	s, f := newHubTest(t)
	const g = "projects/p/locations/global"
	ok(s.CreateHub(ctx, &ncpb.CreateHubRequest{Parent: g, HubId: "h", Hub: &ncpb.Hub{Description: "mesh"}}))
	hub := g + "/hubs/h"
	h := ok(s.GetHub(ctx, &ncpb.GetHubRequest{Name: hub}))
	if h.GetPresetTopology() != ncpb.PresetTopology_MESH || h.GetPolicyMode() != ncpb.PolicyMode_PRESET || len(h.GetRouteTables()) != 1 {
		t.Fatalf("hub = %v", h)
	}
	gl := ok(s.ListGroups(ctx, &ncpb.ListGroupsRequest{Parent: hub}))
	if len(gl.GetGroups()) != 1 || !strings.HasSuffix(gl.GetGroups()[0].GetName(), "/groups/default") {
		t.Fatalf("groups = %v", gl)
	}
	ok(s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: g, SpokeId: "sa", Spoke: vpcSpoke(hub, "projects/p/global/networks/a", "")}))
	// Exclude b2's range.
	sb := vpcSpoke(hub, "projects/p/global/networks/b", "")
	sb.LinkedVpcNetwork.ExcludeExportRanges = []string{"10.2.1.0/24"}
	ok(s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: g, SpokeId: "sb", Spoke: sb}))
	sp := ok(s.GetSpoke(ctx, &ncpb.GetSpokeRequest{Name: g + "/spokes/sa"}))
	if sp.GetState() != ncpb.State_ACTIVE || sp.GetSpokeType() != ncpb.SpokeType_VPC_NETWORK || !strings.HasSuffix(sp.GetGroup(), "/groups/default") {
		t.Fatalf("spoke = %v", sp)
	}
	rl := ok(s.ListRoutes(ctx, &ncpb.ListRoutesRequest{Parent: hub + "/routeTables/default"}))
	got := map[string]bool{}
	for _, r := range rl.GetRoutes() {
		got[r.GetIpCidrRange()] = true
	}
	if !got["10.1.0.0/24"] || !got["10.11.0.0/24"] || !got["10.2.0.0/24"] || got["10.2.1.0/24"] {
		t.Fatalf("routes = %v", got)
	}
	r := ok(s.GetRoute(ctx, &ncpb.GetRouteRequest{Name: rl.GetRoutes()[0].GetName()}))
	if r.GetNextHopVpcNetwork().GetUri() == "" || r.GetState() != ncpb.State_ACTIVE {
		t.Fatalf("route = %v", r)
	}
	imp := f.dp.Imports["projects/p/global/networks/a"]
	if len(imp) != 1 || imp[0].Network != "projects/p/global/networks/b" || strings.Join(imp[0].Ranges, ",") != "10.2.0.0/24" {
		t.Fatalf("a imports %v", imp)
	}
	if f.dp.Hub["projects/p/global/networks/a"] != hub {
		t.Fatalf("hub of a = %q", f.dp.Hub["projects/p/global/networks/a"])
	}
	// One hub at a time; auto mode refused; a hub with spokes isn't deleted.
	if _, err := s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: g, SpokeId: "dup", Spoke: vpcSpoke(hub, "projects/p/global/networks/a", "")}); grpcCode(err) != codes.AlreadyExists {
		t.Fatalf("second spoke of a: %v", err)
	}
	if _, err := s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: g, SpokeId: "au", Spoke: vpcSpoke(hub, "projects/p/global/networks/auto", "")}); grpcCode(err) != codes.InvalidArgument {
		t.Fatalf("auto mode spoke: %v", err)
	}
	if _, err := s.DeleteHub(ctx, &ncpb.DeleteHubRequest{Name: hub}); grpcCode(err) != codes.FailedPrecondition {
		t.Fatalf("delete hub with spokes: %v", err)
	}
	// Topology is immutable.
	if _, err := s.UpdateHub(ctx, &ncpb.UpdateHubRequest{Hub: &ncpb.Hub{Name: hub, PresetTopology: ncpb.PresetTopology_STAR},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"preset_topology"}}}); grpcCode(err) != codes.InvalidArgument {
		t.Fatalf("topology update: %v", err)
	}
	// Leaving: cool-down before another hub.
	ok(s.DeleteSpoke(ctx, &ncpb.DeleteSpokeRequest{Name: g + "/spokes/sb"}))
	if len(f.dp.Imports["projects/p/global/networks/a"]) != 0 {
		t.Fatalf("a still imports %v", f.dp.Imports)
	}
	ok(s.CreateHub(ctx, &ncpb.CreateHubRequest{Parent: g, HubId: "h2", Hub: &ncpb.Hub{}}))
	if _, err := s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: g, SpokeId: "sb2", Spoke: vpcSpoke(g+"/hubs/h2", "projects/p/global/networks/b", "")}); grpcCode(err) != codes.FailedPrecondition {
		t.Fatalf("cool-down: %v", err)
	}
	s.now = func() time.Time { return time.Now().Add(11 * time.Minute) }
	ok(s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: g, SpokeId: "sb2", Spoke: vpcSpoke(g+"/hubs/h2", "projects/p/global/networks/b", "")}))
}

func TestHubStarAndReview(t *testing.T) {
	ctx := context.Background()
	s, f := newHubTest(t)
	const g = "projects/p/locations/global"
	ok(s.CreateHub(ctx, &ncpb.CreateHubRequest{Parent: g, HubId: "star", Hub: &ncpb.Hub{PresetTopology: ncpb.PresetTopology_STAR}}))
	hub := g + "/hubs/star"
	if _, err := s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: g, SpokeId: "x", Spoke: vpcSpoke(hub, "projects/p/global/networks/a", "")}); grpcCode(err) != codes.InvalidArgument {
		t.Fatalf("star spoke without group: %v", err)
	}
	ok(s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: g, SpokeId: "center", Spoke: vpcSpoke(hub, "projects/p/global/networks/a", "center")}))
	ok(s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: g, SpokeId: "e1", Spoke: vpcSpoke(hub, "projects/p/global/networks/b", "edge")}))
	ok(s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: g, SpokeId: "e2", Spoke: vpcSpoke(hub, "projects/p/global/networks/d", "edge")}))
	// Edge sees center only; center sees both edges.
	nets := func(n string) string {
		var l []string
		for _, i := range f.dp.Imports[n] {
			l = append(l, i.Network[strings.LastIndex(i.Network, "/")+1:])
		}
		return strings.Join(l, ",")
	}
	if got := nets("projects/p/global/networks/b"); got != "a" {
		t.Fatalf("edge b imports %q", got)
	}
	if got := nets("projects/p/global/networks/a"); got != "b,d" && got != "d,b" {
		t.Fatalf("center a imports %q", got)
	}
	edge := ok(s.ListRoutes(ctx, &ncpb.ListRoutesRequest{Parent: hub + "/routeTables/edge"}))
	for _, r := range edge.GetRoutes() {
		if r.GetIpCidrRange() == "10.4.0.0/24" || r.GetIpCidrRange() == "10.2.0.0/24" {
			t.Fatalf("edge table has edge route %v", r)
		}
	}
	// A spoke of another project is a proposal until the hub's admin accepts it.
	const gq = "projects/q/locations/global"
	ok(s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: gq, SpokeId: "c", Spoke: vpcSpoke(hub, "projects/q/global/networks/c", "edge")}))
	c := ok(s.GetSpoke(ctx, &ncpb.GetSpokeRequest{Name: gq + "/spokes/c"}))
	if c.GetState() != ncpb.State_INACTIVE || len(c.GetReasons()) != 1 || c.GetReasons()[0].GetCode() != ncpb.Spoke_StateReason_PENDING_REVIEW {
		t.Fatalf("proposal = %v", c)
	}
	if nets("projects/q/global/networks/c") != "" {
		t.Fatalf("pending spoke imports %v", f.dp.Imports)
	}
	ok(s.AcceptHubSpoke(ctx, &ncpb.AcceptHubSpokeRequest{Name: hub, SpokeUri: gq + "/spokes/c"}))
	c = ok(s.GetSpoke(ctx, &ncpb.GetSpokeRequest{Name: gq + "/spokes/c"}))
	if c.GetState() != ncpb.State_ACTIVE || nets("projects/q/global/networks/c") != "a" {
		t.Fatalf("accepted = %v, imports %v", c, f.dp.Imports)
	}
	ok(s.RejectHubSpoke(ctx, &ncpb.RejectHubSpokeRequest{Name: hub, SpokeUri: gq + "/spokes/c", Details: "no"}))
	c = ok(s.GetSpoke(ctx, &ncpb.GetSpokeRequest{Name: gq + "/spokes/c"}))
	if c.GetState() != ncpb.State_INACTIVE || c.GetReasons()[0].GetCode() != ncpb.Spoke_StateReason_REJECTED {
		t.Fatalf("rejected = %v", c)
	}
	// Hub spokes listing.
	hs := ok(s.ListHubSpokes(ctx, &ncpb.ListHubSpokesRequest{Name: hub, View: ncpb.ListHubSpokesRequest_DETAILED}))
	if len(hs.GetSpokes()) != 4 {
		t.Fatalf("hub spokes = %d", len(hs.GetSpokes()))
	}
}

func TestHybridSpoke(t *testing.T) {
	ctx := context.Background()
	s, f := newHubTest(t)
	const g = "projects/p/locations/global"
	ok(s.CreateHub(ctx, &ncpb.CreateHubRequest{Parent: g, HubId: "h", Hub: &ncpb.Hub{}}))
	hub := g + "/hubs/h"
	ok(s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: g, SpokeId: "a", Spoke: vpcSpoke(hub, "projects/p/global/networks/a", "")}))
	const r = "projects/p/locations/us-central1"
	vpn := func(t string) *ncpb.Spoke {
		return &ncpb.Spoke{Hub: hub, LinkedVpnTunnels: &ncpb.LinkedVpnTunnels{Uris: []string{"https://www.googleapis.com/compute/v1/projects/p/regions/us-central1/vpnTunnels/" + t},
			IncludeImportRanges: []string{"ALL_IPV4_RANGES"}}}
	}
	if _, err := s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: r, SpokeId: "classic", Spoke: vpn("classic")}); grpcCode(err) != codes.InvalidArgument {
		t.Fatalf("classic VPN spoke: %v", err)
	}
	if _, err := s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: g, SpokeId: "glob", Spoke: vpn("t1")}); grpcCode(err) != codes.InvalidArgument {
		t.Fatalf("global hybrid spoke: %v", err)
	}
	ok(s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: r, SpokeId: "vpn", Spoke: vpn("t1")}))
	sp := ok(s.GetSpoke(ctx, &ncpb.GetSpokeRequest{Name: r + "/spokes/vpn"}))
	if sp.GetSpokeType() != ncpb.SpokeType_VPN_TUNNEL || sp.GetLinkedVpnTunnels().GetVpcNetwork() == "" {
		t.Fatalf("vpn spoke = %v", sp)
	}
	if h := f.dp.Hybrid["projects/p/global/networks/a"]; len(h) != 1 || h[0].Network != "projects/p/global/networks/routing" {
		t.Fatalf("a's hybrid = %v", h)
	}
	if adv := f.dp.Advertise["projects/p/regions/us-central1/vpnTunnels/t1"]; strings.Join(adv, ",") != "10.1.0.0/24,10.11.0.0/24" {
		t.Fatalf("advertised = %v", adv)
	}
	rl := ok(s.ListRoutes(ctx, &ncpb.ListRoutesRequest{Parent: hub + "/routeTables/default"}))
	dyn := false
	for _, rt := range rl.GetRoutes() {
		if rt.GetType() == ncpb.RouteType_DYNAMIC_ROUTE && rt.GetIpCidrRange() == "192.168.50.0/24" && rt.GetNextHopVpnTunnel().GetUri() != "" {
			dyn = true
		}
	}
	if !dyn {
		t.Fatalf("no dynamic route in %v", rl.GetRoutes())
	}
}

func TestSpokeUpdateProposal(t *testing.T) {
	ctx := context.Background()
	s, _ := newHubTest(t)
	const g, gq = "projects/p/locations/global", "projects/q/locations/global"
	ok(s.CreateHub(ctx, &ncpb.CreateHubRequest{Parent: g, HubId: "h", Hub: &ncpb.Hub{}}))
	hub := g + "/hubs/h"
	ok(s.UpdateGroup(ctx, &ncpb.UpdateGroupRequest{Group: &ncpb.Group{Name: hub + "/groups/default",
		AutoAccept: &ncpb.AutoAccept{AutoAcceptProjects: []string{"q"}}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"auto_accept"}}}))
	ok(s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: gq, SpokeId: "c", Spoke: vpcSpoke(hub, "projects/q/global/networks/c", "")}))
	c := ok(s.GetSpoke(ctx, &ncpb.GetSpokeRequest{Name: gq + "/spokes/c"}))
	if c.GetState() != ncpb.State_ACTIVE {
		t.Fatalf("auto-accepted spoke = %v", c)
	}
	if _, err := s.UpdateSpoke(ctx, &ncpb.UpdateSpokeRequest{Spoke: &ncpb.Spoke{Name: c.GetName(), Hub: "projects/p/locations/global/hubs/other"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"hub"}}}); grpcCode(err) != codes.InvalidArgument {
		t.Fatalf("hub update: %v", err)
	}
	// Bad filter: a partial overlap with the subnet.
	if _, err := s.UpdateSpoke(ctx, &ncpb.UpdateSpokeRequest{Spoke: &ncpb.Spoke{Name: c.GetName(),
		LinkedVpcNetwork: &ncpb.LinkedVpcNetwork{ExcludeExportRanges: []string{"10.3.0.0/25"}}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"linked_vpc_network.exclude_export_ranges"}}}); grpcCode(err) != codes.InvalidArgument {
		t.Fatalf("partial overlap exclude: %v", err)
	}
}

func TestInternalRanges(t *testing.T) {
	ctx := context.Background()
	s, f := newHubTest(t)
	const g = "projects/p/locations/global"
	// Overlapping a subnet is refused unless allowed.
	if _, err := s.CreateInternalRange(ctx, &ncpb.CreateInternalRangeRequest{Parent: g, InternalRangeId: "x",
		InternalRange: &ncpb.InternalRange{Network: "a", IpCidrRange: "10.1.0.0/16"}}); grpcCode(err) != codes.InvalidArgument {
		t.Fatalf("overlapping range: %v", err)
	}
	ok(s.CreateInternalRange(ctx, &ncpb.CreateInternalRangeRequest{Parent: g, InternalRangeId: "ov",
		InternalRange: &ncpb.InternalRange{Network: "a", IpCidrRange: "10.1.0.0/16",
			Overlaps: []ncpb.InternalRange_Overlap{ncpb.InternalRange_OVERLAP_EXISTING_SUBNET_RANGE}}}))
	// Allocated by size: first available skips the subnets and ranges.
	ok(s.CreateInternalRange(ctx, &ncpb.CreateInternalRangeRequest{Parent: g, InternalRangeId: "first",
		InternalRange: &ncpb.InternalRange{Network: "projects/p/global/networks/a", PrefixLength: 16, TargetCidrRange: []string{"10.0.0.0/8"},
			AllocationOptions: &ncpb.InternalRange_AllocationOptions{AllocationStrategy: ncpb.InternalRange_FIRST_AVAILABLE}}}))
	r := ok(s.GetInternalRange(ctx, &ncpb.GetInternalRangeRequest{Name: g + "/internalRanges/first"}))
	if r.GetIpCidrRange() != "10.0.0.0/16" || r.GetUsage() != ncpb.InternalRange_FOR_VPC || r.GetPeering() != ncpb.InternalRange_FOR_SELF {
		t.Fatalf("allocated = %v", r)
	}
	ok(s.CreateInternalRange(ctx, &ncpb.CreateInternalRangeRequest{Parent: g, InternalRangeId: "second",
		InternalRange: &ncpb.InternalRange{Network: "a", PrefixLength: 16, TargetCidrRange: []string{"10.0.0.0/8"},
			AllocationOptions: &ncpb.InternalRange_AllocationOptions{AllocationStrategy: ncpb.InternalRange_FIRST_AVAILABLE}}}))
	r = ok(s.GetInternalRange(ctx, &ncpb.GetInternalRangeRequest{Name: g + "/internalRanges/second"}))
	if r.GetIpCidrRange() != "10.2.0.0/16" {
		t.Fatalf("second allocated = %v", r.GetIpCidrRange())
	}
	if len(f.ranges) != 3 {
		t.Fatalf("compute got %d ranges", len(f.ranges))
	}
	// Immutable ranges change only labels and description.
	ok(s.CreateInternalRange(ctx, &ncpb.CreateInternalRangeRequest{Parent: g, InternalRangeId: "imm",
		InternalRange: &ncpb.InternalRange{Network: "a", IpCidrRange: "172.16.0.0/24", Immutable: true}}))
	if _, err := s.UpdateInternalRange(ctx, &ncpb.UpdateInternalRangeRequest{InternalRange: &ncpb.InternalRange{Name: g + "/internalRanges/imm", IpCidrRange: "172.16.0.0/23"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"ip_cidr_range"}}}); grpcCode(err) != codes.InvalidArgument {
		t.Fatalf("immutable update: %v", err)
	}
	ok(s.UpdateInternalRange(ctx, &ncpb.UpdateInternalRangeRequest{InternalRange: &ncpb.InternalRange{Name: g + "/internalRanges/imm", Description: "d"},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"description"}}}))
	// A range with users can't be deleted.
	f.subnets["projects/p/global/networks/a"] = append(f.subnets["projects/p/global/networks/a"], Subnet{Name: "projects/p/regions/us-central1/subnetworks/u",
		Region: "us-central1", Range: "10.0.1.0/24", ReservedInternalRange: "https://networkconnectivity.googleapis.com/v1/" + g + "/internalRanges/first"})
	r = ok(s.GetInternalRange(ctx, &ncpb.GetInternalRangeRequest{Name: g + "/internalRanges/first"}))
	if len(r.GetUsers()) != 1 {
		t.Fatalf("users = %v", r.GetUsers())
	}
	if _, err := s.DeleteInternalRange(ctx, &ncpb.DeleteInternalRangeRequest{Name: g + "/internalRanges/first"}); grpcCode(err) != codes.FailedPrecondition {
		t.Fatalf("delete with users: %v", err)
	}
	ok(s.DeleteInternalRange(ctx, &ncpb.DeleteInternalRangeRequest{Name: g + "/internalRanges/imm"}))
}

func TestPolicyBasedRoutes(t *testing.T) {
	ctx := context.Background()
	s, f := newHubTest(t)
	const g = "projects/p/locations/global"
	f.ilbs["10.1.0.100"] = true
	if _, err := s.CreatePolicyBasedRoute(ctx, &ncpb.CreatePolicyBasedRouteRequest{Parent: g, PolicyBasedRouteId: "nofilter",
		PolicyBasedRoute: &ncpb.PolicyBasedRoute{Network: "projects/p/global/networks/a", NextHop: &ncpb.PolicyBasedRoute_NextHopIlbIp{NextHopIlbIp: "10.1.0.100"}}}); grpcCode(err) != codes.InvalidArgument {
		t.Fatalf("no filter: %v", err)
	}
	ok(s.CreatePolicyBasedRoute(ctx, &ncpb.CreatePolicyBasedRouteRequest{Parent: g, PolicyBasedRouteId: "ilb",
		PolicyBasedRoute: &ncpb.PolicyBasedRoute{Network: "projects/p/global/networks/a",
			Filter:  &ncpb.PolicyBasedRoute_Filter{ProtocolVersion: ncpb.PolicyBasedRoute_Filter_IPV4, DestRange: "10.2.0.0/16"},
			Target:  &ncpb.PolicyBasedRoute_VirtualMachine_{VirtualMachine: &ncpb.PolicyBasedRoute_VirtualMachine{Tags: []string{"pbr"}}},
			NextHop: &ncpb.PolicyBasedRoute_NextHopIlbIp{NextHopIlbIp: "10.1.0.100"}}}))
	ok(s.CreatePolicyBasedRoute(ctx, &ncpb.CreatePolicyBasedRouteRequest{Parent: g, PolicyBasedRouteId: "skip",
		PolicyBasedRoute: &ncpb.PolicyBasedRoute{Network: "projects/p/global/networks/a", Priority: 10,
			Filter:  &ncpb.PolicyBasedRoute_Filter{ProtocolVersion: ncpb.PolicyBasedRoute_Filter_IPV4, IpProtocol: "TCP", DestRange: "10.2.0.5/32"},
			NextHop: &ncpb.PolicyBasedRoute_NextHopOtherRoutes{NextHopOtherRoutes: ncpb.PolicyBasedRoute_DEFAULT_ROUTING}}}))
	ok(s.CreatePolicyBasedRoute(ctx, &ncpb.CreatePolicyBasedRouteRequest{Parent: g, PolicyBasedRouteId: "dead",
		PolicyBasedRoute: &ncpb.PolicyBasedRoute{Network: "projects/p/global/networks/a",
			Filter:  &ncpb.PolicyBasedRoute_Filter{ProtocolVersion: ncpb.PolicyBasedRoute_Filter_IPV4},
			NextHop: &ncpb.PolicyBasedRoute_NextHopIlbIp{NextHopIlbIp: "10.9.9.9"}}}))
	r := ok(s.GetPolicyBasedRoute(ctx, &ncpb.GetPolicyBasedRouteRequest{Name: g + "/policyBasedRoutes/ilb"}))
	if r.GetPriority() != 1000 || r.GetFilter().GetIpProtocol() != "ALL" || r.GetFilter().GetSrcRange() != "0.0.0.0/0" || len(r.GetWarnings()) != 0 ||
		r.GetKind() != "networkconnectivity#policyBasedRoute" {
		t.Fatalf("pbr = %v", r)
	}
	d := ok(s.GetPolicyBasedRoute(ctx, &ncpb.GetPolicyBasedRouteRequest{Name: g + "/policyBasedRoutes/dead"}))
	if len(d.GetWarnings()) != 1 || d.GetWarnings()[0].GetCode() != ncpb.PolicyBasedRoute_Warnings_RESOURCE_NOT_ACTIVE {
		t.Fatalf("dead pbr warnings = %v", d.GetWarnings())
	}
	if len(f.pbrs) != 3 || f.pbrs[0].Name != g+"/policyBasedRoutes/skip" || !f.pbrs[0].DefaultRouting || f.pbrs[1].AllVMs && f.pbrs[1].Name == g+"/policyBasedRoutes/ilb" {
		t.Fatalf("compute pbrs = %+v", f.pbrs)
	}
	ok(s.DeletePolicyBasedRoute(ctx, &ncpb.DeletePolicyBasedRouteRequest{Name: g + "/policyBasedRoutes/dead"}))
	if len(f.pbrs) != 2 {
		t.Fatalf("after delete %d", len(f.pbrs))
	}
}

func TestHubPersistence(t *testing.T) {
	ctx := context.Background()
	state := t.TempDir() + "/nc.json"
	f := &fakeHubs{fakeCompute: fakeCompute{made: map[string]string{}}, nets: map[string]Network{"projects/p/global/networks/a": {Rel: "projects/p/global/networks/a"}}}
	s, err := NewServer(Options{State: state, Compute: func() Compute { return f }})
	if err != nil {
		t.Fatal(err)
	}
	const g = "projects/p/locations/global"
	ok(s.CreateHub(ctx, &ncpb.CreateHubRequest{Parent: g, HubId: "h", Hub: &ncpb.Hub{}}))
	ok(s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: g, SpokeId: "a", Spoke: vpcSpoke(g+"/hubs/h", "projects/p/global/networks/a", "")}))
	s2, err := NewServer(Options{State: state, Compute: func() Compute { return f }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s2.GetSpoke(ctx, &ncpb.GetSpokeRequest{Name: g + "/spokes/a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.GetGroup(ctx, &ncpb.GetGroupRequest{Name: g + "/hubs/h/groups/default"}); err != nil {
		t.Fatal(err)
	}
}
