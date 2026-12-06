package compute

import (
	"net/netip"
	"strings"
	"testing"
)

// TestGKENodesIPv6AndPodRange2483: a dual-stack cluster's pod /96 is
// reserved in its subnet, its nodes take their own /96s, are dual-stack
// instances, hold their IPv6 address on vpc0, route another cluster's IPv6
// pod ranges and are trusted by the relay from their IPv6 addresses and
// pod ranges.
func TestGKENodesIPv6AndPodRange2483(t *testing.T) {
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
	call("POST", "global/networks", obj{"name": "vpc", "autoCreateSubnetworks": false, "enableUlaInternalIpv6": true})
	call("POST", "regions/us-central1/subnetworks", obj{"name": "sub", "network": nw, "ipCidrRange": "10.0.0.0/24",
		"stackType": "IPV4_IPV6", "ipv6AccessType": "INTERNAL"})
	s.mu.Lock()
	base := netip.MustParsePrefix(str(s.res[sub], "ipv6CidrRange"))
	s.mu.Unlock()

	const c1, c2 = "projects/proj/locations/us-central1-a/clusters/one", "projects/proj/locations/us-central1-a/clusters/two"
	p1, err := s.ReservePodIPv6Range(c1, sub)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := s.ReservePodIPv6Range(c1, sub); again != p1 {
		t.Errorf("second reservation %s, want %s again", again, p1)
	}
	pp := netip.MustParsePrefix(p1)
	if pp.Bits() != 96 || !base.Contains(pp.Addr()) {
		t.Fatalf("pod range %s is not a /96 of %s", p1, base)
	}
	p2, _ := s.ReservePodIPv6Range(c2, sub)
	if p2 == p1 {
		t.Fatalf("two clusters share %s", p1)
	}
	// A later address of the subnet overlaps neither.
	call("POST", "regions/us-central1/addresses", obj{"name": "a6", "subnetwork": sub, "ipVersion": "IPV6", "addressType": "INTERNAL"})
	got := call("GET", "regions/us-central1/addresses/a6", nil)
	for _, p := range []string{p1, p2} {
		if netip.MustParsePrefix(p).Contains(netip.MustParseAddr(str(got, "address"))) {
			t.Errorf("address %s overlaps the pod range %s", str(got, "address"), p)
		}
	}

	pod1 := netip.PrefixFrom(pp.Addr(), 112).String()
	pod2 := netip.PrefixFrom(netip.MustParsePrefix(p2).Addr(), 112).String()
	states := s.SetGKENodes([]GKENode{
		{Name: "n1", Project: "proj", Zone: "us-central1-a", Network: nw, Subnetwork: sub, Cluster: c1, Pool: "p",
			Underlay: "172.18.0.5", PodRange: "10.4.1.0/24", ClusterPodRange: "10.4.0.0/14", PodRange6: pod1},
		{Name: "n2", Project: "proj", Zone: "us-central1-a", Network: nw, Subnetwork: sub, Cluster: c2, Pool: "p",
			Underlay: "172.18.0.6", PodRange: "10.8.1.0/24", ClusterPodRange: "10.8.0.0/14", PodRange6: pod2},
		{Name: "v4", Project: "proj", Zone: "us-central1-a", Network: nw, Subnetwork: sub, Cluster: "projects/proj/locations/us-central1-a/clusters/v4", Pool: "p",
			Underlay: "172.18.0.7", PodRange: "10.12.1.0/24", ClusterPodRange: "10.12.0.0/14"}})
	if len(states) != 3 || states[0].IP6 == "" || states[1].IP6 == "" || states[2].IP6 != "" {
		t.Fatalf("states %+v: want IPv6 on the dual-stack clusters' nodes only", states)
	}
	seen := map[string]bool{p1: true, p2: true, str(got, "address") + "/96": true}
	for _, st := range states[:2] {
		q := netip.PrefixFrom(netip.MustParseAddr(st.IP6), 96).String()
		if seen[q] || !base.Contains(netip.MustParseAddr(st.IP6)) {
			t.Errorf("node %s's /96 %s overlaps another or is outside %s", st.Name, q, base)
		}
		seen[q] = true
	}
	inst := call("GET", "zones/us-central1-a/instances/n1", nil)
	nic := listOf(inst["networkInterfaces"])[0].(map[string]any)
	if str(nic, "stackType") != "IPV4_IPV6" || str(nic, "ipv6Address") != states[0].IP6 {
		t.Errorf("n1's interface %v, want IPV4_IPV6 at %s", nic, states[0].IP6)
	}
	conf, ok := s.GKENodeConfig("n2", "proj", "us-central1-a")
	if !ok {
		t.Fatal("no configuration for n2")
	}
	for _, want := range []string{"addr6 " + states[1].IP6 + "\n", "route6 " + base.String() + "\n", "routevia6 " + pod1 + " " + states[0].IP6 + "\n"} {
		if !strings.Contains(conf, want) {
			t.Errorf("n2's configuration lacks %q:\n%s", want, conf)
		}
	}
	if strings.Contains(conf, "routevia6 "+pod2) {
		t.Errorf("n2 routes its own cluster's pods over vpc0:\n%s", conf)
	}
	if c, _ := s.GKENodeConfig("v4", "proj", "us-central1-a"); strings.Contains(c, "addr6") || strings.Contains(c, "routevia6") {
		t.Errorf("an IPv4 cluster's node has IPv6:\n%s", c)
	}
	s.mu.Lock()
	n1 := s.gkeNodes["projects/proj/zones/us-central1-a/instances/n1"]
	n1.token = "tok"
	for src, want := range map[string]bool{states[0].IP6: true, pp.Addr().Next().String(): true, states[1].IP6: false} {
		_, _, err := s.gkeNodeRelayIdentityLocked("tok", netip.MustParseAddr(src))
		if (err == nil) != want {
			t.Errorf("relay source %s: err %v, want trusted %v", src, err, want)
		}
	}
	used := s.usedV6Locked()
	s.mu.Unlock()
	if !used[pp.Addr().String()] || !used[states[0].IP6] {
		t.Errorf("used /96s %v lack the pod range or the node", used)
	}
	s.ReleasePodIPv6Range(c1)
	s.SetGKENodes(nil)
	s.mu.Lock()
	freed := !s.usedV6Locked()[pp.Addr().String()]
	s.mu.Unlock()
	if !freed {
		t.Errorf("the deleted cluster's pod range %s is still used", p1)
	}
}
