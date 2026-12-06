package compute

import (
	"strings"
	"testing"
)

// TestGKEPodRangeAndMasquerade2444 (#2444): a cluster's GKE-managed pod
// range is added to its subnet as a secondary range (once, refused when
// it overlaps the subnet's ranges), changes the fingerprint, is taken
// for later subnets, and is removed again; a node with its cluster's
// ip-masq-agent destinations (MasqCustom) carries those rather than the
// defaults, an empty list carrying none.
func TestGKEPodRangeAndMasquerade2444(t *testing.T) {
	s, _ := newTestServer(t, Options{VMs: fakeVMs{}})
	const project, region, zone = "pr-p", "us-central1", "us-central1-a"
	const nw, sub = "projects/pr-p/global/networks/vpc", "projects/pr-p/regions/us-central1/subnetworks/sub"
	must := func(method, path string, body obj) obj {
		t.Helper()
		out, err := s.Call(method, project, path, nil, body)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return out
	}
	must("POST", "global/networks", obj{"name": "vpc", "autoCreateSubnetworks": false})
	must("POST", "regions/"+region+"/subnetworks", obj{"name": "sub", "network": nw, "ipCidrRange": "10.0.0.0/24",
		"secondaryIpRanges": []any{obj{"rangeName": "svc", "ipCidrRange": "10.30.0.0/20"}}})
	fp := str(must("GET", "regions/"+region+"/subnetworks/sub", nil), "fingerprint")
	if err := s.AddGKEPodRange(sub, "gke-c-pods-0123abcd", "10.40.0.0/14"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddGKEPodRange(sub, "gke-c-pods-0123abcd", "10.40.0.0/14"); err != nil {
		t.Fatalf("again: %v", err)
	}
	for _, bad := range []string{"10.0.0.0/16", "10.30.0.0/16"} {
		if err := s.AddGKEPodRange(sub, "gke-d-pods-0123abcd", bad); err == nil {
			t.Errorf("an overlapping range %s was added", bad)
		}
	}
	if err := s.AddGKEPodRange("projects/pr-p/regions/us-central1/subnetworks/none", "x", "10.50.0.0/16"); err == nil {
		t.Error("a missing subnet was given a range")
	}
	o := must("GET", "regions/"+region+"/subnetworks/sub", nil)
	var got []string
	for _, r := range secondaries(o) {
		got = append(got, str(r, "rangeName")+"="+str(r, "ipCidrRange"))
	}
	if strings.Join(got, " ") != "svc=10.30.0.0/20 gke-c-pods-0123abcd=10.40.0.0/14" || str(o, "fingerprint") == fp {
		t.Errorf("the subnet: %v (fingerprint %s, was %s)", got, str(o, "fingerprint"), fp)
	}
	// Another subnet cannot take the pods' range.
	if _, err := s.Call("POST", project, "regions/"+region+"/subnetworks", nil, obj{"name": "other", "network": nw, "ipCidrRange": "10.41.0.0/24"}); err == nil {
		t.Error("a subnet in the pods' range was made")
	}

	// The node's non-masquerade destinations.
	node := GKENode{Name: "node-1", Project: project, Zone: zone, Network: nw, Subnetwork: sub,
		Cluster: "projects/pr-p/locations/us-central1-a/clusters/c", Pool: "default-pool", Underlay: "172.18.0.5",
		PodRange: "10.40.1.0/24", ClusterPodRange: "10.40.0.0/14"}
	nonmasq := func() []string {
		t.Helper()
		conf, ok := s.GKENodeConfig("node-1", project, zone)
		if !ok {
			t.Fatal("no node configuration")
		}
		var out []string
		for _, l := range strings.Split(conf, "\n") {
			if strings.HasPrefix(l, "nonmasq ") {
				out = append(out, strings.TrimPrefix(l, "nonmasq "))
			}
		}
		return out
	}
	s.SetGKENodes([]GKENode{node})
	if got := nonmasq(); strings.Join(got, ",") != strings.Join(GKENonMasqueradeCIDRs, ",") {
		t.Errorf("the defaults: %v", got)
	}
	node.MasqCustom, node.NonMasquerade = true, []string{"10.40.0.0/14", "169.254.0.0/16"}
	s.SetGKENodes([]GKENode{node})
	if got := nonmasq(); strings.Join(got, ",") != "10.40.0.0/14,169.254.0.0/16" {
		t.Errorf("the ConfigMap's: %v", got)
	}
	node.NonMasquerade = nil
	s.SetGKENodes([]GKENode{node})
	if got := nonmasq(); len(got) != 0 {
		t.Errorf("an empty list with masqLinkLocal: %v", got)
	}

	if err := s.RemoveGKEPodRange(sub, "gke-c-pods-0123abcd"); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveGKEPodRange(sub, "gke-c-pods-0123abcd"); err != nil {
		t.Fatalf("again: %v", err)
	}
	if l := secondaries(must("GET", "regions/"+region+"/subnetworks/sub", nil)); len(l) != 1 || str(l[0], "rangeName") != "svc" {
		t.Errorf("after the removal: %v", l)
	}
}
