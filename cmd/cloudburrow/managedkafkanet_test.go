package main

import (
	"path/filepath"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/managedkafka"
)

// TestKafkaNetRecords: a cluster's endpoints become private services on
// their network, reserved addresses of their subnet and Cloud DNS records
// (#2358 round 5), and are kept across a restart.
func TestKafkaNetRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "eps.json")
	n := newKafkaNet(path)
	const cl = "projects/p/locations/us-central1/clusters/c"
	const sn = "projects/p/regions/us-central1/subnetworks/default"
	const network = "projects/p/global/networks/default"
	boot := "bootstrap.c.us-central1.managedkafka.p.cloud.goog"
	n.ips = map[string]kafkaIP{
		cl + "|" + sn + "|" + boot: {Cluster: cl, Project: "p", Subnet: sn, Network: network, Host: boot, IP: "10.128.0.9"},
	}
	n.last = []managedkafka.ClusterEndpoints{{Name: cl, Project: "p", Subnets: []string{sn}, Hosts: []string{boot}, Public: true,
		Discovery: []string{"discovery-1.c.us-central1.managedkafka.p.cloud.goog"}}}
	n.mu.Lock()
	n.saveLocked()
	n.mu.Unlock()

	ps := n.privateServices(network, "10.96.0.30")
	if len(ps) != 1 || ps[0].IP != "10.128.0.9" || ps[0].Port != 9092 || ps[0].TargetIP != "10.96.0.30" || len(ps[0].Forwards) != 1 || ps[0].Forwards[0].Port != 9192 {
		t.Errorf("private services: %+v", ps)
	}
	if ps := n.privateServices("projects/p/global/networks/other", "10.96.0.30"); len(ps) != 0 {
		t.Errorf("another network: %+v", ps)
	}
	if r := n.reserved(sn); r["10.128.0.9"] == "" || len(r) != 1 {
		t.Errorf("reserved: %v", r)
	}
	var bound, unbound, public int
	for _, r := range n.records("10.96.0.30", "203.0.113.4") {
		switch {
		case r.Public:
			public++
			if r.IP != "203.0.113.4" {
				t.Errorf("public record: %+v", r)
			}
		case r.Unbound:
			unbound++
			if r.IP != "10.96.0.30" || !r.AnyNetwork {
				t.Errorf("unbound record of a public cluster: %+v", r)
			}
		default:
			bound++
			if r.Network != network || r.IP != "10.128.0.9" {
				t.Errorf("bound record: %+v", r)
			}
		}
	}
	if bound != 1 || unbound != 1 || public != 2 {
		t.Errorf("records: %d bound, %d unbound, %d public", bound, unbound, public)
	}
	if again := newKafkaNet(path); len(again.ips) != 1 {
		t.Errorf("after a restart: %v", again.ips)
	}
	if subnetOK := func() bool { _, _, ok := subnetParts(sn); return ok }(); !subnetOK {
		t.Error("subnetParts")
	}
}
