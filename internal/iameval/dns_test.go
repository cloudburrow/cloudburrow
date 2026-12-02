package iameval

import (
	"slices"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/iamroles"
)

// TestDNSTable (#2350): every permission of Cloud DNS's table is in
// Google's index, and its paths name the resource they check.
func TestDNSTable(t *testing.T) {
	names := iamroles.Names()
	known := func(p string) bool { _, ok := slices.BinarySearch(names, p); return ok }
	for _, m := range append(append([]JSONMethod{}, DNSJSON...), DNSExtra...) {
		if !known(m.Permission) {
			t.Errorf("%s %s: %s is not in Google's permission index", m.Method, m.Pattern, m.Permission)
		}
	}
	for _, c := range []struct{ method, path, perm, resource string }{
		{"GET", "/dns/v1/projects/p/managedZones", "dns.managedZones.list", "projects/p"},
		{"POST", "/dns/v1/projects/p/managedZones/z/changes", "dns.changes.create", "projects/p/managedZones/z"},
		{"PATCH", "/dns/v1/projects/p/managedZones/z/rrsets/a.example./A", "dns.resourceRecordSets.update", "projects/p/managedZones/z"},
		{"POST", "/dns/v1/projects/p/managedZones/z:setIamPolicy", "dns.managedZones.setIamPolicy", "projects/p/managedZones/z"},
		{"GET", "/dns/v1/projects/p/managedZones/z/dnsKeys/1", "dns.dnsKeys.get", "projects/p/managedZones/z"},
		{"POST", "/dns/v1/projects/p/locations/us-central1/outboundEndpoints", "dns.outboundEndpoints.create", "projects/p"},
		{"POST", "/dns/v1/projects/p/locations/us-central1/operations/o:cancel", "dns.operations.cancel", "projects/p"},
		{"GET", "/dns/v1/projects/p/responsePolicies/r/rules/x", "dns.responsePolicyRules.get", "projects/p"},
	} {
		perm, res, ok := MatchJSON(DNSJSON, c.method, c.path)
		if !ok || perm != c.perm || res != c.resource {
			t.Errorf("%s %s: %s %s %v, want %s %s", c.method, c.path, perm, res, ok, c.perm, c.resource)
		}
	}
	if m := DNSIAMTest.FindStringSubmatch("/dns/v1/projects/p/managedZones/z:testIamPermissions"); m == nil || m[1] != "projects/p/managedZones/z" {
		t.Errorf("testIamPermissions: %v", m)
	}
}
