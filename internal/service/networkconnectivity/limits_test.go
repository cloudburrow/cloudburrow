package networkconnectivity

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/quotalimit"
)

type fakeQuotas map[string]int64

func (f fakeQuotas) Value(_, service, id string, dims map[string]string) (int64, bool) {
	if service != ServiceName {
		return 0, false
	}
	if v, ok := f[id+"/"+dims["region"]]; ok {
		return v, true
	}
	v, ok := f[id]
	return v, ok
}

// TestSpokeLinkLimits (#2400 round 2): a hybrid spoke links at most 8 VPN
// tunnels, 6 VLAN attachments or 8 router appliance instances, and its
// include import ranges are at most 32; a VPC spoke's export ranges at
// most 16.
func TestSpokeLinkLimits(t *testing.T) {
	ctx := context.Background()
	s, f := newHubTest(t)
	const g = "projects/p/locations/global"
	ok(s.CreateHub(ctx, &ncpb.CreateHubRequest{Parent: g, HubId: "h", Hub: &ncpb.Hub{}}))
	hub := g + "/hubs/h"
	var tunnels, atts []string
	for i := range 9 {
		tn := fmt.Sprintf("projects/p/regions/us-central1/vpnTunnels/l%d", i)
		f.links[tn] = Link{Rel: tn, Network: "projects/p/global/networks/routing", Region: "us-central1", HA: true}
		tunnels = append(tunnels, tn)
		at := fmt.Sprintf("projects/p/regions/us-central1/interconnectAttachments/a%d", i)
		f.links[at] = Link{Rel: at, Network: "projects/p/global/networks/routing", Region: "us-central1"}
		atts = append(atts, at)
	}
	const r = "projects/p/locations/us-central1"
	_, err := s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: r, SpokeId: "t9", Spoke: &ncpb.Spoke{Hub: hub,
		LinkedVpnTunnels: &ncpb.LinkedVpnTunnels{Uris: tunnels}}})
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "at most 8") {
		t.Fatalf("9 tunnels: %v", err)
	}
	ok(s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: r, SpokeId: "t8", Spoke: &ncpb.Spoke{Hub: hub,
		LinkedVpnTunnels: &ncpb.LinkedVpnTunnels{Uris: tunnels[:8]}}}))
	_, err = s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: r, SpokeId: "a7", Spoke: &ncpb.Spoke{Hub: hub,
		LinkedInterconnectAttachments: &ncpb.LinkedInterconnectAttachments{Uris: atts[:7]}}})
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "at most 6") {
		t.Fatalf("7 attachments: %v", err)
	}
	var imports []string
	for i := range 33 {
		imports = append(imports, fmt.Sprintf("10.%d.0.0/16", 100+i))
	}
	_, err = s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: r, SpokeId: "a33", Spoke: &ncpb.Spoke{Hub: hub,
		LinkedInterconnectAttachments: &ncpb.LinkedInterconnectAttachments{Uris: atts[:6], IncludeImportRanges: imports}}})
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "at most 32") {
		t.Fatalf("33 import ranges: %v", err)
	}
	ok(s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: r, SpokeId: "a6", Spoke: &ncpb.Spoke{Hub: hub,
		LinkedInterconnectAttachments: &ncpb.LinkedInterconnectAttachments{Uris: atts[:6], IncludeImportRanges: imports[:32]}}}))
	sp := vpcSpoke(hub, "projects/p/global/networks/a", "")
	for i := range 17 {
		sp.LinkedVpcNetwork.ExcludeExportRanges = append(sp.LinkedVpcNetwork.ExcludeExportRanges, fmt.Sprintf("10.1.0.%d/32", i))
	}
	if _, err := s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: g, SpokeId: "x17", Spoke: sp}); status.Code(err) != codes.InvalidArgument ||
		!strings.Contains(err.Error(), "at most 16") {
		t.Fatalf("17 exclude ranges: %v", err)
	}
}

