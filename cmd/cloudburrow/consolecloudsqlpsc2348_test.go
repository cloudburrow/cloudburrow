package main

import (
	"testing"

	sqladminapi "google.golang.org/api/sqladmin/v1"
)

// TestConsolePSCDNSAutomationFields (#2348): Connections' Private Service
// Connect fields carry DNS automation, the write endpoint and the
// automatic service connection policy, read back from the instance, so a
// Networking Edit and Save keeps them.
func TestConsolePSCDNSAutomationFields(t *testing.T) {
	cur := &sqladminapi.IpConfiguration{PscConfig: &sqladminapi.PscConfig{PscEnabled: true, PscAutoDnsEnabled: true,
		PscWriteEndpointDnsEnabled: true, PscAutoConnectionPolicyEnabled: true}}
	by := map[string]string{}
	for _, f := range sqlPrivateIPFields("Connections", nil, nil, cur) {
		by[f.Name] = f.Default
	}
	for _, n := range []string{"pscAutoDns", "pscWriteEndpointDns", "pscAutoConnectionPolicy"} {
		if by[n] != "true" {
			t.Errorf("%s defaults to %q; want true", n, by[n])
		}
	}
	st := &sqladminapi.Settings{}
	if err := editNetworking(st, map[string]string{"publicIp": "false", "privateIp": "true", "privateMethod": sqlPrivatePSC,
		"pscAllowedProjects": "a", "pscAutoDns": "true", "pscWriteEndpointDns": "true", "pscAutoConnectionPolicy": "true"}); err != nil {
		t.Fatal(err)
	}
	if pc := st.IpConfiguration.PscConfig; !pc.PscAutoDnsEnabled || !pc.PscWriteEndpointDnsEnabled || !pc.PscAutoConnectionPolicyEnabled {
		t.Errorf("sent %+v", pc)
	}
	// The write endpoint needs DNS automation: off with it.
	st = &sqladminapi.Settings{}
	if err := editNetworking(st, map[string]string{"publicIp": "false", "privateIp": "true", "privateMethod": sqlPrivatePSC,
		"pscWriteEndpointDns": "true"}); err != nil {
		t.Fatal(err)
	}
	if pc := st.IpConfiguration.PscConfig; pc.PscAutoDnsEnabled || pc.PscWriteEndpointDnsEnabled || pc.PscAutoConnectionPolicyEnabled {
		t.Errorf("sent %+v", pc)
	}
}
