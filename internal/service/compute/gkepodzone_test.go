package compute

import (
	"context"
	"net"
	"testing"
)

// TestGKEPodZone (#2350, round 7): a pod's address, by its node's pod
// range, and a node's own or underlay address name the node's zone, the
// zone whose zonal Cloud DNS service the pod sees.
func TestGKEPodZone(t *testing.T) {
	s, err := New(Options{VMs: fakeVMs{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Stop(context.Background()) })
	lbCall(t, s, "POST", "global/networks", obj{"name": "vpc", "autoCreateSubnetworks": false})
	lbCall(t, s, "POST", "regions/us-central1/subnetworks", obj{"name": "sub", "network": "global/networks/vpc", "ipCidrRange": "10.0.0.0/24"})
	const cl = "projects/p/locations/us-central1/clusters/c"
	node := GKENode{Name: "gke-c-pool-1", Project: "p", Zone: "us-central1-a", Network: "projects/p/global/networks/vpc",
		Subnetwork: "projects/p/regions/us-central1/subnetworks/sub", Cluster: cl, Pool: "default-pool", Underlay: "172.18.0.5",
		PodRange: "10.4.1.0/24", ClusterPodRange: "10.4.0.0/14", Tags: []string{"gke-c-1234-node"}}
	other := node
	other.Name, other.Zone, other.Underlay, other.PodRange = "gke-c-pool-2", "us-central1-b", "172.18.0.6", "10.4.2.0/24"
	s.SetGKENodes([]GKENode{node, other})
	for ip, want := range map[string]string{"10.4.2.9": "us-central1-b", "10.4.1.200": "us-central1-a", "172.18.0.6": "us-central1-b", "10.9.0.1": ""} {
		if z := s.GKEPodZone(cl, net.ParseIP(ip)); z != want {
			t.Errorf("GKEPodZone(%s) = %q; want %q", ip, z, want)
		}
	}
	if z := s.GKEPodZone("projects/p/locations/us-central1/clusters/other", net.ParseIP("10.4.2.9")); z != "" {
		t.Errorf("another cluster's pod zone %q", z)
	}
}
