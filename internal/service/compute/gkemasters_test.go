package compute

import (
	"fmt"
	"strings"
	"testing"
)

// TestGKEMastersOnTheNetwork (#2365, round 3): a peering cluster's control
// plane gives its network GKE's peering and its /28 on-link, answers on
// its private endpoint (443 to the API server) only to the network's
// region, or with authorized networks enforced to the cluster's ranges
// and the authorized blocks, and gates the public endpoint from this
// machine; the nodes reach each other at their network addresses; an
// Autopilot node carries its control plane's endpoint and chains; the
// peering goes with the cluster.
func TestGKEMastersOnTheNetwork(t *testing.T) {
	opts := fpTestOptions()
	opts.VMs = fakeVMs{}
	s, _ := newTestServer(t, opts)
	const nw, sub = "projects/proj/global/networks/vpc", "projects/proj/regions/us-central1/subnetworks/sub"
	call := func(method, path string, body obj) obj {
		t.Helper()
		out, err := s.Call(method, "proj", path, nil, body)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return out
	}
	call("POST", "global/networks", obj{"name": "vpc", "autoCreateSubnetworks": false})
	call("POST", "regions/us-central1/subnetworks", obj{"name": "sub", "network": nw, "ipCidrRange": "10.0.0.0/24"})
	call("POST", "regions/europe-west1/subnetworks", obj{"name": "eu", "network": nw, "ipCidrRange": "10.9.0.0/24"})
	const cluster = "projects/proj/locations/us-central1-a/clusters/c"
	node := GKENode{Name: "node-1", Project: "proj", Zone: "us-central1-a", Network: nw, Subnetwork: sub, Cluster: cluster,
		Pool: "default-pool", Underlay: "172.18.0.5", PodRange: "10.4.1.0/24", ClusterPodRange: "10.4.0.0/14"}
	other := node
	other.Name, other.Underlay, other.PodRange = "node-2", "172.18.0.6", "10.4.2.0/24"
	s.SetGKENodes([]GKENode{node, other})
	m := GKEMaster{Cluster: cluster, Project: "proj", Network: nw, Subnetwork: sub, Container: "k-control-plane", Underlay: "172.18.0.4",
		HostGateway: "172.18.0.1", IP: "172.16.0.34", Range: "172.16.0.32/28", Peering: "gke-n1234abcd-ef01-peer", Region: "us-central1",
		ClusterRanges: []string{"10.0.0.0/24", "10.4.0.0/14"}, PublicHost: false}
	s.SetGKEMasters([]GKEMaster{m})

	n := call("GET", "global/networks/vpc", nil)
	ps := sliceOf(n["peerings"])
	if len(ps) != 1 || str(objOf(ps[0]), "name") != m.Peering || str(objOf(ps[0]), "state") != "ACTIVE" ||
		!strings.Contains(str(objOf(ps[0]), "network"), "/global/networks/gke-n1234abcd-net") {
		t.Fatalf("peerings %v", n["peerings"])
	}
	if strings.Contains(fmt.Sprint(n), gkePeeringMark) {
		t.Errorf("the peering's mark is shown: %v", n)
	}

	conf, ok := s.GKEMasterConfig(cluster)
	if !ok {
		t.Fatal("no control plane configuration")
	}
	for _, want := range []string{
		"addr 172.16.0.34\n",
		"peer 10.0.0.", // the nodes
		`iifname "vpc0" ip daddr 172.16.0.34 tcp dport 443 redirect to :6443`,
		`ip saddr { 10.0.0.0/24, 10.4.0.0/14 } tcp dport 6443 ct original proto-dst 443 accept comment "the network's addresses"`,
		`iifname != "vpc0" ip saddr 172.18.0.1 tcp dport 6443 ct original proto-dst { 6443, 6444 } ct state new counter drop`,
		"ip daddr 172.16.0.34 jump gke-master",
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("the control plane's configuration lacks %q:\n%s", want, conf)
		}
	}

	// Global access, then authorized networks enforced.
	m.GlobalAccess = true
	s.SetGKEMasters([]GKEMaster{m})
	if conf, _ := s.GKEMasterConfig(cluster); !strings.Contains(conf, "ip saddr { 10.0.0.0/24, 10.4.0.0/14, 10.9.0.0/24 } tcp dport 6443") {
		t.Errorf("global access leaves out the other region:\n%s", conf)
	}
	m.Enforce, m.Authorized = true, []string{"10.9.0.0/25"}
	s.SetGKEMasters([]GKEMaster{m})
	conf, _ = s.GKEMasterConfig(cluster)
	for _, want := range []string{
		`ip saddr { 10.0.0.0/24, 10.4.0.0/14 } tcp dport 6443 ct original proto-dst 443 accept comment "the cluster's ranges"`,
		`ip saddr { 10.9.0.0/25 } tcp dport 6443 ct original proto-dst 443 accept comment "authorized networks"`,
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("enforced: lacks %q:\n%s", want, conf)
		}
	}

	// The nodes: the /28 on-link, the control plane a peer, the other
	// node at its network address.
	nc, _ := s.GKENodeConfig("node-1", "proj", "us-central1-a")
	n2 := s.gkeNodeNamedLocked(cluster, "node-2")
	for _, want := range []string{
		"route 172.16.0.32/28\n",
		"peer 172.16.0.34 " + macOf("172.16.0.34") + " 172.18.0.4\n",
		"ip daddr 172.18.0.6 dnat ip to " + n2.IP,
		`oifname "vpc0" ip saddr 172.18.0.5 snat ip to `,
	} {
		if !strings.Contains(nc, want) {
			t.Errorf("node-1's configuration lacks %q:\n%s", want, nc)
		}
	}
	// Gone with the cluster.
	s.SetGKEMasters(nil)
	if n := call("GET", "global/networks/vpc", nil); n["peerings"] != nil {
		t.Errorf("the peering outlived its cluster: %v", n["peerings"])
	}
	if _, ok := s.GKEMasterConfig(cluster); ok {
		t.Error("a configuration for a cluster no longer listed")
	}

	// Autopilot: the node's container is the control plane's.
	auto := GKEMaster{Cluster: cluster, Project: "proj", Network: nw, Subnetwork: sub, Container: "k-control-plane", Underlay: "172.18.0.5",
		IP: "10.0.0.200", Region: "us-central1", ClusterRanges: []string{"10.0.0.0/24"}, PublicHost: true, Node: "node-1"}
	s.SetGKEMasters([]GKEMaster{auto})
	if _, ok := s.GKEMasterConfig(cluster); ok {
		t.Error("an Autopilot control plane has a configuration of its own")
	}
	nc, _ = s.GKENodeConfig("node-1", "proj", "us-central1-a")
	n1 := s.gkeNodeNamedLocked(cluster, "node-1")
	for _, want := range []string{"extraaddr 10.0.0.200\n", "chain gke-master {", "ip daddr 10.0.0.200 jump gke-master"} {
		if !strings.Contains(nc, want) {
			t.Errorf("the Autopilot node's configuration lacks %q:\n%s", want, nc)
		}
	}
	if strings.Contains(nc, "peer 10.0.0.200 ") || strings.Contains(nc, "ct original proto-dst { 6443, 6444 }") {
		t.Errorf("the Autopilot node peers with itself or gates a public endpoint it may reach:\n%s", nc)
	}
	nc2, _ := s.GKENodeConfig("node-2", "proj", "us-central1-a")
	if want := "peer 10.0.0.200 " + macOf(n1.IP) + " 172.18.0.5\n"; !strings.Contains(nc2, want) {
		t.Errorf("node-2 lacks %q:\n%s", want, nc2)
	}
}

