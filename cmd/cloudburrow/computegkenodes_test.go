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
	// The control plane is no node of a Standard cluster; an Autopilot
	// cluster's is its node, of the Autopilot pool.
	cp := cluster.NodeNet{Name: "k-control-plane", PodCIDR: "10.4.0.0/24", IP: "172.18.0.2"}
	if got := gkeNodesOf(nn, []cluster.NodeNet{cp}); len(got) != 0 {
		t.Errorf("a Standard cluster's control plane became a node: %+v", got)
	}
	nn.Autopilot, nn.AutopilotPool, nn.AutopilotZone = true, gke.AutopilotPool, "us-central1-b"
	nn.Pools[gke.AutopilotPool] = gke.PoolNetwork{Tags: []string{"gke-c-1234-node"}}
	if got := gkeNodesOf(nn, []cluster.NodeNet{cp}); len(got) != 1 || got[0].Name != "k-control-plane" || got[0].Pool != "default-pool" ||
		got[0].Zone != "us-central1-b" || got[0].Underlay != "172.18.0.2" {
		t.Errorf("an Autopilot cluster's node: %+v", got)
	}
	if u := underlayLines("10.244.0.0/24 172.18.0.2\n 172.18.0.9\nbad x\n"); u != "underlay 10.244.0.0/24 172.18.0.2\n" {
		t.Errorf("underlay %q", u)
	}
}

// TestGKELogConnsReadTheNodesLogSets (#2365): the connections a node's
// log sets hold, in both forms nft -j prints an element, other sets and
// other protocols left out.
func TestGKELogConnsReadTheNodesLogSets(t *testing.T) {
	out := []byte(`{"nftables":[{"metainfo":{"json_schema_version":1}},{"table":{"family":"inet","name":"cloudburrow"}},
{"set":{"family":"inet","name":"fwlog-deny-pods","table":"cloudburrow","type":["ipv4_addr","inet_service","ipv4_addr","inet_service","inet_proto"],
 "elem":[{"elem":{"val":{"concat":["10.4.2.5",40000,"10.4.1.7",9000,"tcp"]},"timeout":5,"expires":3}},{"concat":["10.4.2.5",53,"10.4.1.7",53,"udp"]},
 {"concat":["10.4.2.5",0,"10.4.1.7",0,1]}]}},
{"set":{"family":"inet","name":"other","table":"cloudburrow","elem":[{"concat":["10.0.0.1",1,"10.0.0.2",2,"tcp"]}]}}]}`)
	got := gkeLogConns(out)
	if len(got) != 2 || got[0].rule != "fwlog-deny-pods" || got[0].src.String() != "10.4.2.5:40000" || got[0].dst.String() != "10.4.1.7:9000" ||
		got[0].proto != 6 || got[1].proto != 17 || got[0].key == got[1].key {
		t.Errorf("gkeLogConns = %+v", got)
	}
}
