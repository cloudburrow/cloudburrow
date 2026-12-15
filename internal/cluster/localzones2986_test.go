package cluster

import (
	"strings"
	"testing"
)

// localZones2986 are internal/service/dns.LocalZones, which this package
// cannot import.
var localZones2986 = []string{"internal.", "invalid.", "test.", "example.", "onion.", "home.arpa.", "sql.goog.", "sql-psc.goog."}

// blockFor is the zone of the server block of corefile CoreDNS answers
// name from: the longest of its zones that name is in, "." for the main
// block.
func blockFor(corefile, name string) string {
	best := "."
	for z := range servedZones(corefile) {
		if (name == z || strings.HasSuffix(name, "."+z)) && len(z) > len(best) {
			best = z
		}
	}
	return best
}

// #2986: kind's two CoreDNS pods each load a new Corefile on their own,
// so for a few seconds after a private zone of an .internal name is made
// one has the zone's block and the other not. The other must still send
// the zone's names to Cloud DNS, with the asking pod's address, rather
// than answer them NXDOMAIN from the main block's template, or a VM's
// queries alternate between the zone's answer and NXDOMAIN
// (TestCloudDNSRound3FromVMs2350, main run 49494834870).
func TestANewInternalZoneReachesCloudDNSFromEveryCoreDNS2986(t *testing.T) {
	t.Parallel()
	const target = "192.168.65.254:9077"
	google, err := CorefileWithGoogle(kindCorefile)
	if err != nil {
		t.Fatal(err)
	}
	before := DNSForward{Zones: []string{"c.p1.internal.", "corp.example.com.", "google.internal."}, Target: target,
		Sealed: []string{"c.p1.internal.", "google.internal."}, Local: localZones2986}
	old, err := CorefileWithDNS(google, before)
	if err != nil {
		t.Fatal(err)
	}
	after := before
	after.Zones = append([]string{"rt2986.internal."}, before.Zones...)
	after.Sealed = append([]string{"rt2986.internal."}, before.Sealed...)
	cur, err := CorefileWithDNS(old, after)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		corefile, want string
	}{{old, "internal."}, {cur, "rt2986.internal."}} {
		z := blockFor(c.corefile, "wrr.rt2986.internal.")
		if z != c.want {
			t.Fatalf("wrr.rt2986.internal. is answered by the block of %q, want %q:\n%s", z, c.want, c.corefile)
		}
		b := sealedBlock(t, c.corefile, strings.TrimSuffix(z, "."))
		if !strings.Contains(b, "rewrite edns0 subnet set 32 128") || !strings.Contains(b, "forward . "+target+" {") ||
			strings.Contains(b, "resolv.conf") || strings.Contains(b, "template") {
			t.Errorf("the block of %s is not Cloud DNS's alone, with the pod's address:\n%s", z, b)
		}
	}
	// Every local zone has its block, once, even under Root; a private
	// zone of the same name as one gets no second block (CoreDNS loads no
	// Corefile that serves a zone twice); a name of another top-level
	// domain keeps the main block.
	root := after
	root.Root = true
	root.Zones = append([]string{"example.", "Internal."}, after.Zones...)
	for _, f := range []DNSForward{after, root} {
		got, err := CorefileWithDNS(google, f)
		if err != nil {
			t.Fatal(err)
		}
		for _, z := range localZones2986 {
			head := "\n" + strings.TrimSuffix(z, ".") + ":53 {\n"
			if n := strings.Count(strings.ToLower(got), head); n != 1 {
				t.Errorf("root %v: %d blocks of %s:\n%s", f.Root, n, z, got)
			}
		}
		if z := blockFor(got, "www.google.com."); z != "." {
			t.Errorf("root %v: www.google.com. is answered by the block of %q", f.Root, z)
		}
		if z := blockFor(got, "metadata.google.internal."); z != "google.internal." {
			t.Errorf("root %v: metadata.google.internal. is answered by the block of %q", f.Root, z)
		}
		if again, err := CorefileWithDNS(got, f); err != nil || again != got {
			t.Errorf("root %v: not idempotent (%v)", f.Root, err)
		}
	}
	// A Kubernetes Engine cluster's Corefile is left as it was without
	// Local, and nothing without a target.
	if got, _ := CorefileWithDNS(kindCorefile, DNSForward{Local: localZones2986}); strings.Contains(got, dnsBlockBegin) {
		t.Errorf("blocks without a target:\n%s", got)
	}
}
