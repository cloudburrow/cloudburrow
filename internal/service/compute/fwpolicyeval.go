package compute

import (
	"fmt"
	"net/netip"
	"sort"
	"strconv"
	"strings"
)

// Firewall policy enforcement (#2359). A VM's traffic is decided by its
// network's firewall policies and VPC firewall rules in Google's order
// (https://docs.cloud.google.com/firewall/docs/firewall-policies-overview,
// "Policy and rule evaluation order", re-read 2026-12-01):
//
//  1. the hierarchical firewall policy associated with the organization of
//     the network's project, then those of its folders, from the top
//     folder down to the project's own;
//  2. with the network's networkFirewallPolicyEnforcementOrder
//     AFTER_CLASSIC_FIREWALL (the default): the network's VPC firewall
//     rules, then its global network firewall policy, then the regional
//     network firewall policy of the VM's region; with
//     BEFORE_CLASSIC_FIREWALL the two network firewall policies come
//     before the VPC firewall rules;
//  3. the implied rules: deny every other ingress, allow every other
//     egress.
//
// In each policy the rules that apply to the VM (its targets) are taken in
// priority order, the lowest number first; the first whose match holds
// decides: allow and deny end the evaluation, goto_next passes it to the
// next step. A policy none of whose rules match passes it on too, as the
// VPC firewall rules do when none of theirs match (the VPC rules' own order
// is firewalls.go's: priority, a deny before an allow of the same
// priority).
//
// Each guest compiles the steps into its nftables table (vpc.go): a
// policy's rules become a chain of their own that the ingress or egress
// chain jumps to, at the policy's place among the VPC rules, where allow
// is accept, deny is drop and goto_next is return. The relay (vmrelay.go)
// and the other ingress paths this package decides itself (health checks,
// IAP's TCP forwarding, Dataflow's workers) evaluate the same steps in Go
// (fwDecideLocked).

// fwStage is one step of a VM's evaluation in one direction.
type fwStage struct {
	// policy is the firewall policy, nil for the VPC firewall rules.
	policy obj
	// typ is the policy's kind as getEffectiveFirewalls names it:
	// HIERARCHY, NETWORK or NETWORK_REGIONAL; "" for the VPC rules.
	typ string
	// vpc are the VPC firewall rules (policy nil).
	vpc []fwRule
	// rules are the policy's rules that apply to the VM, by priority.
	rules []fpResolved
	// tier is a hierarchical policy's place among the VM's, from the
	// organization's (0) down.
	tier int
}

// fpResolved is a policy rule with its address groups and secure tags
// resolved to addresses.
type fpResolved struct {
	o      obj
	prio   int
	action string // allow, deny or goto_next
	// srcs and dsts are the rule's source and destination ranges and
	// addresses: its IP ranges, its address groups' items and, for
	// srcSecureTags, the internal addresses of the network's VMs that
	// carry one of the tags. anySrc and anyDst are a match that names no
	// source or destination at all.
	srcs, dsts     []string
	anySrc, anyDst bool
	// l4 are the rule's layer4Configs as firewall entries (IPProtocol,
	// ports), which protoMatch and entryHolds read.
	l4 []map[string]any
	// logSet is the nftables set a Kubernetes Engine node notes the
	// rule's TCP and UDP connections in when its enableLogging is on
	// (gkenodes.go); "" for none.
	logSet string
}

// verdict is the nftables verdict of an action.
func (r fpResolved) verdict() string {
	switch r.action {
	case "allow":
		return "accept"
	case "deny":
		return "drop"
	}
	return "return"
}

