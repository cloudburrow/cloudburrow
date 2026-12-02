package dns

import (
	"context"
	"net"
	"net/http/httptest"
	"sync"
	"testing"

	mdns "github.com/miekg/dns"
	dnsv1 "google.golang.org/api/dns/v1"
	"google.golang.org/api/option"
)

// Round 4 of Cloud DNS (#2350): records other services keep in networks'
// DNS, global internal names, and Certificate Manager's CNAME lookups.

// TestAutomatedRecords: Cloud SQL's automated Private Service Connect
// records answer the VMs of their network alone, change without a change
// to the API, sit below a response policy, and are forwarded by the
// clusters' CoreDNS.
func TestAutomatedRecords(t *testing.T) {
	var mu sync.Mutex
	auto := []AutoRecord{{Network: netURL("net-a"), Project: project, Name: "abc.def.us-central1.sql-psc.goog.", IP: "10.10.0.5"}}
	s, err := New(Options{Networks: testNetworks, Automated: func() []AutoRecord {
		mu.Lock()
		defer mu.Unlock()
		return append([]AutoRecord(nil), auto...)
	}})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(NewRESTHandler(s, nil))
	t.Cleanup(ts.Close)
	svc, err := dnsv1.NewService(context.Background(), option.WithEndpoint(ts.URL+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	pods := map[string]PodInfo{"10.244.0.1": {Network: netURL("net-a"), Instance: "vm-1", Zone: "us-central1-a", Project: project},
		"10.244.0.2": {Network: netURL("net-b"), Instance: "vm-2", Zone: "us-central1-a", Project: project}}
	r := s.NewResolver(ResolverOptions{Addr: "127.0.0.1:0", Upstream: []string{nxdomainUpstream(t)},
		Pod: func(ip net.IP) (PodInfo, bool) { p, ok := pods[ip.String()]; return p, ok }})
	if err := r.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop(context.Background()) })
	addr := r.Addr()
	const name = "abc.def.us-central1.sql-psc.goog."
	if got := firstA(query(t, addr, name, mdns.TypeA, vm(1))); got != "10.10.0.5" {
		t.Errorf("from net-a: %q", got)
	}
	if m := query(t, addr, name, mdns.TypeAAAA, vm(1)); m.Rcode != mdns.RcodeSuccess || len(m.Answer) != 0 || len(m.Ns) == 0 {
		t.Errorf("AAAA from net-a: want NODATA with the SOA, got %v", m)
	}
	if got := firstA(query(t, addr, name, mdns.TypeA, vm(2))); got != "" {
		t.Errorf("from net-b: %q", got)
	}
	if names, _ := s.ForwardPlan(map[string]bool{netURL("net-a"): true}, ""); !contains(names, name) {
		t.Errorf("ForwardPlan of net-a: %v", names)
	}
	// Not a managed zone of the project.
	if l, err := svc.ManagedZones.List(project).Do(); err != nil || len(l.ManagedZones) != 0 {
		t.Errorf("managedZones.list: %v, %v", l, err)
	}
	// A response policy rule over it wins, as over any private zone.
	if _, err := svc.ResponsePolicies.Create(project, &dnsv1.ResponsePolicy{ResponsePolicyName: "rp",
		Networks: []*dnsv1.ResponsePolicyNetwork{{NetworkUrl: "net-a"}}}).Do(); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ResponsePolicyRules.Create(project, "rp", &dnsv1.ResponsePolicyRule{RuleName: "r", DnsName: name,
		LocalData: &dnsv1.ResponsePolicyRuleLocalData{LocalDatas: []*dnsv1.ResourceRecordSet{{Name: name, Type: "A", Ttl: 30, Rrdatas: []string{"10.9.9.9"}}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	if got := firstA(query(t, addr, name, mdns.TypeA, vm(1))); got != "10.9.9.9" {
		t.Errorf("under a response policy rule: %q", got)
	}
	// A new endpoint is answered at once.
	mu.Lock()
	auto = append(auto, AutoRecord{Network: netURL("net-b"), Project: project, Name: "xyz.def.us-central1.sql-psc.goog", IP: "10.20.0.7"})
	mu.Unlock()
	if got := firstA(query(t, addr, "xyz.def.us-central1.sql-psc.goog.", mdns.TypeA, vm(2))); got != "10.20.0.7" {
		t.Errorf("a new record from net-b: %q", got)
	}
}

// TestPublicCNAME: Certificate Manager's lookup of a DNS authorization's
// CNAME in the public zones.
func TestPublicCNAME(t *testing.T) {
	s, svc := newTestServer(t, "")
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "pub", DnsName: "example.com.", Description: ""})
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "priv", DnsName: "example.org.", Visibility: "private", Description: "",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "net-a"}}}})
	for _, c := range []struct{ zone, name string }{{"pub", "_acme-challenge.example.com."}, {"priv", "_acme-challenge.example.org."}} {
		if _, err := svc.ResourceRecordSets.Create(project, c.zone, &dnsv1.ResourceRecordSet{Name: c.name, Type: "CNAME", Ttl: 30,
			Rrdatas: []string{"U.4.Authorize.CertificateManager.goog."}}).Do(); err != nil {
			t.Fatal(err)
		}
	}
	if got, ok := s.PublicCNAME("_ACME-challenge.example.com"); !ok || got != "u.4.authorize.certificatemanager.goog." {
		t.Errorf("public: %q %v", got, ok)
	}
	if got, ok := s.PublicCNAME("_acme-challenge.example.org."); ok {
		t.Errorf("a private zone's record: %q", got)
	}
	if _, ok := s.PublicCNAME("_acme-challenge.other.example.com."); ok {
		t.Error("no record")
	}
	// DomainRecords: TXT and CNAME of any zone, private ones included.
	if _, err := svc.ResourceRecordSets.Create(project, "priv", &dnsv1.ResourceRecordSet{Name: "db.example.org.", Type: "TXT", Ttl: 30,
		Rrdatas: []string{`"p1:us-central1:pg"`}}).Do(); err != nil {
		t.Fatal(err)
	}
	if txt, _ := s.DomainRecords("DB.example.org"); len(txt) != 1 || txt[0] != "p1:us-central1:pg" {
		t.Errorf("TXT: %q", txt)
	}
	if _, c := s.DomainRecords("_acme-challenge.example.org."); c != "u.4.authorize.certificatemanager.goog." {
		t.Errorf("CNAME: %q", c)
	}
	if txt, c := s.DomainRecords("none.example.org."); txt != nil || c != "" {
		t.Errorf("no record: %q %q", txt, c)
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}
