package main

import (
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// TestGKENodesOfAndUnderlay (#2365): a cluster's pool nodes with a pod
// range of the cluster's become the compute API's nodes, with their pool's
// tags, service account and secure tags; a node of no known pool, or
// whose pods are outside the cluster's range, does not; the instance's
// nodes' pod ranges become underlay lines.
func TestGKENodesOfAndUnderlay(t *testing.T) {
	nn := gke.NodeNetwork{Kind: "k", Cluster: "projects/p/locations/us-central1-a/clusters/c", Project: "p",
		Network: "projects/p/global/networks/n", Subnetwork: "projects/p/regions/us-central1/subnetworks/s", PodRange: "10.4.0.0/14",
		Pools: map[string]gke.PoolNetwork{"default-pool": {Tags: []string{"t", "gke-c-1234-node"}, ServiceAccount: "sa@p.iam.gserviceaccount.com", SecureTags: []string{"tagValues/9"}}}}
	got := gkeNodesOf(nn, []cluster.NodeNet{
		{Name: "k-a-1", Pool: "default-pool", Zone: "us-central1-a", PodCIDR: "10.4.1.0/24", IP: "172.18.0.3"},
		{Name: "k-b-1", Pool: "other", Zone: "us-central1-a", PodCIDR: "10.4.2.0/24", IP: "172.18.0.4"},
		{Name: "k-a-2", Pool: "default-pool", Zone: "us-central1-a", PodCIDR: "10.244.1.0/24", IP: "172.18.0.5"},
	})
	if len(got) != 1 || got[0].Name != "k-a-1" || got[0].Underlay != "172.18.0.3" || got[0].PodRange != "10.4.1.0/24" ||
		got[0].Tags[1] != "gke-c-1234-node" || got[0].SecureTags[0] != "tagValues/9" || got[0].Subnetwork != nn.Subnetwork {
		t.Errorf("nodes %+v", got)
	}
	if u := underlayLines("10.244.0.0/24 172.18.0.2\n 172.18.0.9\nbad x\n"); u != "underlay 10.244.0.0/24 172.18.0.2\n" {
		t.Errorf("underlay %q", u)
	}
}
