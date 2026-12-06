package cluster

import (
	"os"
	"strings"
	"testing"
)

// TestServiceSubnetKindConfig2546 (#2546): a Kubernetes Engine cluster's
// Services range is kind's serviceSubnet, alone in a single-stack
// cluster and first of the two in a dual-stack one; none keeps kind's.
func TestServiceSubnetKindConfig2546(t *testing.T) {
	for _, c := range []struct{ pods, svc, want string }{
		{"10.4.0.0/14", "34.118.224.0/20", "  serviceSubnet: \"34.118.224.0/20\"\n"},
		{"10.4.0.0/14,fd00:10:244::/56", "10.210.0.0/20", "  serviceSubnet: \"10.210.0.0/20,fd00:10:96::/112\"\n"},
		{"10.4.0.0/14", "", ""},
	} {
		path, err := WriteConfigOptions(t.TempDir(), ConfigOptions{PodSubnet: c.pods, ServiceSubnet: c.svc})
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		cfg := string(b)
		if c.want == "" {
			if strings.Contains(cfg, "serviceSubnet") {
				t.Errorf("%s: a serviceSubnet without one:\n%s", c.pods, cfg)
			}
			continue
		}
		if !strings.Contains(cfg, c.want) || strings.Count(cfg, "serviceSubnet") != 1 {
			t.Errorf("%s %s: want %q in\n%s", c.pods, c.svc, c.want, cfg)
		}
	}
}
