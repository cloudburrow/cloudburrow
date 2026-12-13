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
	// srcCtx and dstCtx are the rule's network contexts
	// (understand-network-contexts) as address ranges, nil for none.
	srcCtx, dstCtx *fpCtx
	// logSet is the nftables set the rule's logged connections are noted
	// in: on a VM instance's guest the set fpLogSetName names (fwlog.go,
	// enableLogging); on a Kubernetes Engine node the one gkeLogged names
	// (GKEPolicyLogSetPrefix, gkenodes.go); "" when it logs none.
	logSet string
}

// fpCtx is a network context as the addresses it holds: those in ranges,
// or with neg every address but those.
type fpCtx struct {
	ranges []string
	neg    bool
}

// holds is whether the context holds a.
func (c *fpCtx) holds(a netip.Addr) bool {
	return c == nil || anyRangeHolds(c.ranges, a) != c.neg
}

// nft is the context as an nftables match of kw's (ip or ip6) field (saddr,
// or "ct original ... daddr" for egress), ok false when it holds no
// address of the family.
func (c *fpCtx) nft(field string, v6 bool) (string, bool) {
	if c == nil {
		return "", true
	}
	fam := byFamily(c.ranges, v6)
	switch {
	case c.neg && len(fam) == 0:
		return "", true // every address of the family
	case c.neg:
		return field + " != " + nftSet(fam), true
	case len(fam) == 0:
		return "", false
	}
	return field + " " + nftSet(fam), true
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
	_, gkeNode := s.gkeNodes[v.rel]
	for i := range stages {
		if stages[i].policy == nil {
			continue
		}
		stages[i].rules = s.fpResolveLocked(stages[i].policy, v, dir, members, vmTags)
		if gkeNode || v.gateway || v.speaker {
			// Policy rules' logs are read from VM instances' guests only
			// (fwlog.go).
			for j := range stages[i].rules {
				stages[i].rules[j].logSet = ""
			}
		}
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
// A rule whose target type is INTERNAL_MANAGED_LB targets load balancers'
// proxies, never an instance (fpLBDecideLocked).
func fpRuleApplies(r obj, v vmNet, vmTags func() []string) bool {
	if str(r, "targetType") == "INTERNAL_MANAGED_LB" {
		return false
	}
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
		out = append(out, s.fpResolveRuleLocked(policy, r, v.network, regionOfZone(v.zone), dir, members))
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].prio < out[j].prio })
	return out
}

