package compute

import (
	"strings"
	"testing"
)

// Service Networking's connection (#2466): Create connection peers the
// network with Google's producer network as servicenetworking-googleapis-com,
// reserving its allocated ranges; a second connect replaces the ranges, a
// range that is not the network's VPC_PEERING range is refused, and the
// peering is returned without its mark and is not one of the network's
// peered networks.
func TestServiceNetworkingConnection(t *testing.T) {
	s, err := New(Options{})
	if err != nil {
		t.Fatal(err)
	}
	const project = "sn-proj"
	if _, err := s.Call("POST", project, "global/networks", nil, map[string]any{"name": "app", "autoCreateSubnetworks": false}); err != nil {
		t.Fatal(err)
	}
	app := "projects/" + project + "/global/networks/app"
	if _, ok := s.ServiceNetworkingRanges(app); ok {
		t.Fatal("a new network has a Service Networking connection")
	}
	if err := s.ConnectServiceNetworking(app, []string{"psa-a"}); err == nil {
		t.Fatal("a connection with an unallocated range was made")
	}
	for i, n := range []string{"psa-a", "psa-b"} {
		if _, err := s.Call("POST", project, "global/addresses", nil, map[string]any{"name": n, "addressType": "INTERNAL", "purpose": "VPC_PEERING",
			"network": "global/networks/app", "address": []string{"10.90.0.0", "10.91.0.0"}[i], "prefixLength": float64(16)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.ConnectServiceNetworking(app, nil); err == nil {
		t.Error("a connection with no range was made")
	}
	if err := s.ConnectServiceNetworking(app, []string{"psa-a"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ConnectServiceNetworking(app, []string{"psa-b", "psa-a"}); err != nil {
		t.Fatal(err)
	}
	if r, ok := s.ServiceNetworkingRanges(app); !ok || strings.Join(r, ",") != "psa-a,psa-b" {
		t.Errorf("reserved ranges = %v, %v", r, ok)
	}
	n, err := s.Call("GET", project, "global/networks/app", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ps, _ := n["peerings"].([]any)
	if len(ps) != 1 {
		t.Fatalf("peerings = %v", n["peerings"])
	}
	p, _ := ps[0].(map[string]any)
	if p["name"] != ServiceNetworkingPeering || p["state"] != "ACTIVE" || !strings.HasSuffix(p["network"].(string), "/global/networks/servicenetworking") {
		t.Errorf("peering = %v", p)
	}
	if _, ok := p[serviceNetworkingMark]; ok {
		t.Errorf("the peering's mark was returned: %v", p)
	}
	s.mu.Lock()
	peered := s.peeredNetworksLocked(app)
	s.mu.Unlock()
	if len(peered) != 0 {
		t.Errorf("Google's producer network counts as a peered network: %v", peered)
	}
}