// TestControlPlaneAddressReserved: a Private Service Connect endpoint's
// address is not given to a node or VM, and is the same again.
func TestControlPlaneAddressReserved(t *testing.T) {
	s, _ := newTestServer(t, fpTestOptions())
	const sub = "projects/proj/regions/us-central1/subnetworks/sub"
	if _, err := s.Call("POST", "proj", "global/networks", nil, obj{"name": "vpc", "autoCreateSubnetworks": false}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call("POST", "proj", "regions/us-central1/subnetworks", nil, obj{"name": "sub", "network": "projects/proj/global/networks/vpc", "ipCidrRange": "10.0.0.0/29"}); err != nil {
		t.Fatal(err)
	}
	a, err := s.ReserveControlPlaneAddress("c1", sub)
	if err != nil || a == "" {
		t.Fatalf("reserve: %q %v", a, err)
	}
	if b, _ := s.ReserveControlPlaneAddress("c1", sub); b != a {
		t.Errorf("again: %s, want %s", b, a)
	}
	b, _ := s.ReserveControlPlaneAddress("c2", sub)
	if b == a || b == "" {
		t.Errorf("a second cluster got %q (first %q)", b, a)
	}
	if _, err := s.ReserveControlPlaneAddress("c3", "projects/proj/regions/us-central1/subnetworks/none"); err == nil {
		t.Error("a missing subnetwork gave an address")
	}
}
