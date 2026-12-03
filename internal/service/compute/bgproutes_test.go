package compute

import (
	"net/http"
	"testing"
	"time"
)

// TestListBgpRoutes2383 (#2383, round 4): routers.listBgpRoutes lists one
// session's learned (Adj-RIB-In) or advertised (Adj-RIB-Out) routes with
// their attributes, nothing before the session is up, nothing for IPV6;
// peer, addressFamily and routeType are required; destinationPrefix,
// filter and paging narrow the list.
func TestListBgpRoutes2383(t *testing.T) {
	s, _ := newTestServer(t, Options{VMs: fakeVMs{}})
	const project, region, zone = "lbr-p", "us-central1", "us-central1-a"
	call := func(q map[string][]string) (obj, error) {
		return s.Call("GET", project, "regions/"+region+"/routers/r1/listBgpRoutes", q, nil)
	}
	must := func(method, path string, body obj) obj {
		t.Helper()
		out, err := s.Call(method, project, path, nil, body)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return out
	}
	must("POST", "zones/"+zone+"/instances", obj{"name": "appliance", "machineType": "zones/" + zone + "/machineTypes/e2-small",
		"canIpForward":      true,
		"disks":             []any{obj{"boot": true, "initializeParams": obj{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
		"networkInterfaces": []any{obj{"network": "global/networks/default"}}})
	s.mu.Lock()
	aip := str(objOf(sliceOf(s.res["projects/"+project+"/zones/"+zone+"/instances/appliance"]["networkInterfaces"])[0]), "networkIP")
	s.mu.Unlock()
	must("POST", "regions/"+region+"/routers", obj{"name": "r1", "network": "global/networks/default", "bgp": obj{"asn": 64514.0},
		"interfaces": []any{obj{"name": "if0", "subnetwork": "regions/" + region + "/subnetworks/default", "privateIpAddress": "10.128.0.250"}},
		"bgpPeers": []any{obj{"name": "p0", "interfaceName": "if0", "peerAsn": 65001.0, "advertisedRoutePriority": 150.0,
			"routerApplianceInstance": "zones/" + zone + "/instances/appliance"}}})
	q := func(kv ...string) map[string][]string {
		m := map[string][]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = []string{kv[i+1]}
		}
		return m
	}
	for _, bad := range []map[string][]string{
		q("addressFamily", "IPV4", "routeType", "LEARNED"),
		q("peer", "p0", "routeType", "LEARNED"),
		q("peer", "p0", "addressFamily", "IPV4"),
		q("peer", "p0", "addressFamily", "IPV4", "routeType", "BOTH"),
		q("peer", "nope", "addressFamily", "IPV4", "routeType", "LEARNED"),
		q("peer", "p0", "addressFamily", "IPV4", "routeType", "LEARNED", "destinationPrefix", "10.0.0.0"),
	} {
		if _, err := call(bad); ErrorStatus(err) != http.StatusBadRequest {
			t.Fatalf("%v: %v", bad, err)
		}
	}
	if _, err := s.Call("GET", project, "regions/"+region+"/routers/none/listBgpRoutes", q("peer", "p0", "addressFamily", "IPV4", "routeType", "LEARNED"), nil); ErrorStatus(err) != http.StatusNotFound {
		t.Fatalf("no router: %v", err)
	}
	// Before the session is up: no routes.
	out, err := call(q("peer", "p0", "addressFamily", "IPV4", "routeType", "LEARNED"))
	if err != nil || out["kind"] != "compute#routersListBgpRoutes" || len(sliceOf(out["result"])) != 0 {
		t.Fatalf("before the session: %v %v", out, err)
	}
	key := s.BGPSpeakers()[0].Key
	s.SetBGPState(key, BGPState{Neighbors: []BGPNeighbor{{Address: aip, State: 6, Up: s.opts.Now().Add(-time.Minute),
		Learned: []BGPRoute{
			{Prefix: "192.168.77.0/24", NextHop: aip, MED: 50, ASPath: []uint32{65001}, Origin: 0, Communities: []uint32{65001<<16 | 100}},
			{Prefix: "192.168.78.0/24", NextHop: aip, MED: -1, ASPath: []uint32{65001, 4200000001}, Origin: 2},
			{Prefix: "172.16.0.0/16", NextHop: aip, MED: 10, ASPath: []uint32{65001}, Origin: -1},
		},
		Advertised: []BGPRoute{{Prefix: "10.128.0.0/20", NextHop: "10.128.0.250", MED: 150, ASPath: []uint32{64514}, Origin: 2}},
	}}})
	out, err = call(q("peer", "p0", "addressFamily", "IPV4", "routeType", "LEARNED"))
	res := sliceOf(out["result"])
	if err != nil || len(res) != 3 {
		t.Fatalf("learned: %v %v", out, err)
	}
	r0 := objOf(res[0])
	ap := objOf(sliceOf(r0["asPaths"])[0])
	if str(objOf(r0["destination"]), "prefix") != "192.168.77.0/24" || r0["med"] != 50.0 || r0["origin"] != "BGP_ORIGIN_IGP" ||
		ap["type"] != "AS_PATH_TYPE_SEQUENCE" || sliceOf(ap["asns32"])[0] != 65001.0 || sliceOf(r0["communities"])[0] != "65001:100" {
		t.Fatalf("learned route: %v", r0)
	}
	if r1 := objOf(res[1]); r1["med"] != nil || r1["origin"] != "BGP_ORIGIN_INCOMPLETE" || sliceOf(objOf(sliceOf(r1["asPaths"])[0])["asns32"])[1] != 4200000001.0 {
		t.Fatalf("second learned route: %v", r1)
	}
	out, _ = call(q("peer", "p0", "addressFamily", "IPV4", "routeType", "LEARNED", "destinationPrefix", "192.168.0.0/16"))
	if len(sliceOf(out["result"])) != 2 {
		t.Fatalf("within 192.168.0.0/16: %v", out)
	}
	out, _ = call(q("peer", "p0", "addressFamily", "IPV4", "routeType", "LEARNED", "maxResults", "2"))
	if len(sliceOf(out["result"])) != 2 || out["nextPageToken"] != "2" {
		t.Fatalf("page 1: %v", out)
	}
	out, _ = call(q("peer", "p0", "addressFamily", "IPV4", "routeType", "LEARNED", "pageToken", "2", "policyApplied", "false"))
	if len(sliceOf(out["result"])) != 1 || out["nextPageToken"] != nil {
		t.Fatalf("page 2: %v", out)
	}
	out, _ = call(q("peer", "p0", "addressFamily", "IPV4", "routeType", "ADVERTISED"))
	if res := sliceOf(out["result"]); len(res) != 1 || str(objOf(objOf(res[0])["destination"]), "prefix") != "10.128.0.0/20" || objOf(res[0])["med"] != 150.0 {
		t.Fatalf("advertised: %v", out)
	}
	out, _ = call(q("peer", "p0", "addressFamily", "IPV6", "routeType", "LEARNED"))
	if len(sliceOf(out["result"])) != 0 {
		t.Fatalf("IPv6: %v", out)
	}
	// A disabled peer has no session.
	r := must("GET", "regions/"+region+"/routers/r1", nil)
	peers := sliceOf(r["bgpPeers"])
	objOf(peers[0])["enable"] = "FALSE"
	must("PATCH", "regions/"+region+"/routers/r1", obj{"bgpPeers": peers, "fingerprint": r["fingerprint"]})
	out, _ = call(q("peer", "p0", "addressFamily", "IPV4", "routeType", "LEARNED"))
	if len(sliceOf(out["result"])) != 0 {
		t.Fatalf("disabled peer: %v", out)
	}
}
