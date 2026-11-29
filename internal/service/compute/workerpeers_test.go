package compute

import (
	"context"
	"reflect"
	"testing"
	"time"
)

// portsLB is fakeLB whose instances' guests listen on ports.
type portsLB struct {
	*fakeLB
	ports []int
}

func (p portsLB) InstancePorts(context.Context, VMSpec) ([]int, error) { return p.ports, nil }

// TestNetworkPeers (#2266): a Dataflow worker on a network reaches the
// running VMs on it, at their internal IPs, on each listening port the
// network's firewall rules let the worker in to: by the worker's subnet
// address (default-allow-internal's 10.128.0.0/9), by its network tag
// dataflow, and not on a port a rule denies or none allows.
func TestNetworkPeers(t *testing.T) {
	f := &fakeLB{vms: map[string]string{}}
	f.vms["kafka-1"] = named(t, "kafka-1").Listener.Addr().String()
	lb := portsLB{fakeLB: f, ports: []int{22, 80, 9300}}
	s, err := New(Options{VMs: fakeVMs{}, LB: lb})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Stop(context.Background()) })
	z := "zones/us-central1-a/"
	lbCall(t, s, "POST", "global/networks", obj{"name": "kafkanet", "autoCreateSubnetworks": false})
	lbCall(t, s, "POST", "regions/us-central1/subnetworks", obj{"name": "kafkasub", "network": "global/networks/kafkanet", "ipCidrRange": "10.20.0.0/24"})
	for _, vm := range []struct{ name, net string }{{"kafka-1", "global/networks/default"}, {"other-1", "global/networks/kafkanet"}} {
		nic := obj{"network": vm.net}
		if vm.net != "global/networks/default" {
			nic["subnetwork"] = "regions/us-central1/subnetworks/kafkasub"
		}
		lbCall(t, s, "POST", z+"instances", obj{"name": vm.name, "machineType": z + "machineTypes/e2-small",
			"disks":             []any{obj{"boot": true, "initializeParams": obj{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
			"networkInterfaces": []any{nic}})
	}
	def := "projects/p/global/networks/default"
	peers := s.NetworkPeers(def)
	if len(peers) != 1 || peers[0].Instance != "projects/p/zones/us-central1-a/instances/kafka-1" || peers[0].IP == "" ||
		peers[0].FQDN != "kafka-1.us-central1-a.c.p.internal" {
		t.Fatalf("NetworkPeers(default) = %+v", peers)
	}
	if got := s.NetworkPeers("projects/p/global/networks/kafkanet"); len(got) != 1 || got[0].FQDN != "other-1.us-central1-a.c.p.internal" {
		t.Fatalf("NetworkPeers(kafkanet) = %+v", got)
	}
	src := s.WorkerSource(def, "", "us-central1")
	if src != "10.128.15.253" {
		t.Fatalf("WorkerSource(default, us-central1) = %q, want 10.128.15.253, the last usable of 10.128.0.0/20", src)
	}
	if got := s.WorkerSource("projects/p/global/networks/kafkanet", "projects/p/regions/us-central1/subnetworks/kafkasub", "us-central1"); got != "10.20.0.253" {
		t.Fatalf("WorkerSource(kafkasub) = %q", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// default-allow-internal lets every port in from 10.128.0.0/9.
	if got, err := s.PeerPorts(ctx, peers[0], src, DataflowWorkerTag); err != nil || !reflect.DeepEqual(got, []int{22, 80, 9300}) {
		t.Fatalf("PeerPorts = %v, %v", got, err)
	}
	// A higher-priority deny of 9300 for the tag dataflow.
	lbCall(t, s, "POST", "global/firewalls", obj{"name": "deny-dataflow-9300", "network": "global/networks/default", "priority": 100,
		"sourceTags": []any{"dataflow"}, "denied": []any{obj{"IPProtocol": "tcp", "ports": []any{"9300"}}}})
	if got, _ := s.PeerPorts(ctx, peers[0], src, DataflowWorkerTag); !reflect.DeepEqual(got, []int{22, 80}) {
		t.Fatalf("PeerPorts after the deny = %v", got)
	}
	// A worker from outside default-allow-internal's range reaches only
	// SSH (default-allow-ssh) and what a rule for its tag allows.
	if got, _ := s.PeerPorts(ctx, peers[0], "192.168.5.5", "other-tag"); !reflect.DeepEqual(got, []int{22}) {
		t.Fatalf("PeerPorts from 192.168.5.5 = %v", got)
	}
	lbCall(t, s, "POST", "global/firewalls", obj{"name": "allow-dataflow-http", "network": "global/networks/default",
		"sourceTags": []any{"dataflow"}, "allowed": []any{obj{"IPProtocol": "tcp", "ports": []any{"80"}}}})
	if got, _ := s.PeerPorts(ctx, peers[0], "192.168.5.5", DataflowWorkerTag); !reflect.DeepEqual(got, []int{22, 80}) {
		t.Fatalf("PeerPorts by the tag = %v", got)
	}
	addr, err := s.PeerAddr(ctx, peers[0], 80)
	if err != nil || addr != f.vms["kafka-1"] {
		t.Fatalf("PeerAddr = %q, %v; want %s", addr, err, f.vms["kafka-1"])
	}
	// A stopped instance is no peer.
	lbCall(t, s, "POST", z+"instances/kafka-1/stop", nil)
	if got := s.NetworkPeers(def); len(got) != 0 {
		t.Fatalf("NetworkPeers after stop = %+v", got)
	}
}
