package gke

import (
	"net/netip"
	"testing"

	"cloud.google.com/go/container/apiv1/containerpb"
)

// TestServicesIPv6Range2483: a dual-stack cluster's Services take a /112
// of Google's 2600:2d00:0:4::/64, stable for the cluster, another
// cluster's another.
func TestServicesIPv6Range2483(t *testing.T) {
	c := &containerpb.Cluster{Name: "one"}
	got := servicesIPv6Range(c, "proj", "us-central1-a")
	p, err := netip.ParsePrefix(got)
	if err != nil || p.Bits() != 112 || !netip.MustParsePrefix(googleServicesIPv6).Contains(p.Addr()) || p.Masked() != p {
		t.Fatalf("range %q, want a /112 of %s", got, googleServicesIPv6)
	}
	if again := servicesIPv6Range(c, "proj", "us-central1-a"); again != got {
		t.Errorf("range %s then %s", got, again)
	}
	if other := servicesIPv6Range(&containerpb.Cluster{Name: "two"}, "proj", "us-central1-a"); other == got {
		t.Errorf("two clusters share %s", got)
	}
}