// fpNetworkPoliciesLocked are the network firewall policies of network
// in Google's order: the global one (nil when there is none), then the
// regional ones of region, by their association's priority (the lowest
// first) and then its name.
func (s *Server) fpNetworkPoliciesLocked(network, region string) (global obj, regional []obj) {
	type ra struct {
		o    obj
		prio float64
		name string
	}
	var rs []ra
	for k, o := range s.res {
		if !strings.Contains(k, "/firewallPolicies/") || strings.HasPrefix(k, orgPolicyPrefix) {
			continue
		}
		for _, a := range listOf(o["associations"]) {
			am := objOf(a)
			if fpTargetRel(str(am, "attachmentTarget")) != network {
				continue
			}
			if r := str(o, "region"); r == "" {
				global = o
			} else if region != "" && lastSeg(r) == region {
				p, _ := am["priority"].(float64)
				rs = append(rs, ra{o, p, str(am, "name")})
			}
		}
	}
	sort.Slice(rs, func(i, j int) bool {
		if rs[i].prio != rs[j].prio {
			return rs[i].prio < rs[j].prio
		}
		return rs[i].name < rs[j].name
	})
	for _, r := range rs {
		regional = append(regional, r.o)
	}
	return global, regional
}

// fpHierarchyLocked are the hierarchical firewall policies of the
// ancestors of project, the organization's first and then each folder's
// from the top down, as Google evaluates them.
func (s *Server) fpHierarchyLocked(project string) []obj {
	if s.opts.NodeAncestry == nil {
		return nil
	}
	nodes := s.opts.NodeAncestry("projects/" + project) // nearest first
	byNode := map[string]obj{}
	for k, o := range s.res {
		if !strings.HasPrefix(k, orgPolicyPrefix) {
			continue
		}
		for _, a := range listOf(o["associations"]) {
			byNode[str(objOf(a), "attachmentTarget")] = o
		}
	}
	var out []obj
	for i := len(nodes) - 1; i >= 0; i-- {
		if o, ok := byNode[nodes[i]]; ok {
			out = append(out, o)
		}
	}
	return out
}

// fpAssociated is whether a policy has an association with target.
func fpAssociated(o obj, target string) bool {
	for _, a := range listOf(o["associations"]) {
		if fpTargetRel(str(objOf(a), "attachmentTarget")) == target {
			return true
		}
	}
	return false
}

// fpTargetRel is an association's or a rule's network as a relative name
// (projects/P/global/networks/N); an organization or folder is kept.
func fpTargetRel(link string) string {
	if strings.HasPrefix(link, "organizations/") || strings.HasPrefix(link, "folders/") {
		return link
	}
	return Rel(link, "")
}

// enforcementOrderLocked is network's networkFirewallPolicyEnforcementOrder.
func (s *Server) enforcementOrderLocked(network string) string {
	if o := str(s.res[network], "networkFirewallPolicyEnforcementOrder"); o != "" {
		return o
	}
	return "AFTER_CLASSIC_FIREWALL"
}

// fwStagesLocked are the steps that decide v's traffic in direction dir
// (INGRESS or EGRESS), in Google's order; members are the VMs of v's
// network, whose addresses srcSecureTags resolve to (nil: found when a
// rule needs them).
func (s *Server) fwStagesLocked(v vmNet, dir string, members []vmNet) []fwStage {
	project := strings.Split(v.network, "/")[1]
	var hier []fwStage
	for i, p := range s.fpHierarchyLocked(project) {
		hier = append(hier, fwStage{policy: p, typ: "HIERARCHY", tier: i})
	}
	classic := fwStage{vpc: vpcRulesFor(v, s.firewallsOfLocked(v.network), dir)}
	var netStages []fwStage
	g, rs := s.fpNetworkPoliciesLocked(v.network, regionOfZone(v.zone))
	if g != nil {
		netStages = append(netStages, fwStage{policy: g, typ: "NETWORK"})
	}
	for _, r := range rs {
		netStages = append(netStages, fwStage{policy: r, typ: "NETWORK_REGIONAL"})
	}
	stages := hier
	if s.enforcementOrderLocked(v.network) == "BEFORE_CLASSIC_FIREWALL" {
		stages = append(append(stages, netStages...), classic)
	} else {
		stages = append(append(stages, classic), netStages...)
	}
	if len(stages) == 1 {
		return stages
	}
	var tags []string
	tagsRead := false
	vmTags := func() []string {
		if !tagsRead {
			tags, tagsRead = s.secureTagsLocked(v.rel), true
		}
		return tags
	}
	for i := range stages {
		if stages[i].policy == nil {
			continue
		}
		stages[i].rules = s.fpResolveLocked(stages[i].policy, v, dir, members, vmTags)
	}
	return stages
}

