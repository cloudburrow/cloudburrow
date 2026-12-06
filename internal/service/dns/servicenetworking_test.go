package dns

import (
	"context"
	"net"
	"testing"

	mdns "github.com/miekg/dns"
)

// TestServiceNetworkingZones2487 (#2487, #2502): a producer DNS zone
// answers the consumer network through its peering zone and no other
// network; a peered DNS domain answers the producer network's pods from
// the consumer network's zone under its suffix, and nothing else of it.
func TestServiceNetworkingZones2487(t *testing.T) {
	consumer, producer := netURL("net-a"), "projects/9/global/networks/servicenetworking"
	zs := []ServiceNetworkingZone{
		{Project: "x-tp", Name: "z", DNSName: "svc.example.", Networks: []string{producer},
			Records: []ServiceNetworkingRecord{{Name: "db.svc.example.", Type: "A", TTL: 5, Data: []string{"10.72.0.91"}}}},
		{Project: "p", Name: "z", DNSName: "svc.example.", Networks: []string{consumer}, Peer: producer},
		{Project: "x-tp", Name: "corp", DNSName: "corp.example.", Networks: []string{producer}, Peer: consumer},
		// The consumer's own zones, one under the peered suffix and one not.
		{Project: "p", Name: "c", DNSName: "corp.example.", Networks: []string{consumer},
			Records: []ServiceNetworkingRecord{{Name: "db.corp.example.", Type: "A", TTL: 5, Data: []string{"10.71.0.77"}}}},
		{Project: "p", Name: "o", DNSName: "other.example.", Networks: []string{consumer},
			Records: []ServiceNetworkingRecord{{Name: "db.other.example.", Type: "A", TTL: 5, Data: []string{"10.71.0.78"}}}},
	}
	s, err := New(Options{Networks: testNetworks, ServiceNetworking: func() []ServiceNetworkingZone { return zs }})
	if err != nil {
		t.Fatal(err)
	}
	pods := map[string]PodInfo{"10.244.0.1": {Network: consumer, Instance: "vm-1", Zone: "us-central1-a", Project: project},
		"10.244.0.2": {Network: netURL("net-b"), Instance: "vm-2", Zone: "us-central1-a", Project: project},
		"10.244.0.3": {Network: producer}}
	r := s.NewResolver(ResolverOptions{Addr: "127.0.0.1:0", Upstream: []string{nxdomainUpstream(t)},
		Pod: func(ip net.IP) (PodInfo, bool) { p, ok := pods[ip.String()]; return p, ok }})
	if err := r.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop(context.Background()) })
	for _, c := range []struct {
		what, name string
		from       mdns.EDNS0
		want       string
	}{
		{"producer zone, consumer VM", "db.svc.example.", vm(1), "10.72.0.91"},
		{"producer zone, another network", "db.svc.example.", vm(2), ""},
		{"producer zone, producer pod", "db.svc.example.", vm(3), "10.72.0.91"},
		{"peered suffix, producer pod", "db.corp.example.", vm(3), "10.71.0.77"},
		{"outside the peered suffix, producer pod", "db.other.example.", vm(3), ""},
		{"peered suffix, another network", "db.corp.example.", vm(2), ""},
	} {
		if got := firstA(query(t, r.Addr(), c.name, mdns.TypeA, c.from)); got != c.want {
			t.Errorf("%s: %q; want %q", c.what, got, c.want)
		}
	}
	if names, _ := s.ForwardPlan(nil, ""); !contains(names, "svc.example.") || !contains(names, "corp.example.") {
		t.Errorf("the instance's ForwardPlan: %v", names)
	}
	if names, _ := s.ForwardPlan(map[string]bool{consumer: true}, "gke"); !contains(names, "svc.example.") {
		t.Errorf("the consumer network's ForwardPlan: %v", names)
	}
}
