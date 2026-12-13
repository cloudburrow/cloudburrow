package compute

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestGKEAndRunFollowHybridRoutes2417 (#2417): Cloud Router advertises a
// subnet's secondary ranges and a VPC-native cluster's pod range by
// default (custom advertisement without ALL_SUBNETS leaves them out);
// a Kubernetes Engine node routes the learned prefixes and keeps its
// pods' addresses only to GKE's default non-masquerade destinations; and
// a Cloud Run gateway (Direct VPC egress) follows the learned routes,
// carrying from Cloud Run only those within private-ranges-only's ranges.
func TestGKEAndRunFollowHybridRoutes2417(t *testing.T) {
	s, _ := newTestServer(t, Options{VMs: fakeVMs{}})
	const project, region, zone = "hy-p", "us-central1", "us-central1-a"
	const nw, sub = "projects/hy-p/global/networks/vpc", "projects/hy-p/regions/us-central1/subnetworks/sub"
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
	// A router appliance VM, which forwards, learns the site's prefixes.
	must("POST", "zones/"+zone+"/instances", obj{"name": "appliance", "machineType": "zones/" + zone + "/machineTypes/e2-small", "canIpForward": true,
		"disks":             []any{obj{"boot": true, "initializeParams": obj{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
		"networkInterfaces": []any{obj{"network": nw, "subnetwork": sub}}})
	aRel := "projects/" + project + "/zones/" + zone + "/instances/appliance"
	waitFor(t, "appliance RUNNING", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return str(s.res[aRel], "status") == "RUNNING"
	})
	s.mu.Lock()
	aip := str(sliceOf(s.res[aRel]["networkInterfaces"])[0].(map[string]any), "networkIP")
	s.mu.Unlock()
	must("POST", "regions/"+region+"/routers", obj{"name": "r1", "network": nw, "bgp": obj{"asn": 64514.0},
		"interfaces": []any{obj{"name": "if0", "subnetwork": sub, "privateIpAddress": "10.0.0.250"}},
		"bgpPeers": []any{obj{"name": "p0", "interfaceName": "if0", "peerAsn": 65001.0,
			"routerApplianceInstance": "zones/" + zone + "/instances/appliance"}}})

	// A Kubernetes Engine node on the subnet, its cluster's pods 10.40.0.0/14.
	states := s.SetGKENodes([]GKENode{{Name: "node-1", Project: project, Zone: zone, Network: nw, Subnetwork: sub,
		Cluster: "projects/hy-p/locations/us-central1-a/clusters/c", Pool: "default-pool", Underlay: "172.18.0.5",
		PodRange: "10.40.1.0/24", ClusterPodRange: "10.40.0.0/14"}})
	if len(states) != 1 {
		t.Fatalf("nodes: %+v", states)
	}
	sps := s.BGPSpeakers()
	if len(sps) != 1 {
		t.Fatalf("speakers: %+v", sps)
	}
	if got := strings.Join(sps[0].Advertise, " "); got != "10.0.0.0/24 10.30.0.0/20 10.40.0.0/14" {
		t.Fatalf("advertised by default: %q, want the primary, secondary and pod ranges", got)
	}
	for _, want := range []string{`ip-prefix = "10.30.0.0/20"`, `ip-prefix = "10.40.0.0/14"`} {
		if !strings.Contains(sps[0].Config, want) {
			t.Fatalf("the export policy lacks %s:\n%s", want, sps[0].Config)
		}
	}

	// The site advertises a private and a public prefix.
	s.SetBGPState(sps[0].Key, BGPState{Neighbors: []BGPNeighbor{{Address: aip, State: 6, Up: s.opts.Now().Add(-time.Minute), Learned: []BGPRoute{
		{Prefix: "192.168.77.0/24", NextHop: aip, MED: 0, ASPath: []uint32{65001}},
		{Prefix: "203.0.113.0/24", NextHop: aip, MED: 0, ASPath: []uint32{65001}},
	}}}})
	conf, ok := s.GKENodeConfig("node-1", project, zone)
	if !ok {
		t.Fatal("no node configuration")
	}
	for _, want := range []string{"routevia 192.168.77.0/24 " + aip + "\n", "routevia 203.0.113.0/24 " + aip + "\n",
		"podrange 10.40.0.0/14\n", "nonmasq 10.0.0.0/8\n", "nonmasq 192.168.0.0/16\n", "nonmasq 203.0.113.0/24\n", "nonmasq 240.0.0.0/4\n"} {
		if !strings.Contains(conf, want) {
			t.Fatalf("the node's configuration lacks %q:\n%s", want, conf)
		}
	}
	if strings.Contains(conf, "nonmasq 8.0.0.0/8") || len(GKENonMasqueradeCIDRs) != 12 {
		t.Fatalf("non-masquerade destinations: %v", GKENonMasqueradeCIDRs)
	}

	// Direct VPC egress: the gateway follows the learned routes; Cloud
	// Run sends it the private one under PRIVATE_RANGES_ONLY.
	gws := s.SetGateways([]Gateway{{Key: "direct:d", Subnetwork: sub, Region: region}})
	if len(gws) != 1 {
		t.Fatalf("gateways: %+v", gws)
	}
	r := httptest.NewRequest("GET", GuestPrefix+gws[0].Token+"/cloudburrow/vpc?pod=10.244.0.44", nil)
	r.Header.Set("Metadata-Flavor", "Google")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "routevia 192.168.77.0/24 "+aip+"\n") || !strings.Contains(w.Body.String(), "snat ip to "+gws[0].IP) {
		t.Fatalf("the gateway's poll: %d %s", w.Code, w.Body.String())
	}
	rs := " " + strings.Join(s.GatewayRanges("direct:d"), " ") + " "
	if !strings.Contains(rs, " 192.168.77.0/24 ") || strings.Contains(rs, "203.0.113.0/24") || !strings.Contains(rs, " 10.0.0.0/24 ") {
		t.Fatalf("GatewayRanges = %s", rs)
	}
	// ALL_TRAFFIC names the public learned prefix too, which its default
	// route carries as well (#2787: the kind block follows named routes).
	gws = s.SetGateways([]Gateway{{Key: "direct:d", Subnetwork: sub, Region: region}, {Key: "direct:all", Subnetwork: sub, Region: region, AllTraffic: true}})
	if len(gws) != 2 {
		t.Fatalf("gateways: %+v", gws)
	}
	if all := " " + strings.Join(s.GatewayRanges("direct:all"), " ") + " "; !strings.Contains(all, " 192.168.77.0/24 ") || !strings.Contains(all, " 203.0.113.0/24 ") || !strings.Contains(all, " 10.0.0.0/24 ") || strings.Contains(all, " 10.0.0.0/8 ") {
		t.Fatalf("ALL_TRAFFIC's GatewayRanges = %s, want the subnet's and both learned prefixes, not private-ranges-only's", all)
	}
	if got := hybridRoutes("routevia 100.64.1.0/24 10.0.0.9\nroutevia 11.0.74.0/24 10.0.0.9\nroutevia 2001:db8::/32 10.0.0.9\nroute 10.1.0.0/16\n"); strings.Join(got, " ") != "100.64.1.0/24 11.0.74.0/24" {
		t.Fatalf("hybridRoutes = %v", got)
	}
	// Which learned prefixes private-ranges-only carries.
	if got := hybridGatewayRanges("routevia 100.64.1.0/24 10.0.0.9\nroutevia 8.8.8.0/24 10.0.0.9\nroutevia 199.36.153.4/30 10.0.0.9\nroute 10.1.0.0/16\n"); strings.Join(got, " ") != "100.64.1.0/24 199.36.153.4/30" {
		t.Fatalf("hybridGatewayRanges = %v", got)
	}

	// Custom advertisement without ALL_SUBNETS leaves the subnet ranges out.
	rt := must("GET", "regions/"+region+"/routers/r1", nil)
	bgp := rt["bgp"].(map[string]any)
	bgp["advertiseMode"] = "CUSTOM"
	bgp["advertisedIpRanges"] = []any{obj{"range": "10.99.0.0/16"}}
	must("PATCH", "regions/"+region+"/routers/r1", obj{"bgp": bgp})
	if got := strings.Join(s.BGPSpeakers()[0].Advertise, " "); got != "10.99.0.0/16" {
		t.Fatalf("custom advertisement: %q", got)
	}
	bgp["advertisedGroups"] = []any{"ALL_SUBNETS"}
	must("PATCH", "regions/"+region+"/routers/r1", obj{"bgp": bgp})
	if got := strings.Join(s.BGPSpeakers()[0].Advertise, " "); got != "10.0.0.0/24 10.30.0.0/20 10.40.0.0/14 10.99.0.0/16" {
		t.Fatalf("ALL_SUBNETS: %q", got)
	}
}
