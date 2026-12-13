package cluster

import (
	"strings"
	"testing"
)

// resolvForwards are the forward directives of corefile that name the
// node's resolver, each with the lines inside its braces.
func resolvForwards(corefile string) [][]string {
	var out [][]string
	lines := strings.Split(corefile, "\n")
	for i := 0; i < len(lines); i++ {
		l := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(l, "forward . ") || !strings.Contains(l, "resolv.conf") {
			continue
		}
		var body []string
		for i++; i < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[i]), "}"); i++ {
			body = append(body, strings.TrimSpace(lines[i]))
		}
		out = append(out, body)
	}
	return out
}

// maxFails0 reports whether a forward's body turns its health check off,
// exactly once.
func maxFails0(body []string) bool {
	n := 0
	for _, l := range body {
		if f := strings.Fields(l); len(f) >= 1 && f[0] == "max_fails" {
			if len(f) < 2 || f[1] != "0" {
				return false
			}
			n++
		}
	}
	return n == 1
}

// TestNoUpstreamHealthCheck2765 (#2765): no forward of the cluster's
// CoreDNS to the node's resolver health-checks it, whichever rewrites made
// the Corefile and in whichever order, so a failed exchange sends no
// ". IN NS" query off the machine: kind's own forward, a Root forward
// (Cloud DNS first) and a Kubernetes Engine cluster's (next REFUSED), and
// the node DNS server's. Each rewrite stays idempotent, and undoing Root
// leaves kind's forward with its one max_fails line.
func TestNoUpstreamHealthCheck2765(t *testing.T) {
	t.Parallel()
	check := func(name, corefile string, want int) {
		t.Helper()
		fw := resolvForwards(corefile)
		if len(fw) != want {
			t.Fatalf("%s: %d forwards to the node's resolver, want %d:\n%s", name, len(fw), want, corefile)
		}
		for _, body := range fw {
			if !maxFails0(body) {
				t.Errorf("%s: a forward to the node's resolver without exactly one max_fails 0: %q\n%s", name, body, corefile)
			}
		}
	}

	google, err := CorefileWithGoogle(kindCorefile136)
	if err != nil {
		t.Fatal(err)
	}
	check("CorefileWithGoogle", google, 1)
	if want := "    forward . /etc/resolv.conf {\n        max_fails 0 " + upstreamTag + "\n       max_concurrent 1000\n    }\n"; !strings.Contains(google, want) {
		t.Errorf("kind's forward is not %q:\n%s", want, google)
	}
	if again, err := CorefileWithGoogle(google); err != nil || again != google {
		t.Errorf("a second rewrite changed it (%v):\n%s", err, again)
	}

	zones := DNSForward{Zones: []string{"corp.example."}, Target: "10.96.0.20:53"}
	withDNS, err := CorefileWithDNS(google, zones)
	if err != nil {
		t.Fatal(err)
	}
	check("CorefileWithDNS", withDNS, 2)
	if again, _ := CorefileWithGoogle(withDNS); again != withDNS {
		t.Errorf("CorefileWithGoogle after CorefileWithDNS changed it:\n%s", again)
	}

	for _, f := range []DNSForward{
		{Zones: []string{"corp.internal."}, Target: "192.168.65.254:9077", Root: true},
		{Zones: []string{"corp.internal."}, Target: "192.168.65.254:9077", View: "gke=k", Root: true},
		{Zones: []string{"corp.internal."}, Target: "192.168.65.254:9077", View: "gke=k"},
	} {
		for _, base := range []string{kindCorefile, google} {
			got, err := CorefileWithDNS(base, f)
			if err != nil {
				t.Fatal(err)
			}
			check("CorefileWithDNS "+f.View, got, 2)
			if f.Root && strings.Contains(got, upstreamTag) {
				t.Errorf("Root's forward kept kind's max_fails line:\n%s", got)
			}
			if again, _ := CorefileWithDNS(got, f); again != got {
				t.Errorf("not idempotent:\n%s", again)
			}
			if again, _ := CorefileWithGoogle(got); strings.Count(again, "max_fails 0 "+upstreamTag) > 1 {
				t.Errorf("CorefileWithGoogle repeated the line:\n%s", again)
			}
			undo := f
			undo.Root, undo.Zones = false, nil
			undone, err := CorefileWithDNS(got, undo)
			if err != nil {
				t.Fatal(err)
			}
			check("Root undone", undone, 1)
			if strings.Contains(undone, rootTag) {
				t.Errorf("Root not undone:\n%s", undone)
			}
		}
	}

	node, err := NodeDNSCorefile(NodeDNS{Addr: "169.254.20.10", View: "gke=kind-c1", Target: "172.18.0.1:20053"})
	if err != nil {
		t.Fatal(err)
	}
	check("NodeDNSCorefile", node, 1)
}
