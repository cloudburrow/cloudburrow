package compute

import (
	"net/netip"
	"path/filepath"
	"testing"
)

// TestGKENodeIPv6RangesAndAddresses2485: a dual-stack cluster's node takes
// its own /96 (ReserveNodeIPv6Range), which its address is of and which
// is kept in the state file with the cluster's pod /96 across a restart;
// a node back in the listing after another cluster's new node keeps no
// address of that node's (#2486).
func TestGKENodeIPv6RangesAndAddresses2485(t *testing.T) {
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
	const c1, c2 = "projects/proj/locations/us-central1-a/clusters/one", "projects/proj/locations/us-central1-a/clusters/two"
	p1, err := s.ReservePodIPv6Range(c1, sub)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReservePodIPv6Range(c2, sub); err != nil {
		t.Fatal(err)
	}
	n1, err := s.ReserveNodeIPv6Range(c1, "one-p-1")
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := s.ReserveNodeIPv6Range(c1, "one-p-1"); again != n1 {
		t.Errorf("second reservation %s, want %s", again, n1)
	}
	n2, _ := s.ReserveNodeIPv6Range(c2, "two-p-1")
	if n1 == p1 || n2 == n1 {
		t.Fatalf("node ranges %s %s, pod range %s", n1, n2, p1)
	}
	// Kept across a restart: a new server of the same state file hands
	// out neither again.
	s2, _ := newTestServer(t, opts)
	other, err := s2.ReserveNodeIPv6Range(c1, "one-p-2")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{p1, n1, n2} {
		if other == p {
			t.Errorf("after a restart, %s was handed out again", p)
		}
	}
	if again, _ := s2.ReserveNodeIPv6Range(c1, "one-p-1"); again != n1 {
		t.Errorf("after a restart, node one-p-1's range %s, want %s", again, n1)
	}
	// Each node's address is its own /96's, its pods' /112 of it.
	pod112 := func(r string) string {
		a := netip.MustParsePrefix(r).Addr().As16()
		a[13] = 1
		return netip.PrefixFrom(netip.AddrFrom16(a), 112).String()
	}
	node := func(name, cluster, r string) GKENode {
		return GKENode{Name: name, Project: "proj", Zone: "us-central1-a", Network: nw, Subnetwork: sub, Cluster: cluster, Pool: "p",
			Underlay: "172.18.0.9", PodRange: "10.4.1.0/24", ClusterPodRange: "10.4.0.0/14", PodRange6: pod112(r)}
	}
	a, b := node("one-p-1", c1, n1), node("two-p-1", c2, n2)
	st := s2.SetGKENodes([]GKENode{a})
	if len(st) != 1 || st[0].IP6 != netip.MustParsePrefix(n1).Addr().String() {
		t.Fatalf("node one-p-1 %+v, want the address of %s", st, n1)
	}
	// a missing from one listing, b new; then a back, listed first.
	s2.SetGKENodes([]GKENode{b})
	st = s2.SetGKENodes([]GKENode{a, b})
	if len(st) != 2 || st[0].IP == st[1].IP {
		t.Fatalf("nodes %+v share an address", st)
	}
	s2.ReleasePodIPv6Range(c1)
	if again, _ := s2.ReserveNodeIPv6Range(c2, "two-p-1"); again != n2 {
		t.Errorf("cluster two's node range %s, want %s", again, n2)
	}
}
