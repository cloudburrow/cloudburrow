package cluster

import (
	"os"
	"strings"
	"testing"
)

// TestDualStackNodeNetsAndServices2483: a dual-stack node's IPv6 pod
// range is read from podCIDRs, and a dual-stack kind's Services take the
// cluster's IPv6 range.
func TestDualStackNodeNetsAndServices2483(t *testing.T) {
	n := parseNodeNets("gke-a-p-1|p|us-central1-a|10.4.1.0/24|172.18.0.5 fc00:f853::5|10.4.1.0/24 2600:1900:4000:1::/112\n" +
		"gke-b-p-1|p|us-central1-a|10.8.1.0/24|172.18.0.6\n")
	if len(n) != 2 || n[0].PodCIDR6 != "2600:1900:4000:1::/112" || n[0].IP != "172.18.0.5" || n[1].PodCIDR6 != "" {
		t.Fatalf("nodes %+v", n)
	}
	dir := t.TempDir()
	path, err := WriteConfigOptions(dir, ConfigOptions{PodSubnet: "10.4.0.0/14,2600:1900:4000:1::/96", ServiceSubnetIPv6: "2600:2d00:0:4:1:2::/112"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := string(b)
	if !strings.Contains(cfg, "  serviceSubnet: \"10.96.0.0/16,2600:2d00:0:4:1:2::/112\"\n") {
		t.Errorf("config lacks the Services' IPv6 range:\n%s", cfg)
	}
}
