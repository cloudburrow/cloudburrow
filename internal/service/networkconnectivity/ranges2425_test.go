package networkconnectivity

import (
	"net/netip"
	"testing"
)

// TestSmallestFitting (#2425): FIRST_SMALLEST_FITTING takes the first
// /26 of the smallest free block that holds one. In 10.0.0.0/22 with
// 10.0.0.0/24 and 10.0.2.0/25 used, the free blocks are 10.0.1.0/24,
// 10.0.2.128/25 and 10.0.3.0/24: FIRST_AVAILABLE's 10.0.1.0/26 is in a
// /24, 10.0.2.128/26 in the /25.
func TestSmallestFitting(t *testing.T) {
	used := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24"), netip.MustParsePrefix("10.0.2.0/25")}
	var free []netip.Prefix
	for _, c := range []string{"10.0.1.0/26", "10.0.1.64/26", "10.0.1.128/26", "10.0.1.192/26", "10.0.2.128/26", "10.0.2.192/26", "10.0.3.0/26"} {
		free = append(free, netip.MustParsePrefix(c))
	}
	if got := smallestFitting(free, used, []string{"10.0.0.0/22"}); got.String() != "10.0.2.128/26" {
		t.Fatalf("smallestFitting = %s, want 10.0.2.128/26", got)
	}
	// Nothing used: the target's first.
	if got := smallestFitting(free[:1], nil, []string{"10.0.0.0/22"}); got.String() != "10.0.1.0/26" {
		t.Fatalf("one candidate: %s", got)
	}
}
