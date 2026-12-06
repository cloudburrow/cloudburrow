package compute

import (
	"path/filepath"
	"testing"
)

// TestGKELegacyDualStackNodeKeepsItsIPv6Address2495: a dual-stack node
// with no /96 reserved (a cluster made before #2485, whose pods keep
// kind's /112s of the cluster's /96) has the /96 it is given reserved
// for it: the same address after a restart and after a listing it
// missed, no other node's, and free again once it is removed.
func TestGKELegacyDualStackNodeKeepsItsIPv6Address2495(t *testing.T) {
	opts := fpTestOptions()
	opts.VMs = fakeVMs{}
	opts.State = filepath.Join(t.TempDir(), "compute.json")
	s, _ := newTestServer(t, opts)
	const nw, sub = "projects/proj/global/networks/vpc", "projects/proj/regions/us-central1/subnetworks/sub"
	for _, c := range []struct {
		path string
		body obj
	}{{"global/networks", obj{"name": "vpc", "autoCreateSubnetworks": false, "enableUlaInternalIpv6": true}},
		{"regions/us-central1/subnetworks", obj{"name": "sub", "network": nw, "ipCidrRange": "10.0.0.0/24", "stackType": "IPV4_IPV6", "ipv6AccessType": "INTERNAL"}}} {
		if _, err := s.Call("POST", "proj", c.path, nil, c.body); err != nil {
			t.Fatal(err)
		}
	}
	const cl = "projects/proj/locations/us-central1-a/clusters/old"
	p96, err := s.ReservePodIPv6Range(cl, sub)
	if err != nil {
		t.Fatal(err)
	}
	// kind's /112s of the cluster's /96, as before #2485.
	node := func(name, r112 string) GKENode {
		return GKENode{Name: name, Project: "proj", Zone: "us-central1-a", Network: nw, Subnetwork: sub, Cluster: cl, Pool: "p",
			Underlay: "172.18.0.9", PodRange: "10.4.1.0/24", ClusterPodRange: "10.4.0.0/14", PodRange6: r112}
	}
	base := p96[:len(p96)-len("/96")]
	a := node("old-p-1", base+"1:0/112")
	st := s.SetGKENodes([]GKENode{a})
	if len(st) != 1 || st[0].IP6 == "" {
		t.Fatalf("legacy node %+v has no IPv6 address", st)
	}
	addr := st[0].IP6
	if r, ok := s.gkeNodeV6["old-p-1"]; !ok || r != [2]string{cl, addr} {
		t.Fatalf("legacy node's /96 not reserved: %v", s.gkeNodeV6)
	}
	// Missed by one listing, then back: the same address.
	s.SetGKENodes(nil)
	if st = s.SetGKENodes([]GKENode{a}); st[0].IP6 != addr {
		t.Errorf("back after a missed listing at %s, want %s", st[0].IP6, addr)
	}
	// After a restart: the same, and no new node takes it.
	s2, _ := newTestServer(t, opts)
	b := node("old-p-2", base+"2:0/112")
	st = s2.SetGKENodes([]GKENode{b, a})
	byName := map[string]string{}
	for _, n := range st {
		byName[n.Name] = n.IP6
	}
	if byName["old-p-1"] != addr || byName["old-p-2"] == addr || byName["old-p-2"] == "" {
		t.Errorf("after a restart %v, want old-p-1 at %s and old-p-2 elsewhere", byName, addr)
	}
	// Removed: free again.
	s2.ReleaseNodeIPv6Range("old-p-1")
	if _, ok := s2.gkeNodeV6["old-p-1"]; ok {
		t.Errorf("removed node's /96 still reserved")
	}
	s2.ReleasePodIPv6Range(cl)
	if len(s2.gkeNodeV6) != 0 {
		t.Errorf("deleted cluster's nodes' /96s still reserved: %v", s2.gkeNodeV6)
	}
}
