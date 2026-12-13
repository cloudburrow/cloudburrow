package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOursIsTheInstanceAndItsKubernetesEngineClusters(t *testing.T) {
	for kind, want := range map[string]bool{
		"cloudburrow-ci":                    true,
		"cloudburrow-ci-gke-0a1b2c3d":       true,
		"cloudburrow-ci2":                   false,
		"cloudburrow-ci-prefetch-0a1b2c3d":  false,
		"cloudburrow-sampleimage-0a1b2c3d":  false,
		"cloudburrow-demo":                  false,
		"cloudburrow-prefetch-0a1b2c3d":     false,
		"cloudburrow-ci-gke":                false,
		"cloudburrow-cigke-0a1b2c3d":        false,
		"cloudburrow-ci-gke-0a1b2c3d-extra": true,
	} {
		if got := ours("cloudburrow-ci", kind); got != want {
			t.Errorf("ours(cloudburrow-ci, %s) = %v, want %v", kind, got, want)
		}
	}
}

func TestIsGoogleNamesGoogleHostsOnly(t *testing.T) {
	for line, want := range map[string]bool{
		"EGRESS dns storage.googleapis.com type 1 from 10.244.0.5":                       true,
		"EGRESS dns metadata.google.internal type 28 from 10.244.0.2":                    true,
		"EGRESS dns oauth2.googleapis.com.abc.internal.cloudapp.net type 1 from 1.2.3.4": true,
		"EGRESS dns gcr.io type 1 from 172.18.0.2":                                       true,
		"EGRESS dns us-docker.pkg.dev type 1 from 172.18.0.2":                            true,
		"EGRESS dns www.google.com type 1":                                               true,
		"EGRESS tcp 169.254.169.254:80 from 10.244.0.5":                                  true,
		"EGRESS tcp 8.8.8.8:53 from 10.244.0.5":                                          true,
		"EGRESS tcp 199.36.153.9:443 from 10.244.0.5":                                    true,
		// A Google front end's or DirectPath's address, dialled with no
		// lookup (#2390), IPv4, IPv6 and mapped; and Google's resolver over
		// TCP with no query in it.
		"EGRESS tcp 142.250.0.1:443 from 10.244.0.23":             true,
		"EGRESS tcp 216.58.214.10:443 from 10.244.0.5":            true,
		"EGRESS tcp 34.126.10.1:443 from 10.244.0.5":              true,
		"EGRESS tcp [2607:f8b0:4004:c1b::5f]:443 from 10.244.0.5": true,
		"EGRESS tcp [2001:4860:8040::1]:443 from 10.244.0.5":      true,
		"EGRESS tcp [::ffff:142.250.0.1]:443 from 10.244.0.5":     true,
		"EGRESS dns-tcp 8.8.8.8:53 from 10.244.0.23":              true,
		"EGRESS dns-tcp 1.1.1.1:53 from 10.244.0.23":              false,
		"EGRESS tcp 34.118.224.10:443 from 10.244.0.5":            false, // GKE's default Service range, which the block lets by
		"EGRESS tcp [2606:4700::1111]:443 from 10.244.0.5":        false,
		"EGRESS tcp not-an-address from 10.244.0.5":               false,
		"EGRESS dns registry-1.docker.io type 1 from 172.18.0.2":  false,
		"EGRESS dns notgoogleapis.com type 1":                     false,
		"EGRESS dns googleapis.com.corp.example type 1":           true, // a Google name with a search domain after it
		// Google's top-level domain, all of it (#2755): Cloud SQL's names.
		"EGRESS dns 2e51d21ceeb4.usuysd6ay7vf4.us-central1.sql-psc.goog type 28 from 10.244.0.5": true,
		"EGRESS dns 40456d6e46d8.ck7lins5saqiq.us-central1.sql.goog type 1 from 10.244.0.4":      true,
		"EGRESS dns ssh.cloud.goog type 1":                              true,
		"EGRESS dns goog type 2":                                        true,
		"EGRESS dns notgoog type 1":                                     false,
		"EGRESS dns goog.example type 1":                                true,
		"EGRESS tcp 198.18.0.1:443 from 10.244.0.5":                     false,
		"EGRESS tcp 140.82.112.3:443 from 10.244.0.5":                   false,
		"EGRESS refused 3 packets (the filter table: no sink saw them)": false,
	} {
		if got := isGoogle(line); got != want {
			t.Errorf("isGoogle(%q) = %v, want %v", line, got, want)
		}
	}
}

