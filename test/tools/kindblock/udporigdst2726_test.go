package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #2726: the sink names a datagram's original destination, as it does a
// connection's ("udp 142.250.0.1:443 from IP"), and a datagram to port 53
// that is no query as a dns-udp line. Either to Google's addresses
// (googleAddrs) is a Google attempt, as the same connection over TCP is.
func TestUDPToGoogleAddressesIsGoogle2726(t *testing.T) {
	for line, want := range map[string]bool{
		"EGRESS udp 142.250.0.1:443 from 10.244.0.5":          true, // QUIC to Google's front ends
		"EGRESS udp 8.8.8.8:53 from 10.244.0.5":               true,
		"EGRESS dns-udp 8.8.8.8:53 from 10.244.0.5":           true, // no query, to Google's resolver
		"EGRESS dns-udp 8.8.4.4:53":                           true,
		"EGRESS udp [2607:f8b0::1]:443 from fd00::5":          true,
		"EGRESS udp 169.254.169.254:80 from 10.244.0.5":       true,
		"EGRESS udp 1.1.1.1:443 from 10.244.0.5":              false,
		"EGRESS udp 198.18.0.1:443 from 10.244.0.5":           false, // the sink's answer for a name
		"EGRESS dns-udp 9.9.9.9:53 from 10.244.0.5":           false,
		"EGRESS udp ? from 10.244.0.5":                        false, // conntrack had no flow
		"EGRESS udp 1200 bytes from 10.244.0.5":               false, // the old line: no destination
		"EGRESS refused-udp 142.250.0.1:443 packets 1 from x": true,
	} {
		if got := isGoogle(line); got != want {
			t.Errorf("isGoogle(%q) = %v, want %v", line, got, want)
		}
	}
}

// check fails on a datagram to a Google address, and prints it GOOGLE; the
// probe's own, from its address in its window, is EXPECTED.
func TestCheckFailsOnUDPToGoogle2726(t *testing.T) {
	dir := t.TempDir()
	write := func(name, s string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("egress.log", strings.Join([]string{
		"150 cloudburrow-x-control-plane EGRESS udp 142.250.0.1:443 from 10.244.0.35",
		"151 cloudburrow-x-control-plane EGRESS dns-udp 8.8.8.8:53 from 10.244.0.35",
		"152 cloudburrow-x-control-plane EGRESS udp 1.1.1.1:443 from 10.244.0.35",
		"153 cloudburrow-x-control-plane EGRESS udp 142.250.0.1:443 from 10.244.0.9",
	}, "\n")+"\n")
	write("expected", "from 10.244.0.9 100 200\n")
	write("kindblock.log", "")
	var out bytes.Buffer
	t.Setenv("PATH", "") // no docker
	err := check(context.Background(), "cloudburrow-x", dir, &out)
	if err == nil || !strings.Contains(err.Error(), "2 attempts to reach a Google host") {
		t.Fatalf("check: %v, want it to fail on the two Google datagrams:\n%s", err, out.String())
	}
	for _, want := range []string{
		"GOOGLE 150 cloudburrow-x-control-plane EGRESS udp 142.250.0.1:443 from 10.244.0.35",
		"GOOGLE 151 cloudburrow-x-control-plane EGRESS dns-udp 8.8.8.8:53 from 10.244.0.35",
		"BLOCKED 152 cloudburrow-x-control-plane EGRESS udp 1.1.1.1:443",
		"EXPECTED 153 cloudburrow-x-control-plane EGRESS udp 142.250.0.1:443 from 10.244.0.9",
		"1 BLOCKED, 1 EXPECTED, 2 GOOGLE",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("check printed no %q:\n%s", want, out.String())
		}
	}
}

// The sink asks the cluster's DNS, at the kubelet's clusterDNS, for the
// names a search walk ends at (#2726): startSink passes it the kubelet's
// configuration.
func TestSinkAsksTheKubeletsClusterDNS2726(t *testing.T) {
	b, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `-dns-cluster-from /var/lib/kubelet/config.yaml`) {
		t.Fatal("startSink does not give the sink -dns-cluster-from /var/lib/kubelet/config.yaml")
	}
}
