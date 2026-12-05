package gke

import (
	"testing"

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
