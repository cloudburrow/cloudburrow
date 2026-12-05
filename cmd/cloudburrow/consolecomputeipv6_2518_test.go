package main

import (
	"context"
	"testing"
)

// TestConsoleReserveExternalIPv6Address2518 (#2518): Reserve external
// static IP address's IP version IPv6, Subnetwork and Endpoint type
// reserve a regional external IPv6 /96 of a dual-stack subnet, a Network
// Load Balancer (NETLB) one for a GKE Service's static IP name
// annotation, a VM one by default.
func TestConsoleReserveExternalIPv6Address2518(t *testing.T) {
	ctx := context.Background()
	s := computeVMConsoleFixture(t)
	const project = "v6r"
	if _, err := s.call("POST", project, "global/networks", nil, map[string]any{"name": "n6", "autoCreateSubnetworks": false}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.call("POST", project, "regions/us-central1/subnetworks", nil, map[string]any{"name": "ext6", "network": "global/networks/n6",
		"ipCidrRange": "10.88.0.0/24", "stackType": "IPV4_IPV6", "ipv6AccessType": "EXTERNAL"}); err != nil {
		t.Fatal(err)
	}
	settle(t, s, project)
	addrs := computeAddressesProvider{s}
	var fields []string
	for _, a := range addrs.ListActions(ctx, project) {
		if a.ID == "reserve-external" {
			for _, f := range a.Fields {
				fields = append(fields, f.Name)
			}
			if f := vpcField(a.Fields, "endpointType"); f == nil || f.VisibleWhen["ipVersion"] != "IPv6" || len(f.Options) != 2 {
				t.Fatalf("Endpoint type = %+v", f)
			}
		}
	}
	for _, want := range []struct{ name, endpoint, wantType string }{{"lb6", "Network Load Balancer", "NETLB"}, {"vm6", "", "VM"}} {
		v := map[string]string{"name": want.name, "ipVersion": "IPv6", "ipType": "Regional", "region": "us-central1", "networkTier": "Premium",
			"subnetwork6": "ext6", "attachTo": "None"}
		if want.endpoint != "" {
			v["endpointType"] = want.endpoint
		}
		if err := addrs.ActAt(ctx, project, nil, "reserve-external", v); err != nil {
			t.Fatalf("%s: %v (fields %v)", want.name, err, fields)
		}
		a, err := s.call("GET", project, "regions/us-central1/addresses/"+want.name, nil, nil)
		if err != nil || vpcStr(a, "ipVersion") != "IPV6" || vpcStr(a, "ipv6EndpointType") != want.wantType || vpcStr(a, "addressType") != "EXTERNAL" {
			t.Fatalf("%s = %v, %v; want an external IPv6 %s address", want.name, a, err, want.wantType)
		}
	}
}