// secureTagsLocked are the tag values (tagValues/ID) the instance rel
// carries, its effective tags.
func (s *Server) secureTagsLocked(rel string) []string {
	if n, ok := s.gkeNodes[rel]; ok {
		// A Kubernetes Engine node's are its pool's resourceManagerTags
		// (gkenodes.go).
		return n.SecureTags
	}
	if s.opts.SourceTags == nil {
		return nil
	}
	o, ok := s.res[rel]
	if !ok {
		return nil
	}
	p := strings.Split(rel, "/")
	if len(p) != 6 {
		return nil
	}
	full := "//compute.googleapis.com/projects/" + p[1] + "/zones/" + p[3] + "/instances/" + fmt.Sprint(o["id"])
	var out []string
	for _, id := range s.opts.SourceTags(full) {
		out = append(out, "tagValues/"+strconv.FormatInt(id, 10))
	}
	return out
}

// fpTagNames are a rule's secure tags in field k that are EFFECTIVE.
func fpTagNames(o obj, k string) []string {
	var out []string
	for _, t := range listOf(o[k]) {
		m := objOf(t)
		if str(m, "state") != "INEFFECTIVE" {
			out = append(out, str(m, "name"))
		}
	}
	return out
}

// fpRuleApplies is whether a policy rule's targets include v: its
// targetResources (a hierarchical policy's networks), then its target
// service accounts or secure tags, every instance when it names neither.
func fpRuleApplies(r obj, v vmNet, vmTags func() []string) bool {
	if tr := strsAny(r["targetResources"]); len(tr) > 0 {
		found := false
		for _, n := range tr {
			if fpTargetRel(n) == v.network {
				found = true
			}
		}
		if !found {
			return false
		}
	}
	if sas := strsAny(r["targetServiceAccounts"]); len(sas) > 0 {
		return v.sa != "" && hasStr(sas, v.sa)
	}
	if len(listOf(r["targetSecureTags"])) > 0 {
		// Every target tag INEFFECTIVE: the rule applies to nothing.
		return anyIn(vmTags(), fpTagNames(r, "targetSecureTags"))
	}
	return true
}

// fpResolveLocked resolves policy's enabled rules of direction dir that
// apply to v, by priority.
func (s *Server) fpResolveLocked(policy obj, v vmNet, dir string, members []vmNet, vmTags func() []string) []fpResolved {
	var out []fpResolved
	for _, e := range listOf(policy["rules"]) {
		r := objOf(e)
		if r == nil || r["disabled"] == true || str(r, "direction") != dir || !fpRuleApplies(r, v, vmTags) {
			continue
		}
		p, _ := r["priority"].(float64)
		m := objOf(r["match"])
		x := fpResolved{o: r, prio: int(p), action: str(r, "action")}
		srcIP, dstIP := strsAny(m["srcIpRanges"]), strsAny(m["destIpRanges"])
		srcAG, dstAG := strsAny(m["srcAddressGroups"]), strsAny(m["destAddressGroups"])
		srcTags := fpTagNames(m, "srcSecureTags")
		x.anySrc = len(srcIP) == 0 && len(srcAG) == 0 && len(listOf(m["srcSecureTags"])) == 0
		x.anyDst = len(dstIP) == 0 && len(dstAG) == 0
		x.srcs = append(x.srcs, srcIP...)
		x.srcs = append(x.srcs, s.addressGroupItemsLocked(srcAG)...)
		if len(srcTags) > 0 && members == nil {
			members = s.networkMembersLocked(v.network)
		}
		if len(srcTags) > 0 {
			// A regional policy's source tags match only the VMs of its
			// region (firewall/docs/tags-firewalls-overview).
			region := lastSeg(str(policy, "region"))
			for _, mv := range members {
				if region != "" && regionOfZone(mv.zone) != region {
					continue
				}
				if anyIn(s.secureTagsLocked(mv.rel), srcTags) {
					if mv.ip != "" {
						x.srcs = append(x.srcs, mv.ip)
					}
					if mv.ip6 != "" {
						x.srcs = append(x.srcs, mv.ip6)
					}
				}
			}
		}
		x.dsts = append(x.dsts, dstIP...)
		x.dsts = append(x.dsts, s.addressGroupItemsLocked(dstAG)...)
		for _, l := range listOf(m["layer4Configs"]) {
			lm := objOf(l)
			e := map[string]any{"IPProtocol": str(lm, "ipProtocol")}
			if ports := listOf(lm["ports"]); len(ports) > 0 {
				e["ports"] = ports
			}
			x.l4 = append(x.l4, e)
		}
		out = append(out, x)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].prio < out[j].prio })
	return out
}

