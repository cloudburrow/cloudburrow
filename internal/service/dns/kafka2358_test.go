package dns

import (
	"context"
	"net"
	"testing"

	mdns "github.com/miekg/dns"
)

// TestUnboundAndPublicAutomatedRecords: Managed Service for Apache Kafka's
// records (#2358 round 5). A connected network's VMs get their subnet's
// address; the instance's own pods, on no network, the unbound record;
// a VM of another network NXDOMAIN for a private cluster's name and the
// unbound record for a public cluster's; the internet the public record.
func TestUnboundAndPublicAutomatedRecords(t *testing.T) {
	const priv = "bootstrap.c1.us-central1.managedkafka.p.cloud.goog."
	const pub = "bootstrap.c2.us-central1.managedkafka.p.cloud.goog."
	const disc = "discovery-1.c2.us-central1.managedkafka.p.cloud.goog."
	auto := []AutoRecord{
		{Network: netURL("net-a"), Project: project, Name: priv, IP: "10.10.0.5", Zone: "kafka"},
		{Project: project, Name: priv, IP: "10.96.0.20", Unbound: true, Zone: "kafka"},
		{Network: netURL("net-a"), Project: project, Name: pub, IP: "10.10.0.9", Zone: "kafka"},
		{Project: project, Name: pub, IP: "10.96.0.20", Unbound: true, AnyNetwork: true, Zone: "kafka"},
		{Project: project, Name: pub, IP: "203.0.113.7", Public: true, Zone: "kafka"},
		{Project: project, Name: disc, IP: "203.0.113.7", Public: true, Zone: "kafka"},
	}
	s, err := New(Options{Networks: testNetworks, Automated: func() []AutoRecord { return auto }})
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
	for _, c := range []struct {
		what, name string
		from       mdns.EDNS0
		want       string
		rcode      int
	}{
		{"private, connected network", priv, vm(1), "10.10.0.5", mdns.RcodeSuccess},
		{"private, a pod on no network", priv, vm(9), "10.96.0.20", mdns.RcodeSuccess},
		{"private, another network", priv, vm(2), "", mdns.RcodeNameError},
		{"public, connected network", pub, vm(1), "10.10.0.9", mdns.RcodeSuccess},
		{"public, another network", pub, vm(2), "10.96.0.20", mdns.RcodeSuccess},
		{"public, a pod on no network", pub, vm(9), "10.96.0.20", mdns.RcodeSuccess},
		{"public, the internet", pub, nil, "203.0.113.7", mdns.RcodeSuccess},
		{"discovery, the internet", disc, nil, "203.0.113.7", mdns.RcodeSuccess},
		{"private, the internet: not a zone of this server", priv, nil, "", mdns.RcodeRefused},
	} {
		var m *mdns.Msg
		if c.from == nil {
			m = query(t, addr, c.name, mdns.TypeA)
		} else {
			m = query(t, addr, c.name, mdns.TypeA, c.from)
		}
		if got := firstA(m); got != c.want || m.Rcode != c.rcode {
			t.Errorf("%s: %q rcode %d; want %q rcode %d", c.what, got, m.Rcode, c.want, c.rcode)
		}
	}
	// The instance's cluster forwards the unbound names; a Kubernetes
	// Engine cluster's network plan does not take them.
	if names, _ := s.ForwardPlan(nil, ""); !contains(names, priv) || !contains(names, pub) {
		t.Errorf("the instance's ForwardPlan: %v", names)
	}
	if names, _ := s.ForwardPlan(map[string]bool{netURL("net-b"): true}, "gke"); contains(names, priv) {
		t.Errorf("net-b's ForwardPlan: %v", names)
	}
}
