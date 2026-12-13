package compute

import (
	"context"
	"net/netip"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/idna"

	"github.com/cloudburrow/cloudburrow/internal/quotalimit"
)

// FQDN objects in firewall policy rules (#2561): srcFqdns in ingress
// rules, destFqdns in egress rules, of hierarchical, global network and
// regional network firewall policies (firewall/docs/fqdn-objects-overview
// and firewall-policies-rule-details, read 2026-12-13):
//
//   - "Each FQDN object must be a domain name with at least two labels";
//     each label matches [a-z]([-a-z0-9]*[a-z0-9])? and is 1 to 63
//     characters long; "The encoded length of a fully qualified domain
//     name (FQDN) cannot exceed 255 bytes"; so no wildcard and no
//     top-level domain. An IDN may be given in Unicode, which is
//     converted to Punycode first; "Cloud NGFW doesn't support
//     equivalent domain names in the same firewall rule" (names that
//     differ at most by a terminal dot, or an IDN and its Punycode);
//   - "Maximum number of domain names (FQDNs) per firewall rule in a
//     firewall policy: 100" and "Maximum number of domain names (FQDNs)
//     per network: 1,000" (firewall/docs/quotas, "Limits"); each FQDN
//     object is "64 attribute counts" of the rule's ruleTupleCount; the
//     "Domain names (FQDNs) per ... firewall policy" quotas count the
//     source names of a policy's ingress rules and the destination names
//     of its egress rules;
//   - "Cloud NGFW periodically resolves FQDN objects to IP addresses",
//     following "the Cloud DNS VPC name resolution order in the VPC
//     network that contains the firewall rule's targets" (response
//     policies, private zones bound to the network, Compute Engine
//     internal DNS names, public zones), "in each region that contains
//     the VM network interface to which the firewall rule applies", with
//     CNAME chasing; each name is programmed as at most "the first 32
//     IPv4 addresses and the first 32 IPv6 addresses";
//   - a name that answers NXDOMAIN, no address, or whose server is
//     unreachable is ignored, and "Cloud NGFW programs the remaining
//     portions of a firewall rule, if possible";
//   - "To use FQDN objects, the Virtual Private Cloud (VPC) network can't
//     use an outbound server policy with an alternative name server".
//
// Here each (network, region, name) a rule needs is resolved by this
// instance's Cloud DNS (UseFQDNResolver) in fqdnLoop, outside s.mu
// (Compute Engine never asks Cloud DNS while it holds its lock, #2507),
// and is resolved again when its answer's TTL runs out. The addresses
// then take the name's place among the rule's sources or destinations in
// the guests' nftables and in the relay's decisions (fwpolicyeval.go),
// which read them at their next refresh: an address the name no longer
// returns leaves the rule then.
//
// UNVERIFIED (re-read 2026-12-13): Google gives no refresh interval ("periodically")
// beyond the advice to "Avoid using FQDN objects with DNS A records that
// have a time to live (TTL) of less than 90 seconds"; here a name is
// resolved again when its shortest record TTL ends, at least fqdnMinTTL
// later, and a name ignored (no answer) is tried again after fqdnRetry.
// Google's error messages for a malformed or excess name are not
// documented; the messages here are in Compute's invalid-field form.

// Limits (firewall/docs/quotas, "Limits", read 2026-12-13).
const (
	fpMaxFQDNsPerRule    = 100
	fpMaxFQDNsPerNetwork = 1000
	// fpFQDNAttributes is an FQDN object's rule attribute count.
	fpFQDNAttributes = 64
	// fpMaxFQDNAddrs is the most addresses of each family a name is
	// programmed as.
	fpMaxFQDNAddrs = 32
)

// The per-policy FQDN quotas (firewall/docs/quotas, "Per firewall
// policy"): their default values are not documented, so the default here
// is CloudBurrow's (UNVERIFIED, re-read 2026-12-13), and a Cloud Quotas preference
// (quotalimit) changes it.
const (
	FPQuotaOrgFQDNs     = "FQDNS-PER-HIERARCHICAL-FIREWALL-POLICY-per-organization"
	FPQuotaGlobalFQDNs  = "FQDNS-PER-GLOBAL-NETWORK-FIREWALL-POLICY-per-project"
	FPQuotaRegionFQDNs  = "FQDNS-PER-REGIONAL-NETWORK-FIREWALL-POLICY-per-project-region"
	FPDefaultFQDNPolicy = 1000
)

