package dns

import "strings"

// Names Google's resolver answers inside the VPC, or that public DNS
// answers NXDOMAIN without asking anyone outside, answered NXDOMAIN here
// when nothing of Cloud DNS's (a zone, a response policy, internal DNS, a
// public zone) answers them (#2755). Without it a cluster's CoreDNS, told
// nothing, asked its node's resolver, and the name left the machine (main
// run 49052439799, behind the kind nodes' egress block: crossservice's
// db.NET.internal, served's search walk into c.PROJECT.internal,
// sqlreplicas' sql.goog names and the pods' PTR lookups).
//
//   - RFC 1918's reverse zones: "Any PTR queries for 1.1.1.10.in-addr.arpa.
//     are answered by the more specific 10.in-addr.arpa. internal DNS
//     zone" (docs.cloud.google.com/dns/docs/zones/zones-overview, read
//     2026-12-13); only non-RFC 1918 addresses' go to the internet
//     ("By default, Cloud DNS forwards requests for PTR records of non-RFC
//     1918 addresses through the public internet", managed-reverse-lookup-
//     zones). An address no VM holds has no record there: NXDOMAIN.
//   - .internal: Compute Engine's internal DNS (c.PROJECT.internal, and
//     google.internal) and the names tests give their VPCs' zones; ICANN
//     reserved the top-level domain for private use (2024), so the root
//     never delegates it. Whether Google's resolver sends a .internal name
//     of no zone to public DNS at all is UNVERIFIED (compute/docs/internal-
//     dns, re-read 2026-12-13, does not say); the answer is NXDOMAIN either
//     way.
//   - RFC 6761's special-use invalid, test and example, RFC 7686's onion
//     and RFC 8375's home.arpa: never delegated, NXDOMAIN from the root.
//   - sql.goog and sql-psc.goog: a Cloud SQL instance's DNS names, whose
//     records live only in private zones of its networks ("create the DNS
//     record in a private DNS zone", sql/docs/postgres/configure-dns; "Cloud
//     SQL provisions a per-instance DNS record in all networks configured
//     with Private Service Connect auto-connections", configure-private-
//     service-connect). What public DNS answers for one is UNVERIFIED
//     (re-read 2026-12-13); NXDOMAIN is taken, as for a name that does not
//     exist.
//   - RFC 2606's example.com, example.net and example.org: their public
//     zones (IANA's) hold the domain and its www, and no other name.
//   - a top-level domain with a hyphen that is not an IDN's (xn--): the root
//     zone delegates no such name (ICANN's ASCII top-level domains are
//     letters only). A pod's search walk ends at one, a Service asked as
//     <service>.<namespace> (Knative's net-kourier-controller.knative-
//     serving).
//
// The same names are a cluster's CoreDNS's template (internal/cluster,
// localTemplate) and reverse block (ReverseZonesBlock), for the names it
// does not send to Cloud DNS.

// LocalZones are the zones whose every name LocalNXDomain answers,
// absolute and lower case.
var LocalZones = []string{"internal.", "invalid.", "test.", "example.", "onion.", "home.arpa.", "sql.goog.", "sql-psc.goog."}

// LocalNXDomain reports whether name (absolute or not, any case) is one
// that is answered NXDOMAIN when nothing of Cloud DNS's answers it.
func LocalNXDomain(name string) bool {
	n := strings.ToLower(strings.TrimSuffix(name, ".")) + "."
	if n == "." {
		return false
	}
	if rfc1918Reverse(n) != "" {
		return true
	}
	for _, z := range LocalZones {
		if n == z || strings.HasSuffix(n, "."+z) {
			return true
		}
	}
	for _, d := range []string{"example.com.", "example.net.", "example.org."} {
		if strings.HasSuffix(n, "."+d) && n != "www."+d {
			return true
		}
	}
	labels := strings.Split(strings.TrimSuffix(n, "."), ".")
	tld := labels[len(labels)-1]
	return strings.Contains(tld, "-") && !(len(tld) >= 4 && tld[2:4] == "--")
}
