package main

import "testing"

// #2839: a lookup of a name that never leaves a VPC on Google fails the
// check (LOCALNAME); CoreDNS's loop check stays LOOPCHECK, and other names
// stay BLOCKED or GOOGLE.
func TestLocalNamesFailTheCheck2839(t *testing.T) {
	t.Parallel()
	for line, want := range map[string]bool{
		"EGRESS dns cloudburrow-host.cloudburrow.svc.cluster.local.us-central1-a.c.cb-test-955740984175.internal type 1 from 10.244.0.2": true,
		"EGRESS dns db.net7123349.internal type 28 from 10.244.0.3":                                                                      true,
		"EGRESS dns 1495200694104660522.1986767777001792212.svc.cluster.local.cluster.local type 1 from 172.18.0.4":                      true,
		"EGRESS dns printer.local type 1 to 168.63.129.16:53 the node from 172.18.0.2":                                                   true,
		"EGRESS dns 1495200694104660522.1986767777001792212 type 1 from 172.18.0.4":                                                      true,
		"EGRESS dns registry-1.docker.io type 1 from 10.244.0.2":                                                                         false,
		"EGRESS dns internal.example.com type 1 from 10.244.0.2":                                                                         false,
		"EGRESS tcp 198.18.0.1:9031 from 10.244.0.5":                                                                                     false,
	} {
		if got := localName(line); got != want {
			t.Errorf("localName(%q) = %v, want %v", line, got, want)
		}
	}
	if loop := "EGRESS dns 1495200694104660522.1986767777001792212 type 13 from 172.18.0.4"; !loopCheck(loop) {
		t.Errorf("%q is no longer CoreDNS's loop check", loop)
	}
}
