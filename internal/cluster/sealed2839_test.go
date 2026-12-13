package cluster

import (
	"strings"
	"testing"
)

// sealedBlock is zone's server block of corefile.
func sealedBlock(t *testing.T, corefile, zone string) string {
	t.Helper()
	i := strings.Index(corefile, "\n"+zone+":53 {\n")
	if i < 0 {
		t.Fatalf("no block for %s:\n%s", zone, corefile)
	}
	rest := corefile[i+1:]
	j := strings.Index(rest, "\n}\n")
	return rest[:j+3]
}

// #2839: a Sealed zone's block asks Cloud DNS alone, never the node's
// resolver, for the instance's CoreDNS and a Kubernetes Engine cluster's;
// another zone's block keeps the node's resolver after Cloud DNS.
func TestSealedZonesNeverAskTheNodesResolver2839(t *testing.T) {
	t.Parallel()
	for _, view := range []string{"", "cloudburrow-gke:cloudburrow-gke-abc"} {
		f := DNSForward{Zones: []string{"c.p1.internal.", "5.128.10.in-addr.arpa.", "corp.example.com."},
			Target: "10.96.0.1:9053", View: view, Root: view != "",
			Sealed: []string{"c.p1.internal.", "5.128.10.in-addr.arpa."}}
		got, err := CorefileWithDNS(kindCorefile, f)
		if err != nil {
			t.Fatal(err)
		}
		for _, z := range []string{"c.p1.internal", "5.128.10.in-addr.arpa"} {
			b := sealedBlock(t, got, z)
			if strings.Contains(b, "resolv.conf") || !strings.Contains(b, "forward . 10.96.0.1:9053 {") ||
				!strings.Contains(b, "force_tcp") || strings.Contains(b, "next ") {
				t.Errorf("view %q: %s's block is not Cloud DNS's alone:\n%s", view, z, b)
			}
		}
		if b := sealedBlock(t, got, "corp.example.com"); !strings.Contains(b, "/etc/resolv.conf") {
			t.Errorf("view %q: an unsealed zone lost the node's resolver:\n%s", view, b)
		}
		if again, err := CorefileWithDNS(got, f); err != nil || again != got {
			t.Errorf("view %q: not idempotent (%v):\n%s", view, err, again)
		}
	}
}
