package compute

import (
	"sort"
	"strings"
)

// getEffectiveFirewalls (#2359): the VPC firewall rules and the firewall
// policies' rules that apply to a network (networks.getEffectiveFirewalls:
// hierarchical and global network policies), to a network in a region
// (regionNetworkFirewallPolicies.getEffectiveFirewalls: also the region's
// regional policies) or to an instance's interface
// (instances.getEffectiveFirewalls: only the rules that target the
// instance), each policy's in the order fwpolicyeval.go evaluates them.

// fpEffective is one entry of firewallPolicys: the policy's rules that
// keep (each rule for which keep holds).
func fpEffective(p obj, typ string, prio any, keep func(r obj) bool) obj {
	var rules []any
	for _, e := range listOf(p["rules"]) {
		if r := objOf(e); keep(r) {
			rules = append(rules, r)
		}
	}
	out := obj{"name": p["name"], "type": typ, "rules": rules}
	if rules == nil {
		out["rules"] = []any{}
	}
	if typ == "HIERARCHY" {
		out["shortName"], out["displayName"] = p["shortName"], p["shortName"]
	} else {
		out["shortName"] = p["name"]
		if prio != nil {
			out["priority"] = prio
		}
	}
	return out
}

// fpHierarchyRuleOn is whether a hierarchical rule applies to network: its
// targetResources name it, or name no network.
func fpHierarchyRuleOn(r obj, network string) bool {
	tr := strsAny(r["targetResources"])
	if len(tr) == 0 {
		return true
	}
	for _, n := range tr {
		if fpTargetRel(n) == network {
			return true
		}
	}
	return false
}

// fpRegionalAssocPriority is the priority of policy's association with
// network.
func fpRegionalAssocPriority(p obj, network string) any {
	for _, a := range listOf(p["associations"]) {
		if am := objOf(a); fpTargetRel(str(am, "attachmentTarget")) == network {
			return am["priority"]
		}
	}
	return nil
}

// effectiveLocked is the response for network; region adds the regional
// policies of region; v, when set, keeps only what targets that instance.
func (s *Server) effectiveLocked(network, region string, v *vmNet) obj {
	var fws []any
	var keys []string
	for k, o := range s.res {
		if strings.Contains(k, "/global/firewalls/") && str(o, "network") == network {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		if o := s.res[k]; v == nil || appliesTo(o, *v) {
			fws = append(fws, o)
		}
	}
	var tags func() []string
	if v != nil {
		var got []string
		read := false
		tags = func() []string {
			if !read {
				got, read = s.secureTagsLocked(v.rel), true
			}
			return got
		}
	}
	keepFor := func(hier bool) func(r obj) bool {
		return func(r obj) bool {
			if hier && !fpHierarchyRuleOn(r, network) {
				return false
			}
			return v == nil || fpRuleApplies(r, *v, tags)
		}
	}
	project := strings.Split(network, "/")[1]
	policies := []any{}
	for _, p := range s.fpHierarchyLocked(project) {
		s.fpRefreshLocked(p)
		policies = append(policies, fpEffective(p, "HIERARCHY", nil, keepFor(true)))
	}
	g, rs := s.fpNetworkPoliciesLocked(network, region)
	if g != nil {
		s.fpRefreshLocked(g)
		policies = append(policies, fpEffective(g, "NETWORK", nil, keepFor(false)))
	}
	for _, r := range rs {
		s.fpRefreshLocked(r)
		policies = append(policies, fpEffective(r, "NETWORK_REGIONAL", fpRegionalAssocPriority(r, network), keepFor(false)))
	}
	out := obj{"firewalls": fws, "firewallPolicys": policies}
	if fws == nil {
		out["firewalls"] = []any{}
	}
	return out
}

// networkEffectiveFirewalls is networks.getEffectiveFirewalls.
func (s *Server) networkEffectiveFirewalls(c call, name string) (obj, error) {
	rel := networkRel(c.project, name)
	if _, ok := s.res[rel]; !ok {
		return nil, notFound(rel)
	}
	return s.effectiveLocked(rel, "", nil), nil
}

// regionEffectiveFirewalls is regionNetworkFirewallPolicies.getEffectiveFirewalls.
func (s *Server) regionEffectiveFirewalls(c call, l fpLoc) (obj, error) {
	n := first(c.query, "network")
	if n == "" {
		return nil, required("network")
	}
	rel := Rel(n, c.project)
	if !strings.Contains(rel, "/global/networks/") {
		rel = networkRel(c.project, n)
	}
	if _, ok := s.res[rel]; !ok {
		return nil, notFound(rel)
	}
	return s.effectiveLocked(rel, l.region, nil), nil
}

// instanceEffectiveFirewalls is instances.getEffectiveFirewalls for the
// interface the query names.
func (s *Server) instanceEffectiveFirewalls(c call, rel string, o obj) (obj, error) {
	name := first(c.query, "networkInterface")
	if name == "" {
		return nil, required("networkInterface")
	}
	v, _ := vmNetAny(rel, o)
	found := false
	for i, e := range listOf(o["networkInterfaces"]) {
		nic := objOf(e)
		nn := str(nic, "name")
		if nn == "" {
			nn = "nic" + strconvU(uint64(i))
		}
		if nn != name {
			continue
		}
		found = true
		v.network, v.ip, v.ip6 = str(nic, "network"), str(nic, "networkIP"), str(nic, "ipv6Address")
	}
	if !found {
		return nil, invalid("Invalid value for field 'networkInterface': '%s'. The instance has no network interface of this name.", name)
	}
	return s.effectiveLocked(v.network, regionOfZone(v.zone), &v), nil
}
