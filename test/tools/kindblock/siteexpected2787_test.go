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

// A test's own public-looking site host, listed with its window (#2787):
// its connection lines, from any pod and to any port, are EXPECTED within
// the window only; a DNS line, another address, or a Google address never.
func TestExpectedSiteHostWindow2787(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "expected"), []byte(strings.Join([]string{
		"to 11.0.74.10 100 200",
		"to 8.8.8.8 100 200",         // a Google address: ignored
		"to 169.254.169.254 100 200", // the metadata server's: ignored
		"to 11.0.73.0/24 100 200",    // a prefix: not taken, the host only
		"to 11.0.75.10 100",          // no window: not taken
	}, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ex := expectations(dir)
	if len(ex) != 1 || ex[0].dst.String() != "11.0.74.10" || ex[0].since != 100 || ex[0].to != 200 {
		t.Fatalf("expectations = %+v, want the site host's alone", ex)
	}
	for line, want := range map[string]bool{
		"150 cloudburrow-ci-control-plane EGRESS tcp 11.0.74.10:80 from 10.244.0.35":                          true,
		"150 cloudburrow-ci-gke-x-1 EGRESS tcp 11.0.74.10:9000 from 10.0.0.5":                                 true,
		"150 n EGRESS udp 11.0.74.10:53 from 10.244.0.9":                                                      true,
		"150 n EGRESS refused-tcp 11.0.74.10:80 packets 3 pod default/cli container c from 10.244.0.35":       true,
		"150 n EGRESS refused-icmp 11.0.74.10 packets 1 the node from 172.18.0.2":                             true,
		"100 n EGRESS tcp 11.0.74.10:80 from 10.244.0.35":                                                     true, // the window's ends
		"200 n EGRESS tcp 11.0.74.10:80 from 10.244.0.35":                                                     true,
		"99 n EGRESS tcp 11.0.74.10:80 from 10.244.0.35":                                                      false, // before the test
		"201 n EGRESS tcp 11.0.74.10:80 from 10.244.0.35":                                                     false, // after it
		"150 n EGRESS tcp 11.0.74.11:80 from 10.244.0.35":                                                     false, // the site's other address
		"150 n EGRESS tcp 11.0.73.10:80 from 10.244.0.35":                                                     false,
		"150 n EGRESS tcp 8.8.8.8:443 from 10.244.0.35":                                                       false,
		"150 n EGRESS tcp 169.254.169.254:80 from 10.244.0.35":                                                false,
		"150 n EGRESS dns 11.0.74.10 type 1 from 10.244.0.35":                                                 false,
		"150 n EGRESS dns web.onprem.example type 1 from 10.244.0.35":                                         false,
		"150 n NOTEGRESS tcp 11.0.74.10:80 from 10.244.0.35":                                                  false,
		fmt.Sprintf("150 n EGRESS tcp [%s]:80 from 10.244.0.35", "2001:db8::1"):                               false,
		"150 n EGRESS refused-tcp 11.0.74.10:80 packets 3 pod default/cli container c from 10.244.0.35 extra": true,
	} {
		if got := expected(line, ex); got != want {
			t.Errorf("expected(%q) = %v, want %v", line, got, want)
		}
	}
}

// A "to" line never hides a Google line, whatever address it names: check
// still prints GOOGLE and fails.
func TestCheckSiteHostNeverHidesGoogle2787(t *testing.T) {
	dir := t.TempDir()
	write := func(name, s string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("egress.log", strings.Join([]string{
		"150 cloudburrow-x-gke-a-1 EGRESS tcp 11.0.73.10:80 from 10.0.0.5",
		"151 cloudburrow-x-control-plane EGRESS tcp 11.0.74.10:80 from 10.244.0.35",
		"152 cloudburrow-x-control-plane EGRESS tcp 8.8.8.8:443 from 10.244.0.35",
		"153 cloudburrow-x-control-plane EGRESS tcp 11.0.74.11:80 from 10.244.0.35",
		"900 cloudburrow-x-control-plane EGRESS tcp 11.0.74.10:80 from 10.244.0.35",
	}, "\n")+"\n")
	write("expected", "to 11.0.73.10 100 200\nto 11.0.74.10 100 200\nto 8.8.8.8 100 200\n")
	write("kindblock.log", "")
	var out bytes.Buffer
	t.Setenv("PATH", "") // no docker
	err := check(context.Background(), "cloudburrow-x", dir, &out)
	if err == nil || !strings.Contains(err.Error(), "attempts to reach a Google host") {
		t.Fatalf("check: %v, want it to fail on the Google line:\n%s", err, out.String())
	}
	for _, want := range []string{
		"EXPECTED 150 cloudburrow-x-gke-a-1 EGRESS tcp 11.0.73.10:80",
		"EXPECTED 151 cloudburrow-x-control-plane EGRESS tcp 11.0.74.10:80",
		"GOOGLE 152 cloudburrow-x-control-plane EGRESS tcp 8.8.8.8:443",
		"BLOCKED 153 cloudburrow-x-control-plane EGRESS tcp 11.0.74.11:80",
		"BLOCKED 900 cloudburrow-x-control-plane EGRESS tcp 11.0.74.10:80",
		"2 BLOCKED, 2 EXPECTED, 1 GOOGLE",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("check printed no %q:\n%s", want, out.String())
		}
	}
}

// podRoutes: a Cloud Run pod's route to its gateway pod (#2787), as
// cmd/cloudburrow/computerunegress.go writes it under ALL_TRAFFIC, lets
// the site's public prefix by for that pod and that veth only; never the
// default route, a private, documentation or Google prefix, one via
// another node (eth0) or a non-pod next hop, or a pod outside the cluster.
func TestPodRoutesFollowAGatewayPod2787(t *testing.T) {
	out := strings.Join([]string{
		"0:	from all lookup local",
		"1789:	from 10.244.0.35 lookup 17950",
		"1789:	from 10.244.0.36 lookup 17950",
		"1789:	from 172.18.0.9 lookup 17950", // not a pod
		"1789:	from 10.244.0.40 lookup 17951",
		"32766:	from all lookup main",
		"32767:	from all lookup default",
		"table 17950",
		"throw 10.244.0.0/16",
		"throw 172.18.0.0/16",
		"10.74.1.0/24 via 10.244.0.50 dev veth1a2b onlink",
		"11.0.74.0/24 via 10.244.0.50 dev veth1a2b onlink",
		"203.0.113.0/24 via 10.244.0.50 dev veth1a2b onlink",
		"8.8.8.0/24 via 10.244.0.50 dev veth1a2b onlink",
		"0.0.0.0/1 via 10.244.0.50 dev veth1a2b onlink",
		"default via 10.244.0.50 dev veth1a2b onlink",
		"table 17951",
		"11.0.75.0/24 via 10.244.1.7 dev eth0 onlink",      // the gateway on another node
		"11.0.76.0/24 via 172.18.0.1 dev veth9 onlink",     // not a pod
		"11.0.77.0/24 via 10.244.0.51 dev veth3c4d onlink", // this one
	}, "\n")
	got := podRoutes(out, []string{"10.244.0.0/16", "10.96.0.0/16"})
	var s []string
	for _, r := range got {
		s = append(s, r.src+" "+r.dst+" "+r.dev)
	}
	want := []string{
		"10.244.0.35 11.0.74.0/24 veth1a2b",
		"10.244.0.36 11.0.74.0/24 veth1a2b",
		"10.244.0.40 11.0.77.0/24 veth3c4d",
	}
	if strings.Join(s, "\n") != strings.Join(want, "\n") {
		t.Fatalf("podRoutes = %q, want %q", s, want)
	}
	if got := podRoutes("1789:	from 10.244.0.35 lookup 17950\n", []string{"10.244.0.0/16"}); len(got) != 0 {
		t.Fatalf("podRoutes without the table = %v", got)
	}
}
