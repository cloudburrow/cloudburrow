package cluster

import (
	"strings"
	"testing"
)

// instanceForward2986 is what the instance's cluster's CoreDNS is given
// while the zones of zones exist (cmd/cloudburrow, reconcile).
func instanceForward2986(target string, zones []string) DNSForward {
	return InstanceDNSForward(target)
}

// blockOf is the server block of corefile CoreDNS answers name from (the
// longest of its zones that name is in), and that block's text.
func blockOf(t *testing.T, corefile, name string) (string, string) {
	t.Helper()
	best := "."
	for z := range servedZones(corefile) {
		if (name == z || strings.HasSuffix(name, "."+z)) && len(z) > len(best) {
			best = z
		}
	}
	head := strings.TrimSuffix(best, ".") + ":53 {"
	if best == "." {
		head = ".:53 {"
	}
	lines := strings.Split(corefile, "\n")
	for i, l := range lines {
		if strings.TrimSpace(l) != head {
			continue
		}
		for j := i + 1; j < len(lines); j++ {
			if lines[j] == "}" {
				return best, strings.Join(lines[i:j+1], "\n")
			}
		}
	}
	t.Fatalf("no block of %s in\n%s", best, corefile)
	return "", ""
}

// #2986: kind's two CoreDNS pods each load a rewritten Corefile on their
// own, a few seconds apart, so right after a private zone is made one pod
// may run the Corefile from before the zone and the other the one from
// after. Both must answer the zone's names the same way: from Cloud DNS,
// with the asking pod's address, never from the node's resolver before
// Cloud DNS says REFUSED, never from a template, and without a cached
// denial of a name asked before the change. With one block per zone, the
// pod without the zone's block answered an .internal name NXDOMAIN from
// the main block's template and any other name (corp.) from the node's
// resolver, while the other answered the zone's records
// (TestCloudDNSRound3FromVMs2350, main run 49494834870).
func TestANewPrivateZoneIsAnsweredAlikeByEveryCoreDNS2986(t *testing.T) {
	t.Parallel()
	const target = "192.168.65.254:9077"
	google, err := CorefileWithGoogle(kindCorefile136)
	if err != nil {
		t.Fatal(err)
	}
	old := []string{"c.p1.internal.", "google.internal.", "pub.example.com."}
	before, err := CorefileWithDNS(google, instanceForward2986(target, old))
	if err != nil {
		t.Fatal(err)
	}
	for _, zone := range []string{"rt2986.internal.", "corp.", "corp2986.example.com."} {
		after, err := CorefileWithDNS(before, instanceForward2986(target, append([]string{zone}, old...)))
		if err != nil {
			t.Fatal(err)
		}
		name := "wrr." + zone
		for _, c := range []struct{ which, corefile string }{{"before", before}, {"after", after}} {
			z, b := blockOf(t, c.corefile, name)
			first := strings.Index(b, "forward . ")
			if first < 0 || !strings.HasPrefix(b[first:], "forward . "+target+" ") || strings.Contains(strings.SplitN(b[first:], "\n", 2)[0], "resolv.conf") {
				t.Errorf("%s, the Corefile from %s the zone: its block %q asks the node's resolver with Cloud DNS, or not Cloud DNS first:\n%s", name, c.which, z, b)
				continue
			}
			if !strings.Contains(b[:first], "rewrite edns0 subnet set 32 128") {
				t.Errorf("%s, %s: its block %q does not mark the query with the pod's address:\n%s", name, c.which, z, b)
			}
			if rest := b[first:]; strings.Contains(rest, "/etc/resolv.conf") && !strings.Contains(rest, "next REFUSED") {
				t.Errorf("%s, %s: its block %q asks the node's resolver on a failed exchange:\n%s", name, c.which, z, b)
			}
			if strings.Contains(b, "rcode NXDOMAIN") && strings.Contains(b, "template ANY ANY internal ") {
				t.Errorf("%s, %s: its block %q answers .internal names NXDOMAIN itself:\n%s", name, c.which, z, b)
			}
			if strings.Contains(b, "cache ") && !deniesUncached(b) {
				t.Errorf("%s, %s: its block %q caches Cloud DNS's denials:\n%s", name, c.which, z, b)
			}
		}
	}
	// The cluster's own names stay the cluster's, and the Corefile is
	// rewritten to itself.
	if z, _ := blockOf(t, before, "metadata.google.internal."); z != "google.internal." {
		t.Errorf("metadata.google.internal. is answered by the block of %q", z)
	}
	if !strings.Contains(before, "kubernetes cluster.local") {
		t.Errorf("no kubernetes plugin:\n%s", before)
	}
	if again, err := CorefileWithDNS(before, instanceForward2986(target, old)); err != nil || again != before {
		t.Errorf("not idempotent (%v):\n%s", err, again)
	}
}

// deniesUncached is whether block's cache caches no denial: its last
// "disable denial" line (the one CoreDNS keeps) names no zone, so every
// zone's.
func deniesUncached(block string) bool {
	last := ""
	for _, l := range strings.Split(block, "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == "disable" && f[1] == "denial" {
			last = strings.Join(f[2:], " ")
			if i := strings.Index(last, "#"); i >= 0 {
				last = last[:i]
			}
			last = strings.TrimSpace(last)
			if last == "" {
				last = "."
			}
		}
	}
	return last == "."
}

// The main block's cache of kind's Corefile in either form, alone or a
// block, caches no denial under Root, and is restored as it was without.
func TestRootCachesNoDenial2986(t *testing.T) {
	t.Parallel()
	for name, base := range map[string]string{"kind 1.36": kindCorefile136, "kind 0.31": kindCorefile} {
		root, err := CorefileWithDNS(base, InstanceDNSForward("10.96.0.1:9053"))
		if err != nil {
			t.Fatal(err)
		}
		if _, b := blockOf(t, root, "x.corp."); !deniesUncached(b) {
			t.Errorf("%s: the main block caches denials:\n%s", name, b)
		}
		undone, err := CorefileWithDNS(root, DNSForward{Target: "10.96.0.1:9053"})
		if err != nil {
			t.Fatal(err)
		}
		plain, _ := CorefileWithDNS(base, DNSForward{Target: "10.96.0.1:9053"})
		if undone != plain || strings.Contains(undone, rootTag) {
			t.Errorf("%s: undone:\n%s\nwant\n%s", name, undone, plain)
		}
	}
}
