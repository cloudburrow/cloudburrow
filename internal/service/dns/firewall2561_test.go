package dns

import (
	"context"
	"errors"
	"testing"
	"time"

	dnsv1 "google.golang.org/api/dns/v1"
)

// TestFirewallLookup checks how a firewall rule's FQDN object resolves
// (#2561): through the network's private zone, with CNAME chasing and the
// shortest TTL; another network does not see the zone; NXDOMAIN is an
// error; and a network whose server policy has alternative name servers
// resolves none.
func TestFirewallLookup(t *testing.T) {
	s, svc := newTestServer(t, "")
	ft := &fakeTarget{addr: "10.50.0.1"}
	r := resolver2(t, s, ft, true, nil)
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "corp", DnsName: "corp.internal.", Visibility: "private", Description: "",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "net-a"}}}})
	for _, rr := range []*dnsv1.ResourceRecordSet{
		{Name: "db.corp.internal.", Type: "A", Ttl: 120, Rrdatas: []string{"10.0.0.5", "10.0.0.6"}},
		{Name: "db.corp.internal.", Type: "AAAA", Ttl: 300, Rrdatas: []string{"fd20::5"}},
		{Name: "alias.corp.internal.", Type: "CNAME", Ttl: 40, Rrdatas: []string{"db.corp.internal."}},
	} {
		if _, err := svc.ResourceRecordSets.Create(project, "corp", rr).Do(); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	a, err := r.FirewallLookup(ctx, netURL("net-a"), "us-central1", "db.corp.internal")
	if err != nil || len(a.V4) != 2 || a.V4[0] != "10.0.0.5" || len(a.V6) != 1 || a.V6[0] != "fd20::5" || a.TTL != 120*time.Second {
		t.Fatalf("db from net-a: %+v %v", a, err)
	}
	a, err = r.FirewallLookup(ctx, netURL("net-a"), "us-central1", "alias.corp.internal.")
	if err != nil || len(a.V4) != 2 || a.TTL != 40*time.Second {
		t.Fatalf("CNAME from net-a: %+v %v", a, err)
	}
	if _, err := r.FirewallLookup(ctx, netURL("net-a"), "us-central1", "none.corp.internal"); !errors.Is(err, ErrFirewallNoAnswer) {
		t.Errorf("NXDOMAIN: %v", err)
	}
	// net-b does not see the private zone; the upstream answers NXDOMAIN.
	if _, err := r.FirewallLookup(ctx, netURL("net-b"), "us-central1", "db.corp.internal"); !errors.Is(err, ErrFirewallNoAnswer) {
		t.Errorf("from net-b: %v", err)
	}
	if _, err := svc.Policies.Create(project, &dnsv1.Policy{Name: "alt", Networks: []*dnsv1.PolicyNetwork{{NetworkUrl: "net-a"}},
		AlternativeNameServerConfig: &dnsv1.PolicyAlternativeNameServerConfig{TargetNameServers: []*dnsv1.PolicyAlternativeNameServerConfigTargetNameServer{{Ipv4Address: "10.9.9.9"}}}}).Do(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.FirewallLookup(ctx, netURL("net-a"), "us-central1", "db.corp.internal"); !errors.Is(err, ErrFirewallAltNameServer) {
		t.Errorf("alternative name server: %v", err)
	}
}
