package dns

import (
	"testing"

	mdns "github.com/miekg/dns"
	dnsv1 "google.golang.org/api/dns/v1"
)

// TestWRRInAFreshPrivateZoneIsConsistent2986 drives the serving path of
// TestCloudDNSRound3FromVMs2350's routing policies many times: a private
// zone of an .internal name made moments before, a geolocation and a
// weighted round robin record set (weight 0 for 10.2.0.2, 5 for
// 10.2.0.1) added in one change, and a VM of us-central1 asking over TCP
// with its address, as the cluster's CoreDNS forwards it. Before the
// change the zone answers NXDOMAIN for the name (it holds none), and the
// VM asks then too, as the test's first polls do; once the change is
// done, every answer is 10.2.0.1 alone: "If a target has a weight of 0,
// traffic isn't routed to it" while another's is above 0, and a name of
// the zone is never NXDOMAIN (dns/docs/zones/manage-routing-policies,
// dns/docs/routing-policies-overview).
func TestWRRInAFreshPrivateZoneIsConsistent2986(t *testing.T) {
	s, svc := newRound3Server(t)
	addr := resolver3(t, s, nil, nxdomainUpstream(t), nil)
	mustZone(t, svc, &dnsv1.ManagedZone{Name: "rt", DnsName: "rt2986.internal.", Visibility: "private", Description: "",
		PrivateVisibilityConfig: &dnsv1.ManagedZonePrivateVisibilityConfig{Networks: []*dnsv1.ManagedZonePrivateVisibilityConfigNetwork{{NetworkUrl: "net-a"}}}})
	for i := 0; i < 20; i++ {
		if m := query(t, addr, "wrr.rt2986.internal.", mdns.TypeA, vm(1)); m.Rcode != mdns.RcodeNameError {
			t.Fatalf("before the change: %v", m)
		}
	}
	if _, err := svc.Changes.Create(project, "rt", &dnsv1.Change{Additions: []*dnsv1.ResourceRecordSet{
		{Name: "geo.rt2986.internal.", Type: "A", Ttl: 5, RoutingPolicy: &dnsv1.RRSetRoutingPolicy{Geo: &dnsv1.RRSetRoutingPolicyGeoPolicy{
			Items: []*dnsv1.RRSetRoutingPolicyGeoPolicyGeoPolicyItem{{Location: "europe-west1", Rrdatas: []string{"10.1.0.2"}},
				{Location: "us-central1", Rrdatas: []string{"10.1.0.1"}}}}}},
		{Name: "wrr.rt2986.internal.", Type: "A", Ttl: 5, RoutingPolicy: &dnsv1.RRSetRoutingPolicy{Wrr: &dnsv1.RRSetRoutingPolicyWrrPolicy{
			Items: []*dnsv1.RRSetRoutingPolicyWrrPolicyWrrPolicyItem{{Weight: 0, Rrdatas: []string{"10.2.0.2"}, ForceSendFields: []string{"Weight"}},
				{Weight: 5, Rrdatas: []string{"10.2.0.1"}}}}}},
	}}).Do(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1000; i++ {
		name := "wrr.rt2986.internal."
		want := "10.2.0.1"
		if i%10 == 0 {
			name, want = "geo.rt2986.internal.", "10.1.0.1"
		}
		m := query(t, addr, name, mdns.TypeA, vm(1))
		if m.Rcode != mdns.RcodeSuccess || len(m.Answer) != 1 || firstA(m) != want {
			t.Fatalf("query %d of %s: %v", i, name, m)
		}
	}
}