// TestHubQuotas (#2400 round 2): the quotas have no default Google
// publishes, so nothing is refused until a preference grants a value;
// then the next hub, VPC spoke or hybrid spoke past it is refused
// RESOURCE_EXHAUSTED with Google's quota message and ErrorInfo, and
// active VPC spokes per hub is never past its limit of 250.
func TestHubQuotas(t *testing.T) {
	ctx := context.Background()
	quotalimit.Use(nil)
	s, _ := newHubTest(t)
	const g = "projects/p/locations/global"
	ok(s.CreateHub(ctx, &ncpb.CreateHubRequest{Parent: g, HubId: "h1", Hub: &ncpb.Hub{}}))
	ok(s.CreateHub(ctx, &ncpb.CreateHubRequest{Parent: g, HubId: "h2", Hub: &ncpb.Hub{}}))

	quotalimit.Use(fakeQuotas{QuotaHubs: 2, QuotaVPCSpokes: 1, QuotaVPNSpokes + "/us-central1": 0})
	t.Cleanup(func() { quotalimit.Use(nil) })
	_, err := s.CreateHub(ctx, &ncpb.CreateHubRequest{Parent: g, HubId: "h3", Hub: &ncpb.Hub{}})
	st := status.Convert(err)
	if st.Code() != codes.ResourceExhausted || st.Message() != "Quota exceeded for quota metric 'Hubs' and limit 'Hubs per project' of service 'networkconnectivity.googleapis.com' for consumer 'project:p'." {
		t.Fatalf("third hub: %v", err)
	}
	var info *errdetails.ErrorInfo
	for _, d := range st.Details() {
		if i, ok := d.(*errdetails.ErrorInfo); ok {
			info = i
		}
	}
	if info == nil || info.GetMetadata()["quota_metric"] != ServiceName+"/global-per-project-hubs" || info.GetMetadata()["quota_limit_value"] != "2" {
		t.Fatalf("ErrorInfo: %v", info)
	}
	hub := g + "/hubs/h1"
	ok(s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: g, SpokeId: "sa", Spoke: vpcSpoke(hub, "projects/p/global/networks/a", "")}))
	if _, err := s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: g, SpokeId: "sb", Spoke: vpcSpoke(hub, "projects/p/global/networks/b", "")}); status.Code(err) != codes.ResourceExhausted ||
		!strings.Contains(err.Error(), "'VPC spokes per project'") {
		t.Fatalf("second VPC spoke: %v", err)
	}
	if _, err := s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: "projects/p/locations/us-central1", SpokeId: "t", Spoke: &ncpb.Spoke{Hub: hub,
		LinkedVpnTunnels: &ncpb.LinkedVpnTunnels{Uris: []string{"projects/p/regions/us-central1/vpnTunnels/t1"}}}}); status.Code(err) != codes.ResourceExhausted ||
		!strings.Contains(err.Error(), "'VPN tunnel spokes per project per region'") {
		t.Fatalf("VPN tunnel spoke past 0: %v", err)
	}

	// Active VPC spokes per hub: a preference past 250 is held to 250.
	quotalimit.Use(fakeQuotas{QuotaActiveVPCSpokeHub: 1000})
	if v := quotaValue("p", QuotaActiveVPCSpokeHub, ""); v != maxActiveVPCSpokesPerHub {
		t.Fatalf("active VPC spokes per hub granted 1000 = %d", v)
	}
	quotalimit.Use(nil)
	if v := quotaValue("p", QuotaActiveVPCSpokeHub, ""); v != maxActiveVPCSpokesPerHub {
		t.Fatalf("active VPC spokes per hub default = %d", v)
	}
	// A spoke of another project waiting for review is not active: it is
	// made, and accepting it is refused once the hub is full.
	quotalimit.Use(fakeQuotas{QuotaActiveVPCSpokeHub: 1})
	ok(s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: "projects/q/locations/global", SpokeId: "sc", Spoke: vpcSpoke(hub, "projects/q/global/networks/c", "")}))
	_, err = s.AcceptHubSpoke(ctx, &ncpb.AcceptHubSpokeRequest{Name: hub, SpokeUri: "projects/q/locations/global/spokes/sc"})
	if status.Code(err) != codes.ResourceExhausted || !strings.Contains(err.Error(), "'Active VPC spokes per hub'") {
		t.Fatalf("accept past the active quota: %v", err)
	}
	quotalimit.Use(nil)
	ok(s.AcceptHubSpoke(ctx, &ncpb.AcceptHubSpokeRequest{Name: hub, SpokeUri: "projects/q/locations/global/spokes/sc"}))
}

