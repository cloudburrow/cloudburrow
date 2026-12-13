package compute

import (
	"strings"
	"testing"
)

// TestGKEMasterReachesItsNodesFromItsRange (#2563): a peering cluster's
// control plane opens its connections to its nodes from its /28 over the
// network, so the nodes' firewall decides them: its nodes' Docker
// addresses are sent to their network addresses, its nodes' pods are
// routed through vpc0 (rule 2563, not the main table, where kindnet's
// routes stay), and what leaves through vpc0 leaves from the private
// endpoint. A Private Service Connect cluster's control plane (no /28)
// gets none of it, and neither control plane routes its own cluster's
// pods in the main table.
func TestGKEMasterReachesItsNodesFromItsRange(t *testing.T) {
	opts := fpTestOptions()
	opts.VMs = fakeVMs{}
	s, _ := newTestServer(t, opts)
	const nw, sub = "projects/proj/global/networks/vpc", "projects/proj/regions/us-central1/subnetworks/sub"
	for _, c := range []struct {
		path string
		body obj
	}{
		{"global/networks", obj{"name": "vpc", "autoCreateSubnetworks": false}},
		{"regions/us-central1/subnetworks", obj{"name": "sub", "network": nw, "ipCidrRange": "10.0.0.0/24"}},
	} {
		if _, err := s.Call("POST", "proj", c.path, nil, c.body); err != nil {
			t.Fatal(err)
		}
	}
	const cluster = "projects/proj/locations/us-central1-a/clusters/c"
	node := GKENode{Name: "node-1", Project: "proj", Zone: "us-central1-a", Network: nw, Subnetwork: sub, Cluster: cluster,
		Pool: "default-pool", Underlay: "172.18.0.5", PodRange: "10.4.1.0/24", ClusterPodRange: "10.4.0.0/14"}
	other := node
	other.Name, other.Underlay, other.PodRange = "node-2", "172.18.0.6", "10.4.2.0/24"
	states := s.SetGKENodes([]GKENode{node, other})
	if len(states) != 2 {
		t.Fatalf("nodes %v", states)
	}
	ip := map[string]string{}
	for _, st := range states {
		ip[st.Name] = st.IP
	}
	m := GKEMaster{Cluster: cluster, Project: "proj", Network: nw, Subnetwork: sub, Container: "k-control-plane", Underlay: "172.18.0.4",
		IP: "172.16.0.34", Range: "172.16.0.32/28", Peering: "gke-n1234abcd-ef01-peer", Region: "us-central1", PublicHost: true}
	s.SetGKEMasters([]GKEMaster{m})
	conf, ok := s.GKEMasterConfig(cluster)
	if !ok {
		t.Fatal("no control plane configuration")
	}
	for _, want := range []string{
		"cproute 10.4.1.0/24 " + ip["node-1"] + "\n",
		"cproute 10.4.2.0/24 " + ip["node-2"] + "\n",
		"ip daddr 172.18.0.5 dnat ip to " + ip["node-1"] + " comment",
		"ip daddr 172.18.0.6 dnat ip to " + ip["node-2"] + " comment",
		"type nat hook output priority -101;",
		"type route hook output priority -90;",
		"ct direction original ip daddr { 10.4.1.0/24, 10.4.2.0/24 } meta mark set meta mark | 0x25630000",
		`oifname "vpc0" ip saddr != 172.16.0.34 snat ip to 172.16.0.34`,
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("the control plane's configuration lacks %q:\n%s", want, conf)
		}
	}
	for _, bad := range []string{"routevia 10.4.1.0/24", "routevia 10.4.2.0/24"} {
		if strings.Contains(conf, bad) {
			t.Errorf("the control plane routes its own pods in the main table (%q):\n%s", bad, conf)
		}
	}
	// The nodes' side: GKE's -master rule's range is on-link and the
	// control plane a peer, so the node's ingress rules see it.
	nconf, ok := s.GKENodeConfig("node-1", "proj", "us-central1-a")
	if !ok || !strings.Contains(nconf, "route 172.16.0.32/28\n") || !strings.Contains(nconf, "peer 172.16.0.34 ") {
		t.Errorf("the node does not reach its control plane's range on the network:\n%s", nconf)
	}

	// A Private Service Connect control plane: no range, none of it.
	m.Range, m.Peering, m.IP = "", "", "10.0.0.50"
	s.SetGKEMasters([]GKEMaster{m})
	conf, _ = s.GKEMasterConfig(cluster)
	for _, bad := range []string{"cproute", "cp-dnat", "cp-route", "cp-snat", "routevia 10.4.1.0/24"} {
		if strings.Contains(conf, bad) {
			t.Errorf("a Private Service Connect control plane has %q:\n%s", bad, conf)
		}
	}
}
