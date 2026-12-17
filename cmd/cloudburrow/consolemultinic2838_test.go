package main

import (
	"strings"
	"testing"
)

// TestCreateInstanceAdditionalNICs2838: Create an instance's Networking
// section adds network interfaces (Google's "Add a network interface"):
// each row is networkInterfaces[N] of the insert, its subnet in the
// instance's region.
func TestCreateInstanceAdditionalNICs2838(t *testing.T) {
	p := computeInstancesProvider{}
	found := false
	for _, f := range p.createFields(nil, nil) {
		if f.Name == "extraNICs" {
			found = f.Section == "Networking" && f.AddLabel == "Add a network interface" && len(f.Group) == 3
		}
	}
	if !found {
		t.Fatal("no Additional network interfaces group in Networking")
	}
	body, err := p.createBody("p", map[string]string{"name": "two", "zone": "us-central1-a", "externalIP": "None", "serviceAccount": "No service account",
		"network": "a", "extraNICs": `[{"network":"b","subnetwork":"sb","internalIP":"10.32.0.9"},{"network":"c","subnetwork":"","internalIP":""}]`})
	if err != nil {
		t.Fatal(err)
	}
	nics := body["networkInterfaces"].([]any)
	if len(nics) != 3 {
		t.Fatalf("interfaces: %v", nics)
	}
	n1, n2 := nics[1].(map[string]any), nics[2].(map[string]any)
	if n1["network"] != "global/networks/b" || n1["subnetwork"] != "regions/us-central1/subnetworks/sb" || n1["networkIP"] != "10.32.0.9" {
		t.Errorf("nic1: %v", n1)
	}
	if n2["network"] != "global/networks/c" || n2["subnetwork"] != nil || n2["networkIP"] != nil {
		t.Errorf("nic2: %v", n2)
	}
	if _, err := p.createBody("p", map[string]string{"name": "x", "zone": "us-central1-a", "externalIP": "None", "serviceAccount": "No service account",
		"extraNICs": `[{"subnetwork":"sb"}]`}); err == nil || !strings.Contains(err.Error(), "network is required") {
		t.Errorf("a row without a network: %v", err)
	}
}