// TestQuota413 (#2400 round 2): the JSON API answers a quota's refusal
// 413 Request Entity Too Large, as the quotas page says.
func TestQuota413(t *testing.T) {
	s, _ := newHubTest(t)
	quotalimit.Use(fakeQuotas{QuotaHubs: 0})
	t.Cleanup(func() { quotalimit.Use(nil) })
	h := NewRESTHandler(s)
	req := httptest.NewRequest(http.MethodPost, "/v1/projects/p/locations/global/hubs?hubId=h", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge || !strings.Contains(w.Body.String(), `"code": 413`) && !strings.Contains(w.Body.String(), `"code":413`) {
		t.Fatalf("JSON quota refusal: %d %s", w.Code, w.Body.String())
	}
}

// TestRouteQuotas (#2425): subnet routes per hub route table, checked as
// a VPC spoke turns ACTIVE, and routing VPC networks per hub, as a
// hybrid spoke brings a new one; both the hub's project's quotas.
func TestRouteQuotas(t *testing.T) {
	ctx := context.Background()
	quotalimit.Use(nil)
	s, f := newHubTest(t)
	const g = "projects/p/locations/global"
	hub := g + "/hubs/h"
	ok(s.CreateHub(ctx, &ncpb.CreateHubRequest{Parent: g, HubId: "h", Hub: &ncpb.Hub{}}))
	quotalimit.Use(fakeQuotas{QuotaSubnetRoutes: 3, QuotaRoutingVPCs: 0})
	t.Cleanup(func() { quotalimit.Use(nil) })
	// a's primary and secondary ranges: 2 subnet routes; b's two subnets
	// would make 4.
	ok(s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: g, SpokeId: "sa", Spoke: vpcSpoke(hub, "projects/p/global/networks/a", "")}))
	_, err := s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: g, SpokeId: "sb", Spoke: vpcSpoke(hub, "projects/p/global/networks/b", "")})
	if status.Code(err) != codes.ResourceExhausted || !strings.Contains(err.Error(), "'Subnet routes per hub route table'") {
		t.Fatalf("a fourth subnet route: %v", err)
	}
	// d's one subnet makes 3: within the quota.
	ok(s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: g, SpokeId: "sd", Spoke: vpcSpoke(hub, "projects/p/global/networks/d", "")}))
	// Another project's spoke waits for review; accepting it is refused.
	ok(s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: "projects/q/locations/global", SpokeId: "sc", Spoke: vpcSpoke(hub, "projects/q/global/networks/c", "")}))
	if _, err := s.AcceptHubSpoke(ctx, &ncpb.AcceptHubSpokeRequest{Name: hub, SpokeUri: "projects/q/locations/global/spokes/sc"}); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("accept past the subnet routes quota: %v", err)
	}

	// Routing VPCs: none allowed, then one; a second network's spoke is
	// refused, the first network's second spoke is not.
	tunnel := func(id, uri string) error {
		_, err := s.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: "projects/p/locations/us-central1", SpokeId: id, Spoke: &ncpb.Spoke{Hub: hub,
			LinkedVpnTunnels: &ncpb.LinkedVpnTunnels{Uris: []string{uri}}}})
		return err
	}
	if err := tunnel("t1", "projects/p/regions/us-central1/vpnTunnels/t1"); status.Code(err) != codes.ResourceExhausted ||
		!strings.Contains(err.Error(), "'Routing VPC networks per hub'") {
		t.Fatalf("a routing VPC past 0: %v", err)
	}
	quotalimit.Use(fakeQuotas{QuotaRoutingVPCs: 1})
	if err := tunnel("t1", "projects/p/regions/us-central1/vpnTunnels/t1"); err != nil {
		t.Fatal(err)
	}
	for _, l := range []Link{{Rel: "projects/p/regions/us-central1/vpnTunnels/t2", Network: "projects/p/global/networks/routing", Region: "us-central1", HA: true},
		{Rel: "projects/p/regions/us-central1/vpnTunnels/t3", Network: "projects/p/global/networks/a", Region: "us-central1", HA: true}} {
		f.links[l.Rel] = l
	}
	if err := tunnel("t2", "projects/p/regions/us-central1/vpnTunnels/t2"); err != nil {
		t.Fatalf("the same routing VPC's second spoke: %v", err)
	}
	if err := tunnel("t3", "projects/p/regions/us-central1/vpnTunnels/t3"); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("a second routing VPC past 1: %v", err)
	}
}
