package main

import (
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// TestGKENodesKeptAcrossAFailedListing2495: a running cluster whose
// listing fails keeps its nodes and control plane of its last listing, so
// the compute API keeps their addresses; a listing that succeeds replaces
// them, and a cluster no longer running is forgotten.
func TestGKENodesKeptAcrossAFailedListing2495(t *testing.T) {
	e := &gkeVPCNodes{}
	running := map[string]bool{"c1": true, "c2": true}
	m := compute.GKEMaster{}
	first := gkeListed{nodes: []compute.GKENode{{Name: "k1-p-1", Cluster: "c1", PodRange: "10.4.1.0/24", PodRange6: "2600:1900:4000:1:0:5:1:0/112"}}, master: &m}
	if got := e.listedOrKept("c1", first, true, running); len(got.nodes) != 1 {
		t.Fatalf("listed %+v", got)
	}
	got := e.listedOrKept("c1", gkeListed{}, false, running)
	if len(got.nodes) != 1 || got.nodes[0].Name != "k1-p-1" || got.nodes[0].PodRange != "10.4.1.0/24" || got.nodes[0].PodRange6 == "" || got.master == nil {
		t.Errorf("after a failed listing %+v, want the last listing's node and control plane", got)
	}
	// A cluster never listed has nothing to keep.
	if got := e.listedOrKept("c2", gkeListed{}, false, running); len(got.nodes) != 0 {
		t.Errorf("cluster never listed kept %+v", got)
	}
	// A successful listing without the node drops it.
	if got := e.listedOrKept("c1", gkeListed{}, true, running); len(got.nodes) != 0 {
		t.Errorf("node removed but kept: %+v", got)
	}
	e.listedOrKept("c1", first, true, running)
	// c1 deleted: forgotten.
	e.listedOrKept("c2", gkeListed{}, true, map[string]bool{"c2": true})
	if _, ok := e.listed["c1"]; ok {
		t.Errorf("deleted cluster's nodes kept")
	}
}