// networkMembersLocked are the VM interfaces on network.
func (s *Server) networkMembersLocked(network string) []vmNet {
	var out []vmNet
	for k, o := range s.res {
		if !strings.Contains(k, "/instances/") || !strings.Contains(k, "/zones/") {
			continue
		}
		if v, ok := vmNetAny(k, o); ok && v.network == network {
			out = append(out, v)
		}
	}
	// Kubernetes Engine's nodes (gkenodes.go).
	for _, v := range s.gkeNodeVMNetsLocked() {
		if v.network == network {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].rel < out[j].rel })
	return out
}

// addressGroupItemsLocked are the items of the address groups names (for
// firewall policies: purpose DEFAULT), each group that does not exist
// matching nothing.
func (s *Server) addressGroupItemsLocked(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	ag, ok := s.opts.NetSec.(FirewallAddressGroups)
	if !ok {
		return nil
	}
	var out []string
	for _, n := range names {
		if items, ok := ag.FirewallAddressGroupItems(n); ok {
			out = append(out, items...)
		}
	}
	return out
}

// FirewallAddressGroups is the Network Security API's address groups as
// firewall policies read them (#2359); the NetworkSecurity hook
// implements it when address groups are served.
type FirewallAddressGroups interface {
	// FirewallAddressGroupItems are the items of the address group name
	// (projects/P/locations/L/addressGroups/N or organizations/O/...) when
	// it exists and its purpose includes DEFAULT, the purpose for Cloud
	// NGFW.
	FirewallAddressGroupItems(name string) (items []string, ok bool)
}

// fpChainName is the nftables chain of a policy stage.
func fpChainName(dir string, i int) string {
	return fmt.Sprintf("fwp-%s-%d", map[bool]string{true: "eg", false: "in"}[dir == "EGRESS"], i)
}

// fpChainNFT is a policy stage's chain: its rules' lines, nothing matching
// returning to the calling chain.
func fpChainNFT(self vmNet, st fwStage, dir, name string) string {
	var b strings.Builder
	b.WriteString("  chain " + name + " {\n")
	label := fpLabel(st.policy)
	for _, r := range st.rules {
		for _, fam := range []bool{false, true} {
			kw := map[bool]string{false: "ip", true: "ip6"}[fam]
			fsrc, fdst := byFamily(r.srcs, fam), byFamily(r.dsts, fam)
			var match string
			if dir == "INGRESS" {
				switch {
				case r.anySrc:
					if fam && self.ip6 == "" {
						continue
					}
					match = "meta nfproto " + map[bool]string{false: "ipv4", true: "ipv6"}[fam]
				case len(fsrc) == 0:
					continue
				default:
					match = kw + " saddr " + nftSet(fsrc)
				}
				if !r.anyDst {
					if len(fdst) == 0 {
						continue
					}
					match += " " + kw + " daddr " + nftSet(fdst)
				}
			} else {
				switch {
				case r.anyDst:
					if fam && self.ip6 == "" {
						continue
					}
					match = "ct original " + kw + " daddr " + nftSet([]string{map[bool]string{false: "0.0.0.0/0", true: "::/0"}[fam]})
				case len(fdst) == 0:
					continue
				default:
					match = "ct original " + kw + " daddr " + nftSet(fdst)
				}
				if len(r.srcs) > 0 {
					if len(fsrc) == 0 {
						continue
					}
					match += " " + kw + " saddr " + nftSet(fsrc)
				}
			}
			for _, e := range r.l4 {
				line := match
				pm := protoMatch(e)
				if pm != "" {
					line += " " + pm
				}
				comment := label + " priority " + strconv.Itoa(r.prio)
				if r.logSet != "" && !fam && r.action != "goto_next" {
					// Logged rules note their TCP and UDP connections
					// (Firewall Rules Logging records only those).
					note := " add @" + r.logSet + " { ip saddr . th sport . ip daddr . th dport . meta l4proto }"
					switch p := strings.ToLower(str(e, "IPProtocol")); {
					case pm == "":
						fmt.Fprintf(&b, "    %s meta l4proto { tcp, udp }%s %s comment %q\n", line, note, r.verdict(), comment)
					case p == "tcp" || p == "udp" || p == "6" || p == "17":
						line += note
					}
				}
				fmt.Fprintf(&b, "    %s %s comment %q\n", line, r.verdict(), comment)
			}
		}
	}
	b.WriteString("  }\n")
	return b.String()
}

