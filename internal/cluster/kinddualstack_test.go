package cluster

import (
	"os"
	"strings"
	"testing"
)

// TestDualStackKindConfig2426 (#2426): an IPv4 and an IPv6 pod range make
// a dual-stack kind cluster (ipFamily dual, both Service ranges); an IPv4
// one alone leaves kind's IPv4 cluster.
func TestDualStackKindConfig2426(t *testing.T) {
	for _, c := range []struct {
		pods string
		dual bool
	}{{"10.4.0.0/14,fd00:10:244::/56", true}, {"10.4.0.0/14", false}} {
		path, err := WriteConfigPods(t.TempDir(), nil, c.pods)
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		cfg := string(b)
		if !strings.Contains(cfg, "  podSubnet: \""+c.pods+"\"\n") {
			t.Errorf("%s: no podSubnet in\n%s", c.pods, cfg)
		}
		dual := strings.Contains(cfg, "  ipFamily: dual\n") && strings.Contains(cfg, "  serviceSubnet: \"10.96.0.0/16,fd00:10:96::/112\"\n")
		if dual != c.dual || strings.Contains(cfg, "ipFamily") != c.dual {
			t.Errorf("%s: dual-stack %v, want %v:\n%s", c.pods, dual, c.dual, cfg)
		}
	}
}
