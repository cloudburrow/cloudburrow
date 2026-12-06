package main

import (
	"context"
	"net"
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

// TestProducerPodsServers2507: AlloyDB's and Memorystore for Redis's
// servers map to the producer network of their consumer network; a server
// on a network without the connection does not.
func TestProducerPodsServers2507(t *testing.T) {
	js := `{"items":[{"metadata":{"labels":{"app":"alloydb-0123456789ab"}},"status":{"phase":"Running","podIP":"10.244.0.8"}},
{"metadata":{"labels":{"app":"redis-r-01234567"}},"status":{"phase":"Running","podIP":"10.244.0.9"}},
{"metadata":{"labels":{"app":"redis-u-01234567"}},"status":{"phase":"Running","podIP":"10.244.0.10"}}]}`
	p := &producerPods{
		list: func(context.Context) (string, error) { return js, nil },
		servers: func() map[string]string {
			return map[string]string{"alloydb-0123456789ab": "projects/p/global/networks/a", "redis-r-01234567": "projects/p/global/networks/a",
				"redis-u-01234567": "projects/p/global/networks/unconnected"}
		},
		producer: func(network string) (string, bool) {
			return "projects/9/global/networks/servicenetworking", network == "projects/p/global/networks/a"
		},
	}
	got := p.syncLocked(context.Background())
	if len(got) != 2 || got["10.244.0.8"] == "" || got["10.244.0.9"] == "" {
		t.Errorf("got %v; want the AlloyDB and the connected Redis pods only", got)
	}
	if n, ok := p.network(net.ParseIP("10.244.0.9")); !ok || n != "projects/9/global/networks/servicenetworking" {
		t.Errorf("network(10.244.0.9) = %q, %v", n, ok)
	}
	if len(producerServers(nil, nil)) != 0 {
		t.Error("producerServers without any service: want none")
	}
}

// TestProducerPodsFilestore2514: Filestore's PRIVATE_SERVICE_ACCESS NFS
// servers, Docker containers rather than pods, map by their address to
// the producer network of their consumer network, without a pod list and
// beside the pods; one on a network without the connection does not.
func TestProducerPodsFilestore2514(t *testing.T) {
	producer := func(network string) (string, bool) {
		return "projects/9/global/networks/servicenetworking", network == "projects/p/global/networks/a"
	}
	addrs := func() map[string]string {
		return map[string]string{"172.18.200.5": "projects/p/global/networks/a", "172.18.200.6": "projects/p/global/networks/unconnected"}
	}
	p := &producerPods{addrs: addrs, producer: producer}
	if n, ok := p.network(net.ParseIP("172.18.200.5")); !ok || n != "projects/9/global/networks/servicenetworking" {
		t.Errorf("network(172.18.200.5) = %q, %v; want the producer network", n, ok)
	}
	if got := p.syncLocked(context.Background()); len(got) != 1 {
		t.Errorf("without pods: got %v; want the connected server only", got)
	}
	js := `{"items":[{"metadata":{"labels":{"app":"alloydb-0123456789ab"}},"status":{"phase":"Running","podIP":"10.244.0.8"}}]}`
	p = &producerPods{addrs: addrs, producer: producer, list: func(context.Context) (string, error) { return js, nil },
		servers: func() map[string]string {
			return map[string]string{"alloydb-0123456789ab": "projects/p/global/networks/a"}
		}}
	if got := p.syncLocked(context.Background()); len(got) != 2 || got["172.18.200.5"] == "" || got["10.244.0.8"] == "" {
		t.Errorf("beside a pod: got %v; want the server and the pod", got)
	}
	if producerAddrs(nil) != nil {
		t.Error("producerAddrs without Filestore: want none")
	}
}
