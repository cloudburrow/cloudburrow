package main

import (
	"slices"
	"testing"
)

// #2839: Compute Engine's internal zones, RFC 1918's reverse zones and a
// private zone under .internal are sealed (Cloud DNS alone); a private
// zone of any other name keeps the node's resolver after Cloud DNS.
func TestSealedZones2839(t *testing.T) {
	t.Parallel()
	got := sealedZones([]string{"c.cb-test-1.internal.", "google.internal.", "5.128.10.in-addr.arpa.",
		"corp.internal.", "corp.acme.com.", "8.8.8.in-addr.arpa.", "."})
	want := []string{"c.cb-test-1.internal.", "google.internal.", "5.128.10.in-addr.arpa.", "corp.internal."}
	if !slices.Equal(got, want) {
		t.Errorf("sealedZones = %v, want %v", got, want)
	}
}
