package compute

import (
	"strings"
	"testing"
)

// TestRunPrivateRangesOnlyCarriesEveryPrivateDestination2443 (#2443):
// under PRIVATE_RANGES_ONLY a Cloud Run gateway carries every RFC 1918,
// RFC 6598 and 199.36.153.4/30 and .8/30 destination, as Google sends
// them into the VPC network whether or not a route covers them (dropped
// there when none does), beside the network's own ranges; under
// ALL_TRAFFIC its default route carries everything, so its ranges are the
// network's and its learned private prefixes alone.
func TestRunPrivateRangesOnlyCarriesEveryPrivateDestination2443(t *testing.T) {
	s, _ := newTestServer(t, Options{VMs: fakeVMs{}})
	const project, region = "pr-p", "us-central1"
	const nw, sub = "projects/pr-p/global/networks/vpc", "projects/pr-p/regions/us-central1/subnetworks/sub"
	for _, c := range []struct {
		path string
		body obj
	}{
		{"global/networks", obj{"name": "vpc", "autoCreateSubnetworks": false}},
		{"regions/" + region + "/subnetworks", obj{"name": "sub", "network": nw, "ipCidrRange": "10.0.0.0/24"}},
	} {
		if _, err := s.Call("POST", project, c.path, nil, c.body); err != nil {
			t.Fatalf("POST %s: %v", c.path, err)
		}
	}
	gws := s.SetGateways([]Gateway{{Key: "direct:p", Subnetwork: sub, Region: region},
		{Key: "direct:a", Subnetwork: sub, Region: region, AllTraffic: true}})
	if len(gws) != 2 {
		t.Fatalf("gateways: %+v", gws)
	}
	pr := " " + strings.Join(s.GatewayRanges("direct:p"), " ") + " "
	for _, want := range append([]string{"10.0.0.0/24"}, PrivateRangesOnly...) {
		if !strings.Contains(pr, " "+want+" ") {
			t.Errorf("PRIVATE_RANGES_ONLY's ranges %s lack %s", pr, want)
		}
	}
	if strings.Contains(pr, "240.0.0.0/4") || strings.Contains(pr, "0.0.0.0/0") {
		t.Errorf("PRIVATE_RANGES_ONLY carries more than Google's ranges: %s", pr)
	}
	all := " " + strings.Join(s.GatewayRanges("direct:a"), " ") + " "
	if !strings.Contains(all, " 10.0.0.0/24 ") || strings.Contains(all, " 10.0.0.0/8 ") {
		t.Errorf("ALL_TRAFFIC's ranges = %s, want the subnet's (its default route carries the rest)", all)
	}
	if strings.Join(PrivateRangesOnly, " ") != "10.0.0.0/8 172.16.0.0/12 192.168.0.0/16 100.64.0.0/10 199.36.153.4/30 199.36.153.8/30" {
		t.Errorf("PrivateRangesOnly = %v", PrivateRangesOnly)
	}
}
