package dns

import (
	"path/filepath"
	"strings"
	"testing"

	dnsv1 "google.golang.org/api/dns/v1"
)

// TestListRecordSetsFilter (#2350, round 6): resourceRecordSets.list's
// AIP-160 filter, a name exact or by has_suffix and an optional type;
// with name or type, without a name, or of another form, 400 invalid.
func TestListRecordSetsFilter(t *testing.T) {
	_, svc := newTestServer(t, "")
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "z", DnsName: "example.com.", Description: ""})
	for _, r := range []*dnsv1.ResourceRecordSet{
		{Name: "example.com.", Type: "TXT", Ttl: 300, Rrdatas: []string{`"apex"`}},
		{Name: "www.example.com.", Type: "A", Ttl: 300, Rrdatas: []string{"10.0.0.1"}},
		{Name: "www.example.com.", Type: "TXT", Ttl: 300, Rrdatas: []string{`"w"`}},
		{Name: "a.b.example.com.", Type: "A", Ttl: 300, Rrdatas: []string{"10.0.0.2"}},
		{Name: "xb.example.com.", Type: "A", Ttl: 300, Rrdatas: []string{"10.0.0.3"}},
	} {
		if _, err := svc.ResourceRecordSets.Create(project, "z", r).Do(); err != nil {
			t.Fatal(err)
		}
	}
	names := func(filter string) string {
		t.Helper()
		out, err := svc.ResourceRecordSets.List(project, "z").Filter(filter).Do()
		if err != nil {
			t.Fatalf("filter %s: %v", filter, err)
		}
		var got []string
		for _, r := range out.Rrsets {
			got = append(got, r.Name+"/"+r.Type)
		}
		return strings.Join(got, " ")
	}
	cases := map[string]string{
		"`name`=\"www.example.com.\"":                          "www.example.com./A www.example.com./TXT",
		"`name`=\"www.example.com.\" AND type=\"A\"":           "www.example.com./A",
		"name = \"www.example.com\" AND type = \"txt\"":        "www.example.com./TXT",
		"`name`=`has_suffix`(\"b.example.com.\")":              "a.b.example.com./A",
		"`name`=`has_suffix`(\"example.com.\") AND type=\"A\"": "a.b.example.com./A www.example.com./A xb.example.com./A",
	}
	for f, want := range cases {
		if got := names(f); got != want {
			t.Errorf("filter %s: %s; want %s", f, got, want)
		}
	}
	for _, f := range []string{`type="A"`, `name="a." OR type="A"`, `name:"a."`, `name=has_prefix("a.")`, `name="a." AND name="b."`} {
		_, err := svc.ResourceRecordSets.List(project, "z").Filter(f).Do()
		if code, reason := apiErr(err); code != 400 || reason != "invalid" {
			t.Errorf("filter %s: %d %s; want 400 invalid", f, code, reason)
		}
	}
	_, err := svc.ResourceRecordSets.List(project, "z").Filter(`name="www.example.com."`).Name("www.example.com.").Do()
	if code, _ := apiErr(err); code != 400 {
		t.Errorf("filter with name: %v; want 400", err)
	}
}

