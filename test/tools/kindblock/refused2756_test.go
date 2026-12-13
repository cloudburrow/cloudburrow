package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRefusedLinesNameThePod2756: tail puts the pod whose address sent a
// refused packet before " from", and counts the line's packets.
func TestRefusedLinesNameThePod2756(t *testing.T) {
	out := `P 10.244.0.5 SANDBOX_READY default probe-1 aaa
P 10.244.0.6,fd00::6 SANDBOX_READY kube-system multi bbb
P 10.244.0.5 SANDBOX_NOTREADY default old-pod ccc
P <no value> SANDBOX_NOTREADY default gone ddd
---
{"containers":[{"podSandboxId":"aaa","metadata":{"name":"probe"}},
{"podSandboxId":"bbb","metadata":{"name":"b"}},{"podSandboxId":"bbb","metadata":{"name":"a"}},
{"podSandboxId":"ccc","metadata":{"name":"x"}}]}`
	pods := parsePods(out)
	source := func(ip string) string {
		if ip == "172.18.0.2" {
			return "the node"
		}
		if p, ok := pods[ip]; ok {
			return p.describe()
		}
		return "pod ?"
	}
	for _, c := range []struct {
		in, want string
		packets  int
	}{
		{"EGRESS refused-tcp 142.250.80.10:443 packets 3 from 10.244.0.5",
			"EGRESS refused-tcp 142.250.80.10:443 packets 3 pod default/probe-1 container probe from 10.244.0.5", 3},
		{"EGRESS refused-udp [2607:f8b0::1]:443 packets 2 from fd00::6",
			"EGRESS refused-udp [2607:f8b0::1]:443 packets 2 pod kube-system/multi containers a,b from fd00::6", 2},
		{"EGRESS refused-icmp 8.8.8.8 type 8 packets 1 from 172.18.0.2",
			"EGRESS refused-icmp 8.8.8.8 type 8 packets 1 the node from 172.18.0.2", 1},
		{"EGRESS refused-tcp 1.2.3.4:80 packets 4 dns x.docker.internal from 10.244.9.9",
			"EGRESS refused-tcp 1.2.3.4:80 packets 4 dns x.docker.internal pod ? from 10.244.9.9", 4},
		{"EGRESS tcp 198.18.0.1:443 from 10.244.0.5", "EGRESS tcp 198.18.0.1:443 from 10.244.0.5", 0},
		{"EGRESS refused-lost all packets: nflog: bind", "EGRESS refused-lost all packets: nflog: bind", 0},
	} {
		got, packets := attribute(c.in, source)
		if got != c.want {
			t.Errorf("%q:\n got %q\nwant %q", c.in, got, c.want)
		}
		if packets != c.packets {
			t.Errorf("%q: %d packets, want %d", c.in, packets, c.packets)
		}
	}
}

// TestCountersStillReportWhatNoLineNamed2756: keep reports the refusals
// its counters saw that no refused line named within namedLag reads, and
// nothing when the lines named them all.
func TestCountersStillReportWhatNoLineNamed2756(t *testing.T) {
	n := &node_{}
	var got []string
	step := func(counter, named int) {
		n.attributed.Store(int64(named))
		if l := n.unnamed(counter); l != "" {
			got = append(got, l)
		}
	}
	// Every refusal named, a read or two after its counter moved.
	step(5, 0)
	step(10, 5)
	step(10, 10)
	step(10, 10)
	if len(got) != 0 {
		t.Fatalf("named refusals reported: %q", got)
	}
	// 7 more, of which the lines name 3 (the NFLOG socket overflowed).
	step(17, 10)
	step(17, 13)
	step(17, 13)
	step(17, 13)
	if want := "EGRESS refused 4 packets (the filter table: no refused line named them)"; len(got) != 1 || got[0] != want {
		t.Fatalf("got %q, want [%q]", got, want)
	}
	// A sink that names nothing: every refusal is reported by the counters.
	n = &node_{}
	got = nil
	for _, c := range []int{3, 3, 3, 9, 9, 9} {
		step(c, 0)
	}
	total := 0
	for _, l := range got {
		var k int
		if _, err := fmt.Sscanf(l, "EGRESS refused %d packets", &k); err != nil {
			t.Fatal(err)
		}
		total += k
	}
	if total != 9 {
		t.Fatalf("reported %d of 9 unnamed refusals: %q", total, got)
	}
}

// TestCheckCallsARefusedGoogleAddressGoogle2756: a refusal of a Google
// address, or of an address the relay answered for a Google name, fails
// check as a GOOGLE line; any other is BLOCKED, with its pod.
func TestCheckCallsARefusedGoogleAddressGoogle2756(t *testing.T) {
	for _, c := range []struct {
		line   string
		google bool
	}{
		{"EGRESS refused-tcp 142.250.80.10:443 packets 3 pod default/p container c from 10.244.0.5", true},
		{"EGRESS refused-udp [2607:f8b0::1]:443 packets 1 the node from fd00::6", true},
		{"EGRESS refused-icmp 8.8.8.8 type 8 packets 1 pod ? from 10.244.0.5", true},
		{"EGRESS refused-tcp 203.0.113.9:443 packets 1 dns metadata.google.internal pod ? from 10.244.0.5", true},
		{"EGRESS refused-tcp 44.208.254.194:443 packets 1 pod default/p container c from 10.244.0.5", false},
		{"EGRESS refused-lost all packets: nflog: bind group 2390: device or resource busy", false},
		{"EGRESS refused 4 packets (the filter table: no refused line named them)", false},
	} {
		if got := isGoogle(c.line); got != c.google {
			t.Errorf("isGoogle(%q) = %v, want %v", c.line, got, c.google)
		}
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "egress.log"), []byte(strings.Join([]string{
		"200 cloudburrow-x-control-plane EGRESS refused-tcp 44.208.254.194:443 packets 2 pod default/p container c from 10.244.0.5",
		"201 cloudburrow-x-control-plane EGRESS refused-tcp 142.250.80.10:443 packets 1 pod default/p container c from 10.244.0.5",
	}, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	t.Setenv("PATH", "")
	err := check(context.Background(), "cloudburrow-x", dir, &out)
	if err == nil || !strings.Contains(err.Error(), "1 attempts to reach a Google host") {
		t.Fatalf("check: %v\n%s", err, out.String())
	}
	for _, want := range []string{
		"BLOCKED 200 cloudburrow-x-control-plane EGRESS refused-tcp 44.208.254.194:443 packets 2 pod default/p container c",
		"GOOGLE 201 cloudburrow-x-control-plane EGRESS refused-tcp 142.250.80.10:443 packets 1 pod default/p container c",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("check printed no %q:\n%s", want, out.String())
		}
	}
}
