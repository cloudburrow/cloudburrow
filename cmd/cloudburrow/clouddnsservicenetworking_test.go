package main

import (
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

func TestServiceNetworkingZones2487(t *testing.T) {
	got := serviceNetworkingZones([]compute.SNDNS{{Consumer: "projects/p/global/networks/n", ConsumerProject: "p",
		Producer: "projects/9/global/networks/servicenetworking", ProducerProject: "x-tp",
		Peered: [][2]string{{"corp", "corp.example."}},
		Zones:  []compute.SNZone{{Name: "z", Suffix: "svc.example.", Records: []compute.SNRecord{{Domain: "db.svc.example.", Type: "A", TTL: 5, Data: []string{"10.0.0.1"}}}}}}})
	if len(got) != 3 {
		t.Fatalf("got %d zones; want 3: %+v", len(got), got)
	}
	if z := got[0]; z.DNSName != "corp.example." || z.Networks[0] != "projects/9/global/networks/servicenetworking" || z.Peer != "projects/p/global/networks/n" {
		t.Errorf("peered DNS domain zone %+v; want a peering zone of the producer network targeting the consumer's", z)
	}
	if z := got[1]; z.Project != "x-tp" || z.Peer != "" || len(z.Records) != 1 || z.Records[0].Data[0] != "10.0.0.1" {
		t.Errorf("producer private zone %+v", z)
	}
	if z := got[2]; z.Project != "p" || z.Networks[0] != "projects/p/global/networks/n" || z.Peer != "projects/9/global/networks/servicenetworking" {
		t.Errorf("consumer peering zone %+v", z)
	}
}

func TestProducerPodNetworks2487(t *testing.T) {
	js := `{"items":[{"metadata":{"labels":{"app":"sqlinst-a"}},"status":{"phase":"Running","podIP":"10.244.0.5"}},
{"metadata":{"labels":{"app":"sqlinst-b"}},"status":{"phase":"Pending","podIP":"10.244.0.6"}},
{"metadata":{"labels":{"app":"other"}},"status":{"phase":"Running","podIP":"10.244.0.7"}}]}`
	got := producerPodNetworks(js, map[string]string{"sqlinst-a": "prod-a", "sqlinst-b": "prod-b"})
	if len(got) != 1 || got["10.244.0.5"] != "prod-a" {
		t.Errorf("got %v; want only the running pod of sqlinst-a", got)
	}
}
