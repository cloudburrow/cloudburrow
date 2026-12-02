package iameval

import (
	"fmt"
	"regexp"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Cloud DNS's table (#2350, round 3): each v1 method served under
// /dns/v1/ with the permission its reference page names
// (https://docs.cloud.google.com/dns/docs/reference/rest/v1, and the
// permissions list of https://docs.cloud.google.com/dns/docs/access-control,
// read 2026-12-01), checked on the project, or on the managed zone for a
// zone's own methods and what is in it, so a binding on the zone (DNS
// Administrator or DNS Reader on one zone, dns/docs/zones/iam-per-resource-zones)
// applies. A change needs dns.changes.create and, by
// https://docs.cloud.google.com/dns/docs/access-control's table,
// dns.resourceRecordSets.create (DNSExtra); binding a private zone to a
// network's dns.networks.bindPrivateDNSZone is not checked
// (docs/gaps.md).

// dnsDeny is Cloud DNS's denial: 403 forbidden, "Forbidden" (UNVERIFIED,
// re-read 2026-12-01: no reference page quotes the text).
func dnsDeny(permission, resource string) error {
	return status.Error(codes.PermissionDenied, fmt.Sprintf("Forbidden: the caller does not have permission %s on %s", permission, resource))
}

// DNS is Cloud DNS's service.
var DNS = &Service{
	Name:              "dns.googleapis.com",
	Deny:              dnsDeny,
	Types:             map[string]string{"managedZones": "dns.googleapis.com/ManagedZone"},
	PolicyCollections: []string{"managedZones"},
}

// DNSIAMTest is the zone a managedZones.testIamPermissions call names.
var DNSIAMTest = regexp.MustCompile(`^/dns/v1/(projects/[^/]+/managedZones/[^/:]+):testIamPermissions$`)

// DNSJSON are Cloud DNS's methods by path; the group each pattern
// captures is the resource checked.
var DNSJSON = func() []JSONMethod {
	const p = `(projects/[^/]+)`
	const z = `(projects/[^/]+/managedZones/[^/:]+)`
	var out []JSONMethod
	add := func(method, pattern, permission string) {
		out = append(out, JSONMethod{Method: method, Pattern: regexp.MustCompile(`^/dns/v1/` + pattern + `$`), Permission: permission})
	}
	add("GET", p, "dns.projects.get")
	add("GET", p+`/managedZones`, "dns.managedZones.list")
	add("POST", p+`/managedZones`, "dns.managedZones.create")
	add("GET", z, "dns.managedZones.get")
	add("DELETE", z, "dns.managedZones.delete")
	add("PATCH", z, "dns.managedZones.update")
	add("PUT", z, "dns.managedZones.update")
	add("POST", z+`:getIamPolicy`, "dns.managedZones.getIamPolicy")
	add("POST", z+`:setIamPolicy`, "dns.managedZones.setIamPolicy")
	add("GET", z+`/changes`, "dns.changes.list")
	add("POST", z+`/changes`, "dns.changes.create")
	add("GET", z+`/changes/[^/]+`, "dns.changes.get")
	add("GET", z+`/rrsets`, "dns.resourceRecordSets.list")
	add("POST", z+`/rrsets`, "dns.resourceRecordSets.create")
	add("GET", z+`/rrsets/[^/]+/[^/]+`, "dns.resourceRecordSets.get")
	add("DELETE", z+`/rrsets/[^/]+/[^/]+`, "dns.resourceRecordSets.delete")
	add("PATCH", z+`/rrsets/[^/]+/[^/]+`, "dns.resourceRecordSets.update")
	add("GET", z+`/operations`, "dns.managedZoneOperations.list")
	add("GET", z+`/operations/[^/]+`, "dns.managedZoneOperations.get")
	add("GET", z+`/dnsKeys`, "dns.dnsKeys.list")
	add("GET", z+`/dnsKeys/[^/]+`, "dns.dnsKeys.get")
	for _, c := range []struct{ path, kind string }{{"policies", "policies"}, {"responsePolicies", "responsePolicies"}} {
		add("GET", p+`/`+c.path, "dns."+c.kind+".list")
		add("POST", p+`/`+c.path, "dns."+c.kind+".create")
		one := `(projects/[^/]+)/` + c.path + `/[^/]+`
		add("GET", one, "dns."+c.kind+".get")
		add("DELETE", one, "dns."+c.kind+".delete")
		add("PATCH", one, "dns."+c.kind+".update")
		add("PUT", one, "dns."+c.kind+".update")
	}
	rules := `(projects/[^/]+)/responsePolicies/[^/]+/rules`
	add("GET", rules, "dns.responsePolicyRules.list")
	add("POST", rules, "dns.responsePolicyRules.create")
	add("GET", rules+`/[^/]+`, "dns.responsePolicyRules.get")
	add("DELETE", rules+`/[^/]+`, "dns.responsePolicyRules.delete")
	add("PATCH", rules+`/[^/]+`, "dns.responsePolicyRules.update")
	add("PUT", rules+`/[^/]+`, "dns.responsePolicyRules.update")
	// The v1 locations (outbound endpoints are Preview): dns.locations.*,
	// dns.outboundEndpoints.* and dns.operations.*, on the project
	// (UNVERIFIED, re-read 2026-12-01: the reference pages do not list
	// them; DNS Administrator holds them).
	loc := `(projects/[^/]+)/locations`
	add("GET", loc, "dns.locations.list")
	add("GET", loc+`/[^/]+`, "dns.locations.get")
	add("GET", loc+`/[^/]+/outboundEndpoints`, "dns.outboundEndpoints.list")
	add("POST", loc+`/[^/]+/outboundEndpoints`, "dns.outboundEndpoints.create")
	add("GET", loc+`/[^/]+/outboundEndpoints/[^/]+`, "dns.outboundEndpoints.get")
	add("DELETE", loc+`/[^/]+/outboundEndpoints/[^/]+`, "dns.outboundEndpoints.delete")
	add("PATCH", loc+`/[^/]+/outboundEndpoints/[^/]+`, "dns.outboundEndpoints.update")
	add("GET", loc+`/[^/]+/operations`, "dns.operations.list")
	add("GET", loc+`/[^/]+/operations/[^/:]+`, "dns.operations.get")
	add("POST", loc+`/[^/]+/operations/[^/:]+:cancel`, "dns.operations.cancel")
	add("DELETE", loc+`/[^/]+/operations/[^/:]+`, "dns.operations.delete")
	return out
}()

// DNSExtra are the second permissions some of Cloud DNS's methods need,
// on the same resource: a change, a record set's creation and its update
// also need dns.changes.create or dns.resourceRecordSets.create
// (dns/docs/access-control, read 2026-12-01).
var DNSExtra = []JSONMethod{
	{Method: "POST", Pattern: regexp.MustCompile(`^/dns/v1/(projects/[^/]+/managedZones/[^/:]+)/changes$`), Permission: "dns.resourceRecordSets.create"},
	{Method: "POST", Pattern: regexp.MustCompile(`^/dns/v1/(projects/[^/]+/managedZones/[^/:]+)/rrsets$`), Permission: "dns.changes.create"},
	{Method: "PATCH", Pattern: regexp.MustCompile(`^/dns/v1/(projects/[^/]+/managedZones/[^/:]+)/rrsets/[^/]+/[^/]+$`), Permission: "dns.changes.create"},
	{Method: "DELETE", Pattern: regexp.MustCompile(`^/dns/v1/(projects/[^/]+/managedZones/[^/:]+)/rrsets/[^/]+/[^/]+$`), Permission: "dns.changes.create"},
}
