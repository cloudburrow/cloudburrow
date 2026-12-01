package compute

import (
	"strings"
	"testing"
)

// A regional internal address answers its subnetwork and no network,
// which the Address reference gives only global VPC_PEERING addresses;
// Terraform's google_compute_address read network back and replaced the
// address on every plan (#1578). The network still holds it: it cannot be
// deleted while the address exists. A VPC_PEERING address keeps its
// network.
func TestRegionalInternalAddressAnswersNoNetwork1578(t *testing.T) {
	s, err := New(Options{VMs: fakeVMs{free: 1 << 40}})
	if err != nil {
		t.Fatal(err)
	}
	const p, region = "addr-net", "us-west1"
	must := func(method, path string, body obj) obj {
		t.Helper()
		out, err := s.Call(method, p, path, nil, body)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return out
	}
	must("POST", "global/networks", obj{"name": "n", "autoCreateSubnetworks": false})
	must("POST", "regions/"+region+"/subnetworks", obj{"name": "s", "network": "global/networks/n", "ipCidrRange": "10.1.2.0/24"})
	must("POST", "regions/"+region+"/addresses", obj{"name": "a", "addressType": "INTERNAL", "purpose": "GCE_ENDPOINT", "subnetwork": "regions/" + region + "/subnetworks/s"})
	a := must("GET", "regions/"+region+"/addresses/a", nil)
	if _, ok := a["network"]; ok || !strings.HasSuffix(str(a, "subnetwork"), "/subnetworks/s") || str(a, "address") == "" {
		t.Fatalf("the address = %v; want its subnetwork and no network", a)
	}
	if _, err := s.Call("DELETE", p, "global/networks/n", nil, nil); err == nil {
		t.Error("the network was deleted under its address")
	}
	must("POST", "global/addresses", obj{"name": "peer", "purpose": "VPC_PEERING", "addressType": "INTERNAL", "prefixLength": 16.0, "network": "global/networks/n"})
	if pr := must("GET", "global/addresses/peer", nil); !strings.HasSuffix(str(pr, "network"), "/global/networks/n") {
		t.Errorf("a VPC_PEERING address = %v; want its network", pr)
	}
}