// fpLabel names a policy: a hierarchical policy's short name, a network
// policy's name.
func fpLabel(p obj) string {
	if l := str(p, "shortName"); l != "" {
		return l
	}
	return str(p, "name")
}

// fwConn is one connection as the Go evaluation sees it.
type fwConn struct {
	src, dst netip.Addr
	proto    string // tcp or udp
	port     int
	// tags and sa are the source's network tags and service account, for
	// the VPC rules' sourceTags and sourceServiceAccounts (ingress).
	tags []string
	sa   string
}

// fwDecision is the evaluation's result.
type fwDecision struct {
	allow bool
	// vpc is the deciding VPC firewall rule, nil when a policy rule or an
	// implied rule decided.
	vpc *fwRule
	// rule and policy are the deciding policy rule and its policy, of
	// the stage stage.
	rule, policy obj
	stage        fwStage
}

// fwDecide evaluates stages for c in direction dir, in their order.
func fwDecide(stages []fwStage, dir string, c fwConn) fwDecision {
	for _, st := range stages {
		if st.policy == nil {
			for i := range st.vpc {
				r := st.vpc[i]
				if vpcRuleHolds(r, dir, c) {
					return fwDecision{allow: !r.deny, vpc: &r}
				}
			}
			continue
		}
	rules:
		for _, r := range st.rules {
			if !fpRuleHolds(r, dir, c) {
				continue
			}
			switch r.action {
			case "allow":
				return fwDecision{allow: true, rule: r.o, policy: st.policy, stage: st}
			case "deny":
				return fwDecision{allow: false, rule: r.o, policy: st.policy, stage: st}
			}
			break rules // goto_next
		}
	}
	return fwDecision{allow: dir == "EGRESS"}
}

// vpcRuleHolds is whether a VPC firewall rule's match holds c.
func vpcRuleHolds(r fwRule, dir string, c fwConn) bool {
	if dir == "EGRESS" {
		return egressMatches(r, c.src, netip.AddrPortFrom(c.dst, uint16(c.port)), c.proto)
	}
	matched := anyRangeHolds(strsAny(r.o["sourceRanges"]), c.src) || anyIn(c.tags, strsAny(r.o["sourceTags"])) ||
		(c.sa != "" && hasStr(strsAny(r.o["sourceServiceAccounts"]), c.sa))
	if !matched {
		return false
	}
	if dst := strsAny(r.o["destinationRanges"]); len(dst) > 0 && !anyRangeHolds(dst, c.dst) {
		return false
	}
	entries := sliceOf(r.o["allowed"])
	if r.deny {
		entries = sliceOf(r.o["denied"])
	}
	for _, e := range entries {
		if entryHolds(objOf(e), c.proto, c.port) {
			return true
		}
	}
	return false
}

// fpRuleHolds is whether a resolved policy rule's match holds c.
func fpRuleHolds(r fpResolved, dir string, c fwConn) bool {
	if !r.anySrc && !anyRangeHolds(r.srcs, c.src) {
		return false
	}
	if !r.anyDst && !anyRangeHolds(r.dsts, c.dst) {
		return false
	}
	for _, e := range r.l4 {
		if entryHolds(e, c.proto, c.port) {
			return true
		}
	}
	return false
}
