package compute

import (
	"strings"
	"testing"
)

// TestGKENodeAdditionalPodRanges2665: a node of a pool with a range of its
// own (discontiguous multi-Pod CIDR) keeps its pods' addresses to every
// pod range of its cluster (a podrange line each, which the node agent
// leaves unmasqueraded), its firewall matches them all as the cluster's
// pods, and the cluster's -all rule's sources hold them all.
func TestGKENodeAdditionalPodRanges2665(t *testing.T) {
	s, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	const project, zone = "mp-p", "us-central1-a"
	const nw, sub = "projects/mp-p/global/networks/vpc", "projects/mp-p/regions/us-central1/subnetworks/sub"
	for _, c := range []struct {
		path string
		body obj
	}{
		{"global/networks", obj{"name": "vpc", "autoCreateSubnetworks": false}},
		{"regions/us-central1/subnetworks", obj{"name": "sub", "network": nw, "ipCidrRange": "10.0.0.0/24",
			"secondaryIpRanges": []any{obj{"rangeName": "pods", "ipCidrRange": "10.40.0.0/20"}, obj{"rangeName": "more", "ipCidrRange": "10.50.0.0/22"}}}},
	} {
		if _, err := s.Call("POST", project, c.path, nil, c.body); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.SetGKEClusterFirewalls(GKEClusterFirewalls{Network: nw, Subnetwork: sub, Prefix: "gke-c-1234", NodeTag: "gke-c-1234-node",
		PodRange: "10.40.0.0/20"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetGKEClusterFirewalls(GKEClusterFirewalls{Network: nw, Subnetwork: sub, Prefix: "gke-c-1234", NodeTag: "gke-c-1234-node",
		PodRange: "10.40.0.0/20", ExtraPodRanges: []string{"10.50.0.0/22"}}); err != nil {
		t.Fatal(err)
	}
	all, err := s.Call("GET", project, "global/firewalls/gke-c-1234-all", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(strings.Join(strs(all, "sourceRanges"), " ")); got != "10.40.0.0/20 10.50.0.0/22" {
		t.Errorf("-all sources %q", got)
	}
	states := s.SetGKENodes([]GKENode{{Name: "node-1", Project: project, Zone: zone, Network: nw, Subnetwork: sub,
		Cluster: "projects/mp-p/locations/us-central1-a/clusters/c", Pool: "more-pool", Underlay: "172.18.0.5",
		PodRange: "10.50.0.0/24", ClusterPodRange: "10.40.0.0/20", ExtraPodRanges: []string{"10.50.0.0/22"}}})
	if len(states) != 1 {
		t.Fatalf("nodes: %+v", states)
	}
	conf, ok := s.GKENodeConfig("node-1", project, zone)
	if !ok {
		t.Fatal("no node configuration")
	}
	for _, want := range []string{"podrange 10.40.0.0/20\npodrange 10.50.0.0/22\n",
		`ip saddr { 10.40.0.0/20, 10.50.0.0/22 } ip daddr 10.50.0.0/24 jump vpc-ingress`,
		`ip saddr 10.50.0.0/24 ip daddr { 10.40.0.0/20, 10.50.0.0/22 } jump vpc-egress`} {
		if !strings.Contains(conf, want) {
			t.Errorf("the node's configuration lacks %q:\n%s", want, conf)
		}
	}
}