// The "Firewall rule FQDNs per region per VPC network" quota
// (firewall/docs/quotas, "Per VPC network", read 2026-12-13): "The maximum
// number of FQDNs from rules in all associated regional network firewall
// policies in a VPC network's region", metric
// compute.googleapis.com/firewall_rule_fqdns_per_region_per_vpc_network.
// It is counted per network (Compute Engine's network_id dimension, the
// network's numeric ID) and region. UNVERIFIED, re-read 2026-12-13: Google gives
// no default value and no quota ID; the default here is the per-network
// limit, 1,000, and the quota ID is CloudBurrow's. A Cloud Quotas
// preference (quotalimit) changes it.
const (
	FPQuotaRegionNetworkFQDNs  = "FIREWALL-RULE-FQDNS-PER-REGION-PER-VPC-NETWORK-per-project-region"
	FPDefaultRegionNetworkFQDN = 1000
)

// Refresh timing (UNVERIFIED, re-read 2026-12-13: see above).
const (
	fqdnMinTTL = 5 * time.Second
	fqdnRetry  = 30 * time.Second
	// fqdnIdle is how long a name no rule has asked for stays cached.
	fqdnIdle = 10 * time.Minute
)

var fqdnLabelRE = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)

// fpCanonFQDN is a rule's domain name as Cloud NGFW processes it: Punycode,
// lower case, without a terminal dot; an error when it does not meet the
// formatting rules.
func fpCanonFQDN(field, name string) (string, error) {
	bad := func(why string) (string, error) {
		return "", invalid("Invalid value for field '%s': '%s'. %s", field, name, why)
	}
	n := strings.TrimSuffix(name, ".")
	if n == "" || strings.Contains(n, "*") {
		return bad("A domain name must have at least two labels and cannot contain wildcard characters.")
	}
	a, err := idna.Lookup.ToASCII(n)
	if err != nil {
		// A name that IDNA's lookup profile refuses (a label starting with
		// a hyphen, for example) still fails the label rule below.
		a = strings.ToLower(n)
	}
	if len(a)+1 > 255 {
		return bad("The encoded length of a domain name cannot exceed 255 bytes.")
	}
	labels := strings.Split(a, ".")
	if len(labels) < 2 {
		return bad("A domain name must have at least two labels: top-level domains are not supported.")
	}
	for _, l := range labels {
		if len(l) < 1 || len(l) > 63 || !fqdnLabelRE.MatchString(l) {
			return bad("Each label must be 1 to 63 characters matching [a-z]([-a-z0-9]*[a-z0-9])?.")
		}
	}
	return a, nil
}

// fpCheckFQDNs checks a rule's srcFqdns or destFqdns (field k of m): the
// names as given, or an error.
func fpCheckFQDNs(k string, m obj) ([]string, error) {
	names := strsAny(m[k])
	if len(names) > fpMaxFQDNsPerRule {
		return nil, invalid("Invalid value for field 'rule.match.%s': the rule names %d domain names; at most %d are allowed.", k, len(names), fpMaxFQDNsPerRule)
	}
	seen := map[string]string{}
	for i, n := range names {
		c, err := fpCanonFQDN("rule.match."+k+"["+strconv.Itoa(i)+"]", n)
		if err != nil {
			return nil, err
		}
		if prev, dup := seen[c]; dup {
			return nil, invalid("Invalid value for field 'rule.match.%s[%d]': '%s'. It is equivalent to '%s': a rule cannot name equivalent domain names.", k, i, n, prev)
		}
		seen[c] = n
	}
	return names, nil
}

// fpRuleFQDNs are a stored rule's domain names that count: an ingress
// rule's source names, an egress rule's destination names.
func fpRuleFQDNs(r obj) []string {
	m := objOf(r["match"])
	if str(r, "direction") == "EGRESS" {
		return strsAny(m["destFqdns"])
	}
	return strsAny(m["srcFqdns"])
}

// fpPolicyFQDNs counts the domain names of rules.
func fpPolicyFQDNs(rules []any) int {
	n := 0
	for _, r := range rules {
		n += len(fpRuleFQDNs(objOf(r)))
	}
	return n
}