// TestSyncGKE (#2350, round 6): Cloud DNS for GKE's zone and PTR rules
// are made, put back after a manual change, follow the records, survive
// a cluster kept as it is, and go with the cluster; a network bound to
// another response policy is a conflict.
func TestSyncGKE(t *testing.T) {
	state := filepath.Join(t.TempDir(), "dns.json")
	s, svc := newTestServer(t, state)
	const cl = "projects/p1/locations/us-central1-c/clusters/c1"
	net := "projects/p1/global/networks/net-a"
	zn := GKEZoneName(cl, false)
	if !strings.HasPrefix(zn, "gke-c1-") || !strings.HasSuffix(zn, "-dns") || len(zn) != len("gke-c1-")+8+len("-dns") {
		t.Fatalf("zone name %q", zn)
	}
	if got := GKEZoneName(cl, true); got != zn+"-vpc" {
		t.Fatalf("additive zone name %q", got)
	}
	pol := GKEPolicyName(net)
	spec := func(recs []*dnsv1.ResourceRecordSet, ptrs map[string]string) GKEZone {
		return GKEZone{Cluster: cl, Project: "p1", Zone: zn, DNSName: "vpc.example.", Description: "d", Network: net,
			Records: recs, Policy: pol, PTRs: ptrs}
	}
	a := &dnsv1.ResourceRecordSet{Name: "web.default.svc.vpc.example.", Type: "A", Ttl: GKERecordTTL, Rrdatas: []string{"10.20.0.5"}}
	if errs := s.SyncGKE([]GKEZone{spec([]*dnsv1.ResourceRecordSet{a}, map[string]string{"10.20.0.5": "web.default.svc.vpc.example."})}, nil); len(errs) > 0 {
		t.Fatal(errs)
	}
	z, err := svc.ManagedZones.Get(project, zn).Do()
	if err != nil || z.Visibility != "private" || z.DnsName != "vpc.example." ||
		len(z.PrivateVisibilityConfig.Networks) != 1 || !strings.HasSuffix(z.PrivateVisibilityConfig.Networks[0].NetworkUrl, net) {
		t.Fatalf("zone: %+v %v", z, err)
	}
	got, err := svc.ResourceRecordSets.Get(project, zn, a.Name, "A").Do()
	if err != nil || got.Rrdatas[0] != "10.20.0.5" {
		t.Fatalf("record: %+v %v", got, err)
	}
	rule, err := svc.ResponsePolicyRules.Get(project, pol, "gke-"+GKEClusterHash(cl)+"-10-20-0-5").Do()
	if err != nil || rule.DnsName != "5.0.20.10.in-addr.arpa." || rule.LocalData.LocalDatas[0].Type != "PTR" ||
		rule.LocalData.LocalDatas[0].Rrdatas[0] != "web.default.svc.vpc.example." {
		t.Fatalf("PTR rule: %+v %v", rule, err)
	}
	// A manual change is overwritten.
	if _, err := svc.ResourceRecordSets.Patch(project, zn, a.Name, "A", &dnsv1.ResourceRecordSet{Name: a.Name, Type: "A", Ttl: 60, Rrdatas: []string{"1.2.3.4"}}).Do(); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ResourceRecordSets.Create(project, zn, &dnsv1.ResourceRecordSet{Name: "mine.vpc.example.", Type: "A", Ttl: 60, Rrdatas: []string{"1.2.3.4"}}).Do(); err != nil {
		t.Fatal(err)
	}
	if errs := s.SyncGKE([]GKEZone{spec([]*dnsv1.ResourceRecordSet{a}, map[string]string{"10.20.0.5": "web.default.svc.vpc.example."})}, nil); len(errs) > 0 {
		t.Fatal(errs)
	}
	list, _ := svc.ResourceRecordSets.List(project, zn).Do()
	var names []string
	for _, r := range list.Rrsets {
		names = append(names, r.Name+"/"+r.Type+"/"+strings.Join(r.Rrdatas, ","))
	}
	if j := strings.Join(names, " "); strings.Contains(j, "mine.") || !strings.Contains(j, "web.default.svc.vpc.example./A/10.20.0.5") {
		t.Fatalf("after the controller's pass: %s", j)
	}
	// Kept: nothing changes, even with no spec.
	if errs := s.SyncGKE(nil, map[string]bool{cl: true}); len(errs) > 0 {
		t.Fatal(errs)
	}
	if _, err := svc.ManagedZones.Get(project, zn).Do(); err != nil {
		t.Fatalf("a kept cluster's zone: %v", err)
	}
	// Restored from the state file, the zone is still the controller's.
	s2, err := New(Options{State: state, Networks: testNetworks})
	if err != nil {
		t.Fatal(err)
	}
	if s2.zones[zoneKey("p1", zn)].GKECluster != cl {
		t.Fatal("the zone's cluster was not kept in the state file")
	}
	// Another response policy on a network is a conflict; GKE's is not.
	if c := s.GKEPolicyConflict(net); c != "" {
		t.Fatalf("GKE's own policy is a conflict: %s", c)
	}
	if _, err := svc.ResponsePolicies.Create(project, &dnsv1.ResponsePolicy{ResponsePolicyName: "mine",
		Networks: []*dnsv1.ResponsePolicyNetwork{{NetworkUrl: "net-b"}}}).Do(); err != nil {
		t.Fatal(err)
	}
	if c := s.GKEPolicyConflict("projects/p1/global/networks/net-b"); c != "mine" {
		t.Fatalf("conflict on net-b: %q", c)
	}
	// The cluster deleted: its zone and policy go.
	if errs := s.SyncGKE(nil, nil); len(errs) > 0 {
		t.Fatal(errs)
	}
	if _, err := svc.ManagedZones.Get(project, zn).Do(); err == nil {
		t.Fatal("the deleted cluster's zone is still there")
	}
	if _, err := svc.ResponsePolicies.Get(project, pol).Do(); err == nil {
		t.Fatal("the deleted cluster's response policy is still there")
	}
	if _, err := svc.ResponsePolicies.Get(project, "mine").Do(); err != nil {
		t.Fatalf("a user's response policy went with it: %v", err)
	}
	if _, err := svc.ManagedZones.List(project).Do(); err != nil {
		t.Fatal(err)
	}
}