func TestLoopCheckIsCoreDNSsOwnQuery(t *testing.T) {
	for line, want := range map[string]bool{
		"EGRESS dns 185518027221247284.263208380013302030 type 13 from 10.244.0.2": true,
		"EGRESS dns 185518027221247284.263208380013302030 type 1 from 10.244.0.2":  false,
		"EGRESS dns storage.googleapis.com type 13 from 10.244.0.2":                false,
		"EGRESS dns 1.2.3 type 13": false,
	} {
		if got := loopCheck(line); got != want {
			t.Errorf("loopCheck(%q) = %v, want %v", line, got, want)
		}
	}
}

func TestExpectedIsTheProbesWindowAndName(t *testing.T) {
	ex := []expectation{{from: "10.244.0.5", since: 100, to: 200}, {name: "cb-kindblock-x.storage.googleapis.com"}}
	for line, want := range map[string]bool{
		"150 n EGRESS tcp 198.18.0.1:443 from 10.244.0.5":                               true,
		"150 n EGRESS dns storage.googleapis.com type 1 from 10.244.0.5":                true,
		"250 n EGRESS tcp 198.18.0.1:443 from 10.244.0.5":                               false, // after the window: another pod's
		"150 n EGRESS tcp 198.18.0.1:443 from 10.244.0.6":                               false,
		"150 n EGRESS dns storage.googleapis.com type 1 from 10.244.0.2":                false, // CoreDNS, not the probe
		"900 n EGRESS dns cb-kindblock-x.storage.googleapis.com type 1 from 10.244.0.2": true,
	} {
		if got := expected(line, ex); got != want {
			t.Errorf("expected(%q) = %v, want %v", line, got, want)
		}
	}
}

// check fails on a Google line that is not the probe's, and passes the
// probe's own and every other blocked line: here with no watch running and
// no docker, which it reports too.
func TestCheckFailsOnAGoogleHostOnly(t *testing.T) {
	dir := t.TempDir()
	write := func(name, s string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("egress.log", strings.Join([]string{
		"150 cloudburrow-x-control-plane EGRESS tcp 198.18.0.1:443 from 10.244.0.5",
		"151 cloudburrow-x-control-plane EGRESS dns registry-1.docker.io type 1 from 172.18.0.2",
		"152 cloudburrow-x-control-plane EGRESS dns 1855180272.2632083800 type 13 from 10.244.0.2",
		"300 cloudburrow-x-control-plane EGRESS dns pubsub.googleapis.com type 1 from 10.244.0.2",
	}, "\n")+"\n")
	write("expected", "from 10.244.0.5 100 200\n")
	write("kindblock.log", "")
	var out bytes.Buffer
	t.Setenv("PATH", "") // no docker: the node check fails, as it would without one
	err := check(context.Background(), "cloudburrow-x", dir, &out)
	if err == nil {
		t.Fatalf("check passed:\n%s", out.String())
	}
	for _, want := range []string{
		"EXPECTED 150 cloudburrow-x-control-plane",
		"BLOCKED 151 cloudburrow-x-control-plane",
		"LOOPCHECK 152 cloudburrow-x-control-plane",
		"GOOGLE 300 cloudburrow-x-control-plane",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("check printed no %q:\n%s", want, out.String())
		}
	}
}