// fpCheckFQDNQuotaLocked refuses rules whose domain names exceed the
// policy's FQDN quota or, with the other policies that apply to one of
// the policy's networks, the network's limit.
func (s *Server) fpCheckFQDNQuotaLocked(l fpLoc, o obj, rules []any) error {
	n := int64(fpPolicyFQDNs(rules))
	if n == 0 {
		return nil
	}
	switch l.kind {
	case fpOrg:
		if limit := quotalimit.Limit("organizations/"+s.fpOrgOf(str(o, "parent")), fpQuotaService, FPQuotaOrgFQDNs, nil, FPDefaultFQDNPolicy); n > limit {
			return fpQuotaExceeded("FQDNS_PER_HIERARCHICAL_FIREWALL_POLICY", limit, "globally")
		}
	case fpGlobal:
		if limit := quotalimit.Limit(l.project, fpQuotaService, FPQuotaGlobalFQDNs, nil, FPDefaultFQDNPolicy); n > limit {
			return fpQuotaExceeded("FQDNS_PER_GLOBAL_NETWORK_FIREWALL_POLICY", limit, "globally")
		}
	case fpRegion:
		if limit := quotalimit.Limit(l.project, fpQuotaService, FPQuotaRegionFQDNs, map[string]string{"region": l.region}, FPDefaultFQDNPolicy); n > limit {
			return fpQuotaExceeded("FQDNS_PER_REGIONAL_NETWORK_FIREWALL_POLICY", limit, "in region "+l.region)
		}
	}
	self := str(o, "selfLink")
	for _, network := range s.fpNetworksOfLocked(o) {
		if l.kind == fpRegion {
			if err := s.fpCheckRegionNetworkFQDNsLocked(network, l.region, o, nil, int64(fpPolicyFQDNs(rules))); err != nil {
				return err
			}
		}
		total := int(n)
		for _, p := range s.fpPoliciesOfNetworkLocked(network) {
			if str(p, "selfLink") != self {
				total += fpPolicyFQDNs(listOf(p["rules"]))
			}
		}
		if total > fpMaxFQDNsPerNetwork {
			return fpNetworkFQDNLimit(network, total)
		}
	}
	return nil
}

// fpNetworkFQDNLimit is the refusal of a change that takes a network past
// its domain name limit (message UNVERIFIED, re-read 2026-12-13: not documented).
func fpNetworkFQDNLimit(network string, total int) error {
	return invalid("The firewall policies that apply to the network '%s' would name %d domain names (FQDNs); at most %d are allowed per network.", network, total, fpMaxFQDNsPerNetwork)
}

// fpCheckAssociationFQDNsLocked refuses an association that takes network
// past its domain name limit; replaced is the policy whose association it
// replaces (nil for none).
func (s *Server) fpCheckAssociationFQDNsLocked(o, replaced obj, network string) error {
	n := fpPolicyFQDNs(listOf(o["rules"]))
	if n == 0 || !strings.Contains(network, "/global/networks/") {
		return nil
	}
	for _, p := range s.fpPoliciesOfNetworkLocked(network) {
		if str(p, "selfLink") != str(o, "selfLink") && (replaced == nil || str(p, "selfLink") != str(replaced, "selfLink")) {
			n += fpPolicyFQDNs(listOf(p["rules"]))
		}
	}
	if n > fpMaxFQDNsPerNetwork {
		return fpNetworkFQDNLimit(network, n)
	}
	if r := str(o, "region"); r != "" {
		return s.fpCheckRegionNetworkFQDNsLocked(network, lastSeg(r), o, replaced, int64(fpPolicyFQDNs(listOf(o["rules"]))))
	}
	return nil
}

// fpCheckRegionNetworkFQDNsLocked refuses n domain names of policy o, a
// regional policy, in network's region past the network's "Firewall rule
// FQDNs per region per VPC network" quota, counting with them the names
// of every other regional policy associated with network in region except
// replaced (nil for none).
func (s *Server) fpCheckRegionNetworkFQDNsLocked(network, region string, o, replaced obj, n int64) error {
	if n == 0 {
		return nil
	}
	total := n
	for k, p := range s.res {
		if !strings.Contains(k, "/regions/"+region+"/firewallPolicies/") || strings.Count(k, "/") != 5 {
			continue
		}
		if str(p, "selfLink") == str(o, "selfLink") || (replaced != nil && str(p, "selfLink") == str(replaced, "selfLink")) {
			continue
		}
		if fpAssociated(p, network) {
			total += int64(fpPolicyFQDNs(listOf(p["rules"])))
		}
	}
	project := strings.Split(network, "/")[1]
	limit := quotalimit.Limit(project, fpQuotaService, FPQuotaRegionNetworkFQDNs,
		map[string]string{"region": region, "network_id": str(s.res[network], "id")}, FPDefaultRegionNetworkFQDN)
	if total > limit {
		return fpQuotaExceeded("FIREWALL_RULE_FQDNS_PER_REGION_PER_VPC_NETWORK", limit, "in region "+region)
	}
	return nil
}