// fpResolveRuleLocked resolves one rule of policy for a target on network
// in region: its address groups to their items, its source secure tags to
// the internal addresses of the VMs that carry them (on network or, as
// Google matches them, a network peered with it, #2359), its network
// contexts to the ranges they hold. members are network's VM interfaces
// when the caller has them (nil: found when a rule needs them).
func (s *Server) fpResolveRuleLocked(policy, r obj, network, region, dir string, members []vmNet) fpResolved {
	p, _ := r["priority"].(float64)
	m := objOf(r["match"])
	x := fpResolved{o: r, prio: int(p), action: str(r, "action")}
	srcIP, dstIP := strsAny(m["srcIpRanges"]), strsAny(m["destIpRanges"])
	srcAG, dstAG := strsAny(m["srcAddressGroups"]), strsAny(m["destAddressGroups"])
	srcTags := fpTagNames(m, "srcSecureTags")
	// FQDN objects (#2561, fwfqdn.go): the addresses their names last
	// resolved to through the network's Cloud DNS in the target's region;
	// a name that resolves to none is ignored, the rest of the rule kept.
	srcFQ, dstFQ := strsAny(m["srcFqdns"]), strsAny(m["destFqdns"])
	x.anySrc = len(srcIP) == 0 && len(srcAG) == 0 && len(listOf(m["srcSecureTags"])) == 0 && len(srcFQ) == 0
	x.anyDst = len(dstIP) == 0 && len(dstAG) == 0 && len(dstFQ) == 0
	x.srcs = append(x.srcs, srcIP...)
	x.srcs = append(x.srcs, s.addressGroupItemsLocked(srcAG)...)
	if dir == "INGRESS" {
		x.srcs = append(x.srcs, s.fqdnAddrsLocked(network, region, srcFQ)...)
	} else {
		x.dsts = append(x.dsts, s.fqdnAddrsLocked(network, region, dstFQ)...)
	}
	if len(srcTags) > 0 {
		x.srcs = append(x.srcs, s.fpTaggedSourcesLocked(policy, srcTags, network, members)...)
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
	if c := fpNetworkContext(r, "src"); c != "" && dir == "INGRESS" {
		x.srcCtx = s.fpContextRangesLocked(c, network, strsAny(m["srcNetworks"]), true)
	}
	if c := fpNetworkContext(r, "dest"); c != "" && dir == "EGRESS" {
		x.dstCtx = s.fpContextRangesLocked(c, network, nil, false)
	}
	if r["enableLogging"] == true && (x.action == "allow" || x.action == "deny") {
		x.logSet = fpLogSetName(policy, r)
	}
	return x
}

// fpTaggedSourcesLocked are the internal addresses of the VMs that carry
// one of tags: VMs of network and of the networks network is ACTIVE-peered
// with, a tag whose key names a network matching only that network's VMs
// (firewall/docs/tags-firewalls-overview, re-read 2026-12-02: "you can use
// secure tags to identify VM network interfaces in peered networks", when
// "The tag key purpose-data attribute specifies the other VPC network (or
// parent organization containing the other VPC network)"). A regional
// policy's source tags match only the VMs of its region.
func (s *Server) fpTaggedSourcesLocked(policy obj, tags []string, network string, members []vmNet) []string {
	if members == nil {
		members = s.networkMembersLocked(network)
	}
	all := append([]vmNet(nil), members...)
	for _, n := range s.peeredNetworksLocked(network) {
		all = append(all, s.networkMembersLocked(n)...)
	}
	scope := map[string]string{}
	for _, t := range tags {
		if s.opts.FirewallTag != nil {
			scope[t], _, _ = s.opts.FirewallTag(t)
		}
	}
	region := lastSeg(str(policy, "region"))
	var out []string
	for _, mv := range all {
		if region != "" && regionOfZone(mv.zone) != region {
			continue
		}
		carried := false
		for _, t := range s.secureTagsLocked(mv.rel) {
			if n, named := scope[t]; named && (n == "" || fpTargetRel(n) == mv.network) {
				carried = true
			}
		}
		if !carried {
			continue
		}
		if mv.ip != "" {
			out = append(out, mv.ip)
		}
		if mv.ip6 != "" {
			out = append(out, mv.ip6)
		}
	}
	return out
}

// Google's ranges that reach a VM over paths Google counts as non-internet
// (understand-network-contexts: "health-check probers, IAP"): the health
// check probers' (35.191.0.0/16, 130.211.0.0/22) and IAP's TCP
// forwarding's (35.235.240.0/20).
var fpGoogleNonInternet = []string{"35.191.0.0/16", "130.211.0.0/22", "35.235.240.0/20"}

// Google APIs' private ranges (private.googleapis.com and
// restricted.googleapis.com), non-internet destinations.
var fpGoogleAPIRanges = []string{"199.36.153.8/30", "199.36.153.4/30"}

// fpContextRangesLocked is a network context of a target on network as
// address ranges (understand-network-contexts, re-read 2026-12-02):
//
//   - INTRA_VPC: the network's own subnet ranges (primary, secondary and
//     internal IPv6);
//   - VPC_NETWORKS: those of each of nets that is network, ACTIVE-peered
//     with it or a VPC spoke on its Network Connectivity Center hub
//     whose routes it imports (#2400, ncc.go); a
//     network deleted, or not connected, holds nothing;
//   - NON_INTERNET: the network's and its peers' ranges, the ranges it
//     imports from its hub's VPC spokes, and Google's
//     non-internet ranges, and for a destination this machine's own
//     networks too (PrivateRanges and the cluster's, where the Google APIs
//     a VM reaches are served, and the metadata server), and Google APIs'
//     private ranges;
//   - INTERNET: every other address.
func (s *Server) fpContextRangesLocked(ctx, network string, nets []string, src bool) *fpCtx {
	switch ctx {
	case "INTRA_VPC":
		return &fpCtx{ranges: s.fpNetworkRangesLocked(network)}
	case "VPC_NETWORKS":
		peers := map[string]bool{network: true}
		for _, n := range s.peeredNetworksLocked(network) {
			peers[n] = true
		}
		// VPC spokes on the network's hub (#2400).
		for _, n := range s.nccImportedNetworksLocked(network) {
			peers[n] = true
		}
		var out []string
		for _, n := range nets {
			if rel := fpTargetRel(n); peers[rel] {
				out = append(out, s.fpNetworkRangesLocked(rel)...)
			}
		}
		return &fpCtx{ranges: out}
	}
	non := s.fpNetworkRangesLocked(network)
	for _, n := range s.peeredNetworksLocked(network) {
		non = append(non, s.fpNetworkRangesLocked(n)...)
	}
	// What the network imports from its hub's VPC spokes (#2400).
	ncc4, ncc6 := s.nccImportedRangesLocked(network)
	non = append(append(non, ncc4...), ncc6...)
	non = append(non, fpGoogleNonInternet...)
	if !src {
		non = append(non, PrivateRanges...)
		non = append(non, ClusterCIDRs...)
		non = append(non, "169.254.169.254/32")
		non = append(non, fpGoogleAPIRanges...)
	}
	return &fpCtx{ranges: non, neg: ctx == "INTERNET"}
}

// fpNetworkRangesLocked are a network's subnets' ranges: primary,
// secondary and internal IPv6.
func (s *Server) fpNetworkRangesLocked(network string) []string {
	var out []string
	for k, o := range s.res {
		if !strings.Contains(k, "/subnetworks/") || str(o, "network") != network {
			continue
		}
		if c := str(o, "ipCidrRange"); c != "" {
			out = append(out, c)
		}
		for _, r := range listOf(o["secondaryIpRanges"]) {
			if c := str(objOf(r), "ipCidrRange"); c != "" {
				out = append(out, c)
			}
		}
		if c := str(o, "internalIpv6Prefix"); c != "" {
			out = append(out, c)
		} else if c := str(o, "ipv6CidrRange"); c != "" {
			out = append(out, c)
		}
	}
	sort.Strings(out)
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
				ctx, ok := r.srcCtx.nft(kw+" saddr", fam)
				if !ok || (fam && self.ip6 == "" && r.srcCtx != nil && r.anySrc) {
					continue
				}
				switch {
				case r.anySrc && ctx != "":
					match = ctx
					ctx = ""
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
				if ctx != "" {
					match += " " + ctx
				}
				if !r.anyDst {
					if len(fdst) == 0 {
						continue
					}
					match += " " + kw + " daddr " + nftSet(fdst)
				}
			} else {
				ctx, ok := r.dstCtx.nft("ct original "+kw+" daddr", fam)
				if !ok || (fam && self.ip6 == "" && r.dstCtx != nil) {
					continue
				}
				switch {
				case r.anyDst && ctx != "":
					match = ctx
					ctx = ""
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
				if ctx != "" {
					match += " " + ctx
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
				// A Kubernetes Engine node's set (gkeLogged) is IPv4 only.
				gkeSet := strings.HasPrefix(r.logSet, GKEPolicyLogSetPrefix)
				if gkeSet && !fam && r.action != "goto_next" {
					// Logged rules note their TCP and UDP connections
					// (Firewall Rules Logging records only those).
					note := " add @" + r.logSet + " { ip saddr . th sport . ip daddr . th dport . meta l4proto }"
					switch p := strings.ToLower(str(e, "IPProtocol")); {
					case pm == "":
						fmt.Fprintf(&b, "    %s meta l4proto { tcp, udp }%s %s comment %q\n", line, note, r.verdict(), comment)
					case p == "tcp" || p == "udp" || p == "6" || p == "17":
						line += note
					}
				} else if r.logSet != "" && !gkeSet {
					// Firewall Rules Logging (fwlog.go): the connection's
					// 5-tuple noted in the rule's set, TCP and UDP only.
					fmt.Fprintf(&b, "    %s meta l4proto { tcp, udp } update @%s { %s saddr . th sport . %s daddr . th dport . meta l4proto }\n",
						line, fpLogSetFamily(r.logSet, fam), kw, kw)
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
	if !r.srcCtx.holds(c.src) || !r.dstCtx.holds(c.dst) {
		return false
	}
	for _, e := range r.l4 {
		if entryHolds(e, c.proto, c.port) {
			return true
		}
	}
	return false
}
