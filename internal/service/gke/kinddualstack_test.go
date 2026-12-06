package gke

import (
	"net/netip"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	"cloud.google.com/go/container/apiv1/containerpb"
)

// TestKindPodRangeOfADualStackCluster2426 (#2426): a dual-stack cluster's
// kind cluster takes an IPv6 pod range after its IPv4 one; an IPv4
// cluster's, and one with no pod range, are unchanged.
func TestKindPodRangeOfADualStackCluster2426(t *testing.T) {
	dual := &containerpb.Cluster{IpAllocationPolicy: &containerpb.IPAllocationPolicy{StackType: containerpb.StackType_IPV4_IPV6}}
	if got := kindPodRange(dual, "10.4.0.0/14"); got != "10.4.0.0/14,"+DualStackPodIPv6Range {
		t.Errorf("dual-stack: %q", got)
	}
	if got := kindPodRange(dual, ""); got != "" {
		t.Errorf("no pod range: %q", got)
	}
	if got := kindPodRange(&containerpb.Cluster{}, "10.4.0.0/14"); got != "10.4.0.0/14" {
		t.Errorf("IPv4: %q", got)
	}
}

// TestPodIPv6RangeOfTheSubnet2481 (#2481): a dual-stack cluster whose
// subnet's IPv6 range is known takes a /96 of it, among the top 65536
// /96s of its first half (/65, the VMs' half: #2557), stable for the
// cluster.
func TestPodIPv6RangeOfTheSubnet2481(t *testing.T) {
	c := &containerpb.Cluster{Name: "dual", Location: "us-central1-a", IpAllocationPolicy: &containerpb.IPAllocationPolicy{
		StackType: containerpb.StackType_IPV4_IPV6, SubnetIpv6CidrBlock: "2600:1900:4000:7f3c::/64"}}
	got := kindPodRange(c, "10.4.0.0/14")
	v4, v6, _ := strings.Cut(got, ",")
	p, err := netip.ParsePrefix(v6)
	if v4 != "10.4.0.0/14" || err != nil || p.Bits() != 96 || !netip.MustParsePrefix("2600:1900:4000:7f3c:7fff::/80").Contains(p.Addr()) {
		t.Fatalf("pod ranges %q", got)
	}
	if again := kindPodRange(c, "10.4.0.0/14"); again != got {
		t.Errorf("not stable: %q then %q", got, again)
	}
	other := proto.Clone(c).(*containerpb.Cluster)
	other.Name = "dual-2"
	if kindPodRange(other, "10.4.0.0/14") == got {
		t.Errorf("two clusters share %q", got)
	}
}
