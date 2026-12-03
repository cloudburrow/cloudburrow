package dns

import (
	"regexp"
	"strings"
)

// resourceRecordSets.list's filter (#2350, round 6): "Your filter
// expression must conform to AIP-160 and you must specify a domain in the
// name field. Optionally, you can include the type field to filter records
// by type. You can also include the has_suffix function to view records
// that match by domain suffix. Examples: `name`="example.com." *
// `name`="example.com." AND type="A" * `name`=`has_suffix`("example.com.")
// * `name`=`has_suffix`("example.com.") AND type="A"" (the v1 discovery
// document, read 2026-12-02). Those are the forms served: a name, exact or
// by suffix, and at most one type, joined by AND; anything else, and a
// filter without a name, is 400 invalid (the refusal's text UNVERIFIED,
// re-read 2026-12-02: https://docs.cloud.google.com/dns/docs/records,
// which gives none).

type rrFilter struct {
	name, typ string
	suffix    bool
}

var (
	rrFilterAnd   = regexp.MustCompile(`\s+AND\s+`)
	rrFilterTerm  = regexp.MustCompile("^`?(name|type)`?\\s*=\\s*(.+)$")
	rrFilterQuote = regexp.MustCompile(`^"([^"]*)"$`)
	rrFilterSufx  = regexp.MustCompile("^`?has_suffix`?\\s*\\(\\s*\"([^\"]*)\"\\s*\\)$")
)

func parseRRFilter(filter string) (rrFilter, error) {
	bad := invalidValue("parameters.filter", filter)
	var f rrFilter
	seen := map[string]bool{}
	for _, term := range rrFilterAnd.Split(strings.TrimSpace(filter), -1) {
		m := rrFilterTerm.FindStringSubmatch(strings.TrimSpace(term))
		if m == nil || seen[m[1]] {
			return f, bad
		}
		seen[m[1]] = true
		v := strings.TrimSpace(m[2])
		switch m[1] {
		case "name":
			if q := rrFilterQuote.FindStringSubmatch(v); q != nil {
				f.name = q[1]
			} else if q := rrFilterSufx.FindStringSubmatch(v); q != nil {
				f.name, f.suffix = q[1], true
			} else {
				return f, bad
			}
			if f.name == "" {
				return f, bad
			}
		case "type":
			q := rrFilterQuote.FindStringSubmatch(v)
			if q == nil || q[1] == "" {
				return f, bad
			}
			f.typ = strings.ToUpper(q[1])
		}
	}
	if f.name == "" {
		return f, bad
	}
	if !strings.HasSuffix(f.name, ".") {
		f.name += "."
	}
	return f, nil
}

// hasDomainSuffix is whether name is suffix or a name below it.
func hasDomainSuffix(name, suffix string) bool {
	n, sfx := strings.ToLower(name), strings.ToLower(suffix)
	return n == sfx || strings.HasSuffix(n, "."+sfx)
}