// fpCheckNodeAssociationFQDNsLocked refuses associating hierarchical
// policy o with node (an organization or folder) when, for any network in
// a project under node, the domain names of every policy that would then
// apply to it exceed the network's limit; replaced is the policy whose
// association with node it replaces (nil for none). "Maximum number of
// domain names (FQDNs) per network: 1,000 ... that come from hierarchical
// firewall policies, global network firewall policies, and regional
// network firewall policies" (firewall/docs/quotas, read 2026-12-13).
func (s *Server) fpCheckNodeAssociationFQDNsLocked(o, replaced obj, node string) error {
	n := fpPolicyFQDNs(listOf(o["rules"]))
	if n == 0 || s.opts.NodeAncestry == nil {
		return nil
	}
	var networks []string
	for k := range s.res {
		if strings.HasPrefix(k, "projects/") && strings.Contains(k, "/global/networks/") && strings.Count(k, "/") == 4 {
			networks = append(networks, k)
		}
	}
	sort.Strings(networks)
	for _, network := range networks {
		ancestry := s.opts.NodeAncestry("projects/" + strings.Split(network, "/")[1])
		under := false
		for _, a := range ancestry {
			if a == node {
				under = true
			}
		}
		if !under {
			continue
		}
		total := n
		seen := map[string]bool{str(o, "selfLink"): true}
		for _, p := range s.fpPoliciesOfNetworkLocked(network) {
			self := str(p, "selfLink")
			if seen[self] {
				continue
			}
			seen[self] = true
			if replaced != nil && self == str(replaced, "selfLink") && !fpAssociatedWithAnyOf(p, ancestry, node) {
				// Its only association that reaches network is the one
				// this replaces.
				continue
			}
			total += fpPolicyFQDNs(listOf(p["rules"]))
		}
		if total > fpMaxFQDNsPerNetwork {
			return fpNetworkFQDNLimit(network, total)
		}
	}
	return nil
}

// fpAssociatedWithAnyOf is whether hierarchical policy o is associated with
// one of nodes other than except.
func fpAssociatedWithAnyOf(o obj, nodes []string, except string) bool {
	for _, nd := range nodes {
		if nd != except && fpAssociated(o, nd) {
			return true
		}
	}
	return false
}

// fpNetworksOfLocked are the networks a policy applies to: a network
// policy's associated networks, a hierarchical policy's networks in the
// projects under its nodes.
func (s *Server) fpNetworksOfLocked(o obj) []string {
	var out []string
	org := strings.Contains(str(o, "selfLink"), "/"+orgPolicyPrefix)
	for k := range s.res {
		if !strings.Contains(k, "/global/networks/") || strings.Count(k, "/") != 4 {
			continue
		}
		if org {
			for _, p := range s.fpHierarchyLocked(strings.Split(k, "/")[1]) {
				if str(p, "selfLink") == str(o, "selfLink") {
					out = append(out, k)
					break
				}
			}
		} else if fpAssociated(o, k) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// fpPoliciesOfNetworkLocked are every policy that applies to network: its
// project's hierarchy's, its global and its regional ones (every region).
func (s *Server) fpPoliciesOfNetworkLocked(network string) []obj {
	out := s.fpHierarchyLocked(strings.Split(network, "/")[1])
	for k, o := range s.res {
		if strings.Contains(k, "/firewallPolicies/") && !strings.HasPrefix(k, orgPolicyPrefix) && strings.Count(k, "/") <= 5 && fpAssociated(o, network) {
			out = append(out, o)
		}
	}
	return out
}

// FQDNAnswer is what Cloud DNS answered for a domain name, as a network
// in a region resolves it: its IPv4 and IPv6 addresses in answer order,
// and how long they hold (the shortest record TTL).
type FQDNAnswer struct {
	V4, V6 []string
	TTL    time.Duration
}

// FQDNResolver resolves a firewall rule's domain name for network
// (projects/P/global/networks/N) in region. An error, NXDOMAIN or an answer
// with no address all leave the name ignored.
type FQDNResolver func(ctx context.Context, network, region, name string) (FQDNAnswer, error)

// UseFQDNResolver sets how firewall rules' FQDN objects are resolved: by
// this instance's Cloud DNS (cmd/cloudburrow). With none set, every FQDN
// object is ignored, as Google ignores a name it cannot resolve.
func (s *Server) UseFQDNResolver(f FQDNResolver) {
	s.mu.Lock()
	s.fqdnResolve = f
	s.mu.Unlock()
	s.kickFQDN()
}

// fqdnKey is one name as one network resolves it in one region.
type fqdnKey struct{ network, region, name string }

// fqdnEntry is a name's last resolution.
type fqdnEntry struct {
	addrs []string
	// next is when to resolve it again; used, when a rule last asked.
	next, used time.Time
	resolved   bool
}

// kickFQDN wakes fqdnLoop.
func (s *Server) kickFQDN() {
	select {
	case s.fqdnKick <- struct{}{}:
	default:
	}
}

// fqdnAddrsLocked are the addresses names resolve to for a target on
// network in region, as last resolved; a name never resolved yet is noted
// for fqdnLoop and holds no address until then.
func (s *Server) fqdnAddrsLocked(network, region string, names []string) []string {
	if len(names) == 0 {
		return nil
	}
	now := s.opts.Now()
	if s.fqdn == nil {
		s.fqdn = map[fqdnKey]*fqdnEntry{}
	}
	var out []string
	kick := false
	for _, n := range names {
		c, err := fpCanonFQDN("", n)
		if err != nil {
			continue
		}
		k := fqdnKey{network, region, c}
		e := s.fqdn[k]
		if e == nil {
			e = &fqdnEntry{}
			s.fqdn[k] = e
			kick = true
		}
		e.used = now
		out = append(out, e.addrs...)
	}
	if kick {
		s.kickFQDN()
	}
	return out
}

// fqdnLoop resolves the names rules ask for, and again when their TTL
// runs out, until ctx ends.
func (s *Server) fqdnLoop(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		s.fqdnRefresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.fqdnKick:
		}
	}
}

