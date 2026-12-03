package cluster

import (
	"os"
	"strings"
	"testing"
)

// TestNodePodRanges2485: a dual-stack cluster whose nodes CloudBurrow
// gives their pod ranges has the node IPAM off and the subnet's /64 as
// its IPv6 pod range; a node's pods take the second /112 of its /96, the
// control plane the first of the cluster's, and a node the next free
// IPv4 /24.
func TestNodePodRanges2485(t *testing.T) {
	g := &GKE{Dir: t.TempDir()}
	path, err := WriteConfigOptions(g.Dir+"/k", ConfigOptions{PodSubnet: "10.4.0.0/14,2600:1900:4000:1:0:3::/96", NodePodRanges: true})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	cfg := string(b)
	if !strings.Contains(cfg, `podSubnet: "10.4.0.0/14,2600:1900:4000:1::/64"`) || !strings.Contains(cfg, nodePodRangesArg) || strings.Contains(cfg, "node-cidr-mask-size-ipv6") {
		t.Fatalf("config:\n%s", cfg)
	}
	if v4, v6, ok := g.assignsPodRanges("k"); !ok || v4 != "10.4.0.0/14" || v6 != "2600:1900:4000:1::/64" {
		t.Errorf("assignsPodRanges %q %q %v", v4, v6, ok)
	}
	if got, _ := nodePodIPv6("2600:1900:4000:1:0:5::/96"); got != "2600:1900:4000:1:0:5:1:0/112" {
		t.Errorf("node pods' range %s", got)
	}
	if got, _ := controlPlanePodIPv6("2600:1900:4000:1:0:3::/96"); got != "2600:1900:4000:1:0:3::/112" {
		t.Errorf("control plane's range %s", got)
	}
	if got, _ := freeIPv6PodRange("2600:1900:4000:1:0:3::/96", []string{"2600:1900:4000:1:0:3::/112", "2600:1900:4000:1:0:3:1:0/112"}); got != "2600:1900:4000:1:0:3:2:0/112" {
		t.Errorf("free /112 %s", got)
	}
	if got, _ := freeIPv4PodRange("10.4.0.0/14", []string{"10.4.0.0/24", "10.4.1.0/24", "2600:1900:4000:1:0:3::/112"}); got != "10.4.2.0/24" {
		t.Errorf("free /24 %s", got)
	}
	plain, _ := WriteConfigOptions(g.Dir+"/p", ConfigOptions{PodSubnet: "10.4.0.0/14,2600:1900:4000:1:0:3::/96"})
	b, _ = os.ReadFile(plain)
	if strings.Contains(string(b), nodePodRangesArg) {
		t.Errorf("node IPAM off without NodePodRanges")
	}
}
