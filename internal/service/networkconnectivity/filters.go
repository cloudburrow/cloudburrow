package networkconnectivity

import (
	"net/netip"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
)

// Spoke filters (network-connectivity/docs/network-connectivity-center/
// concepts/spoke-filters-overview, re-read 2026-12-02). A VPC spoke's
// include export ranges and exclude export ranges, and a hybrid spoke's
// include import ranges, are each at most 16 unique, non-overlapping
// CIDRs. Include export ranges take the keywords ALL_PRIVATE_IPV4_RANGES
// (the default when none are given), ALL_IPV4_RANGES (0.0.0.0/0) and
// ALL_IPV6_RANGES (::/0); each exclude export range must fall wholly
// within the include ranges, and takes no keyword. A subnet range wholly
// within an include range and touching no exclude range is exported; one
// within an exclude range is not; a subnet range that partly overlaps an
// include range, or that is within one and partly overlaps an exclude
// range, is refused. Include import ranges take ALL_IPV4_RANGES and (not
// on a router appliance spoke) ALL_IPV6_RANGES, and default to nothing
// without site-to-site data transfer. The error wordings are UNVERIFIED
// (re-read 2026-12-02: the page gives the rules, not the messages).

// The system limits of the quotas page (network-connectivity-center/
// quotas, Limits, re-read 2026-12-03): include or exclude export CIDR
// ranges per VPC or producer VPC spoke, 16; include or exclude export or
// import CIDR ranges per hybrid spoke, 32. Each list is held to its
// limit (whether a VPC spoke's include and exclude lists count together
// is UNVERIFIED, 2026-12-03: the page names one limit for both).
const (
	maxFilterRanges       = 16
	maxHybridFilterRanges = 32
)

// privateIPv4 is ALL_PRIVATE_IPV4_RANGES: the private IPv4 ranges a VPC
// subnet may use (vpc/docs/subnets#valid-ranges, re-read 2026-12-02).
var privateIPv4 = []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "100.64.0.0/10", "192.0.0.0/24",
	"192.0.2.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4"}

// expandRanges is a filter's ranges as prefixes, its keywords expanded.
func expandRanges(l []string) []netip.Prefix {
	var out []netip.Prefix
	for _, r := range l {
		switch r {
		case "ALL_PRIVATE_IPV4_RANGES":
			for _, c := range privateIPv4 {
				out = append(out, netip.MustParsePrefix(c))
			}
		case "ALL_IPV4_RANGES":
			out = append(out, netip.MustParsePrefix("0.0.0.0/0"))
		case "ALL_IPV6_RANGES":
			out = append(out, netip.MustParsePrefix("::/0"))
		default:
			if p, err := netip.ParsePrefix(r); err == nil {
				out = append(out, p.Masked())
			}
		}
	}
	return out
}

// checkRangeList checks one filter list: field names it, keywords the
// keywords it takes.
func checkRangeList(field string, l []string, keywords ...string) error {
	return checkRangeListMax(field, l, maxFilterRanges, keywords...)
}

// checkRangeListMax is checkRangeList with at most limit ranges.
func checkRangeListMax(field string, l []string, limit int, keywords ...string) error {
	if len(l) > limit {
		return apierror.InvalidArgument("%s has %d ranges; at most %d are allowed", field, len(l), limit)
	}
	var seen []netip.Prefix
	for i, r := range l {
		var ps []netip.Prefix
		switch {
		case hasString(keywords, r):
			ps = expandRanges([]string{r})
		case strings.HasPrefix(r, "ALL_"):
			return apierror.InvalidArgument("%s[%d] %q is not a keyword %s takes", field, i, r, field)
		default:
			p, err := netip.ParsePrefix(r)
			if err != nil {
				return apierror.InvalidArgument("%s[%d] %q is not a CIDR range", field, i, r)
			}
			if p.Masked() != p {
				return apierror.InvalidArgument("%s[%d] %q has host bits set: use %s", field, i, r, p.Masked())
			}
			ps = []netip.Prefix{p}
		}
		for _, p := range ps {
			for _, q := range seen {
				if p.Overlaps(q) {
					return apierror.InvalidArgument("%s must be unique, non-overlapping ranges: %s overlaps %s", field, p, q)
				}
			}
		}
		seen = append(seen, ps...)
	}
	return nil
}

// checkExportFilters checks a VPC spoke's export filters against each
// other and against the network's subnet ranges.
func checkExportFilters(include, exclude []string, subnets []subnetRange) error {
	if err := checkRangeList("include_export_ranges", include, "ALL_PRIVATE_IPV4_RANGES", "ALL_IPV4_RANGES", "ALL_IPV6_RANGES"); err != nil {
		return err
	}
	if err := checkRangeList("exclude_export_ranges", exclude); err != nil {
		return err
	}
	inc, exc := effectiveIncludes(include), expandRanges(exclude)
	for _, e := range exc {
		if !withinAny(e, inc) {
			return apierror.InvalidArgument("exclude_export_ranges %s must be within the include export ranges", e)
		}
	}
	for _, sn := range subnets {
		p, err := netip.ParsePrefix(sn.cidr)
		if err != nil {
			continue
		}
		for _, i := range inc {
			if p.Overlaps(i) && !within(p, i) {
				return apierror.InvalidArgument("The subnet range %s of %s partly overlaps the include export range %s: a range must be wholly within or wholly outside it", p, sn.subnet, i)
			}
		}
		if withinAny(p, inc) {
			for _, e := range exc {
				if p.Overlaps(e) && !within(p, e) {
					return apierror.InvalidArgument("The subnet range %s of %s partly overlaps the exclude export range %s", p, sn.subnet, e)
				}
			}
		}
	}
	return nil
}

// effectiveIncludes are include export ranges, ALL_PRIVATE_IPV4_RANGES's
// when none are given.
func effectiveIncludes(include []string) []netip.Prefix {
	if len(include) == 0 {
		return expandRanges([]string{"ALL_PRIVATE_IPV4_RANGES"})
	}
	return expandRanges(include)
}

// exported is whether the range c passes the export filters.
func exported(c string, include, exclude []string) bool {
	p, err := netip.ParsePrefix(c)
	if err != nil {
		return false
	}
	if !withinAny(p, effectiveIncludes(include)) {
		return false
	}
	for _, e := range expandRanges(exclude) {
		if p.Overlaps(e) {
			return false
		}
	}
	return true
}

// imported is whether a hub route to c passes a hybrid spoke's include
// import ranges: wholly within one of them.
func imported(c string, include []string) bool {
	p, err := netip.ParsePrefix(c)
	return err == nil && withinAny(p, expandRanges(include))
}

func within(p, outer netip.Prefix) bool {
	return p.Addr().Is4() == outer.Addr().Is4() && outer.Bits() <= p.Bits() && outer.Contains(p.Addr())
}

func withinAny(p netip.Prefix, l []netip.Prefix) bool {
	for _, o := range l {
		if within(p, o) {
			return true
		}
	}
	return false
}

func hasString(l []string, v string) bool {
	for _, x := range l {
		if x == v {
			return true
		}
	}
	return false
}