// fqdnRefresh resolves once every name that is due, dropping the names no
// rule has asked for lately.
func (s *Server) fqdnRefresh(ctx context.Context) {
	s.mu.Lock()
	resolve := s.fqdnResolve
	now := s.opts.Now()
	var due []fqdnKey
	for k, e := range s.fqdn {
		if now.Sub(e.used) > fqdnIdle {
			delete(s.fqdn, k)
			continue
		}
		if !e.resolved || !now.Before(e.next) {
			due = append(due, k)
		}
	}
	s.mu.Unlock()
	for _, k := range due {
		var ans FQDNAnswer
		var err error
		if resolve == nil {
			err = context.Canceled
		} else {
			rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			ans, err = resolve(rctx, k.network, k.region, k.name)
			cancel()
		}
		addrs := fqdnProgrammed(ans)
		next := fqdnRetry
		if err == nil && len(addrs) > 0 {
			next = ans.TTL
			if next < fqdnMinTTL {
				next = fqdnMinTTL
			}
		}
		s.mu.Lock()
		if e := s.fqdn[k]; e != nil {
			if err != nil {
				addrs = nil
			}
			e.addrs, e.resolved, e.next = addrs, true, s.opts.Now().Add(next)
		}
		s.mu.Unlock()
	}
}

// fqdnProgrammed are the addresses an answer is programmed as: the first
// 32 IPv4 and the first 32 IPv6 addresses, valid and unique.
func fqdnProgrammed(a FQDNAnswer) []string {
	var out []string
	for _, fam := range [][]string{a.V4, a.V6} {
		seen := map[string]bool{}
		for _, s := range fam {
			ip, err := netip.ParseAddr(s)
			if err != nil || seen[ip.String()] {
				continue
			}
			if len(seen) == fpMaxFQDNAddrs {
				break
			}
			seen[ip.String()] = true
			out = append(out, ip.String())
		}
	}
	return out
}

// FirewallFQDNs are the domain names the instance's firewall rules have
// resolved, with the addresses each is programmed as, for the console
// and the tests: network, region, name and addresses.
func (s *Server) FirewallFQDNs() []FirewallFQDN {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []FirewallFQDN
	for k, e := range s.fqdn {
		if e.resolved {
			out = append(out, FirewallFQDN{Network: k.network, Region: k.region, Name: k.name, Addresses: append([]string(nil), e.addrs...)})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Network != out[j].Network {
			return out[i].Network < out[j].Network
		}
		if out[i].Region != out[j].Region {
			return out[i].Region < out[j].Region
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// FirewallFQDN is one resolved name (FirewallFQDNs).
type FirewallFQDN struct {
	Network, Region, Name string
	Addresses             []string
}
