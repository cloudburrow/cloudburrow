package dns

import (
	"context"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	mdns "github.com/miekg/dns"
	dnsv2 "google.golang.org/api/dns/v2"
	"google.golang.org/api/option"
)

const zonalCluster = "projects/p1/locations/us-central1/clusters/c1"

func newV2(t *testing.T, s *Server) *dnsv2.Service {
	t.Helper()
	ts := httptest.NewServer(NewRESTHandler(s, nil))
	t.Cleanup(ts.Close)
	svc, err := dnsv2.NewService(context.Background(), option.WithEndpoint(ts.URL+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func clusterBound(name, dnsName string) *dnsv2.ManagedZone {
	return &dnsv2.ManagedZone{Name: name, DnsName: dnsName, Description: "d", Visibility: "private",
		PrivateVisibilityConfig: &dnsv2.ManagedZonePrivateVisibilityConfig{
			GkeClusters: []*dnsv2.ManagedZonePrivateVisibilityConfigGKECluster{{GkeClusterName: zonalCluster}}}}
}

// TestZonalCloudDNS (#2350, round 7): the v2 API's zonal services through
// the official v2 client: a cluster-scoped private zone is made in a zone
// and seen only there, its records and response policies work, what zonal
// Cloud DNS does not support is refused, global is the v1 service, and
// the zone's service is restored from its own state file.
func TestZonalCloudDNS(t *testing.T) {
	state := filepath.Join(t.TempDir(), "dns.json")
	s, v1 := newTestServer(t, state)
	v2 := newV2(t, s)
	const loc = "us-central1-a"
	z, err := v2.ManagedZones.Create(project, loc, clusterBound("zz", "zonal.example.")).Do()
	if err != nil {
		t.Fatal(err)
	}
	if z.Visibility != "private" || z.Id == 0 {
		t.Fatalf("zone: %+v", z)
	}
	if l, err := v2.ManagedZones.List(project, loc).Do(); err != nil || len(l.ManagedZones) != 1 {
		t.Fatalf("zonal list: %v %v", l, err)
	}
	if l, err := v2.ManagedZones.List(project, "us-central1-b").Do(); err != nil || len(l.ManagedZones) != 0 {
		t.Fatalf("other zone's list: %v %v", l, err)
	}
	if l, err := v1.ManagedZones.List(project).Do(); err != nil || len(l.ManagedZones) != 0 {
		t.Fatalf("global list: %v %v", l, err)
	}
	if _, err := v2.ResourceRecordSets.Create(project, loc, "zz", &dnsv2.ResourceRecordSet{Name: "db.zonal.example.", Type: "A", Ttl: 60, Rrdatas: []string{"10.1.2.3"}}).Do(); err != nil {
		t.Fatal(err)
	}
	// Global through v2 is v1's.
	if _, err := v2.ManagedZones.Create(project, "global", &dnsv2.ManagedZone{Name: "g", DnsName: "g.example.", Description: ""}).Do(); err != nil {
		t.Fatal(err)
	}
	if _, err := v1.ManagedZones.Get(project, "g").Do(); err != nil {
		t.Fatalf("v2 global zone through v1: %v", err)
	}
	// Refusals.
	for name, mz := range map[string]*dnsv2.ManagedZone{
		"public":  {Name: "p", DnsName: "p.example.", Description: ""},
		"network": {Name: "n", DnsName: "n.example.", Description: "", Visibility: "private", PrivateVisibilityConfig: &dnsv2.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv2.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "net-a"}}}},
		"other region's cluster": {Name: "o", DnsName: "o.example.", Description: "", Visibility: "private", PrivateVisibilityConfig: &dnsv2.ManagedZonePrivateVisibilityConfig{
			GkeClusters: []*dnsv2.ManagedZonePrivateVisibilityConfigGKECluster{{GkeClusterName: "projects/p1/locations/europe-west1/clusters/c1"}}}},
	} {
		if _, err := v2.ManagedZones.Create(project, loc, mz).Do(); err == nil {
			t.Errorf("%s zone in a zonal service: no error", name)
		} else if code, _ := apiErr(err); code != 400 {
			t.Errorf("%s zone: %v; want 400", name, err)
		}
	}
	if _, err := v2.Policies.Create(project, loc, &dnsv2.Policy{Name: "pol"}).Do(); err == nil {
		t.Error("server policy in a zonal service: no error")
	}
	if _, err := v2.ResponsePolicies.Create(project, loc, &dnsv2.ResponsePolicy{ResponsePolicyName: "rp",
		Networks: []*dnsv2.ResponsePolicyNetwork{{NetworkUrl: "net-a"}}}).Do(); err == nil {
		t.Error("network-scoped response policy in a zonal service: no error")
	}
	if _, err := v2.ResponsePolicies.Create(project, loc, &dnsv2.ResponsePolicy{ResponsePolicyName: "rp",
		GkeClusters: []*dnsv2.ResponsePolicyGKECluster{{GkeClusterName: zonalCluster}}}).Do(); err != nil {
		t.Fatal(err)
	}
	if _, err := v2.ResponsePolicyRules.Create(project, loc, "rp", &dnsv2.ResponsePolicyRule{RuleName: "r", DnsName: "blocked.example.",
		LocalData: &dnsv2.ResponsePolicyRuleLocalData{LocalDatas: []*dnsv2.ResourceRecordSet{{Name: "blocked.example.", Type: "A", Ttl: 60, Rrdatas: []string{"10.9.9.9"}}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	if _, err := v2.ManagedZones.List(project, "mars-1").Do(); err == nil {
		t.Error("a location that is no zone: no error")
	}
	if _, err := os.Stat(zonalState(state, loc)); err != nil {
		t.Fatalf("zonal state file: %v", err)
	}
	// Restored from its own file.
	s2, err := New(Options{State: state, Networks: testNetworks, Clusters: s.opts.Clusters})
	if err != nil {
		t.Fatal(err)
	}
	zs := s2.zonalIfAny(loc)
	if zs == nil || len(zs.snapshot().zonesOf("", zonalCluster)) != 1 {
		t.Fatalf("restored zonal service: %v", zs)
	}

	// A pod of the cluster on a node in us-central1-a resolves the zonal
	// zone and rule; one on a node in us-central1-b does not.
	r := s.NewResolver(ResolverOptions{Addr: "127.0.0.1:0",
		Cluster: func(kind string) (string, string, bool) {
			return zonalCluster, "projects/p1/global/networks/net-b", kind == "kind-c1"
		},
		PodZone: func(cluster string, ip net.IP) string {
			if ip.String() == "10.60.0.5" {
				return "us-central1-a"
			}
			return "us-central1-b"
		}})
	if err := r.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop(context.Background()) })
	view := &mdns.EDNS0_LOCAL{Code: ViewOption, Data: []byte(GKEView + "kind-c1")}
	inA := &mdns.EDNS0_SUBNET{Code: mdns.EDNS0SUBNET, Family: 1, SourceNetmask: 32, Address: net.ParseIP("10.60.0.5").To4()}
	inB := &mdns.EDNS0_SUBNET{Code: mdns.EDNS0SUBNET, Family: 1, SourceNetmask: 32, Address: net.ParseIP("10.60.1.5").To4()}
	if m := query(t, r.Addr(), "db.zonal.example.", mdns.TypeA, view, inA); len(m.Answer) != 1 {
		t.Fatalf("zonal zone from its zone: %v", m)
	}
	if m := query(t, r.Addr(), "blocked.example.", mdns.TypeA, view, inA); len(m.Answer) != 1 {
		t.Fatalf("zonal rule from its zone: %v", m)
	}
	if m := query(t, r.Addr(), "db.zonal.example.", mdns.TypeA, view, inB); len(m.Answer) != 0 {
		t.Fatalf("zonal zone from another zone: %v", m)
	}
}

// TestGKEDomainHash: a stub domain's zone suffix is stable, 8 hex digits.
func TestGKEDomainHash(t *testing.T) {
	a, b := GKEDomainHash("corp.example"), GKEDomainHash("corp.example.")
	if len(a) != 8 || a != b || a == GKEDomainHash("other.example") {
		t.Fatalf("hashes %q %q", a, b)
	}
}
