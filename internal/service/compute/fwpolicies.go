package compute

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Firewall policies (#2359): hierarchical firewall policies
// (firewallPolicies, of an organization or folder), global network
// firewall policies (networkFirewallPolicies) and regional network
// firewall policies (regionNetworkFirewallPolicies), from the v1 REST
// reference and discovery document and Cloud NGFW's pages (re-read
// 2026-12-01: firewall/docs/firewall-policies-rule-details,
// pre-defined-rules, quotas, manage-hierarchical-firewall-policies,
// use-network-firewall-policies, firewall-policies-rule-eval-order):
//
//   - a hierarchical policy is made under parentId (organizations/N or
//     folders/N) with a shortName (RFC 1035, 1 to 63 characters); its name
//     and id are a number Google gives it. A network policy is made in a
//     project, globally or in a region, with a name;
//   - every policy is made with the four predefined rules Google adds, of
//     priorities 2147483644 to 2147483647 (goto_next for all IPv6 and all
//     IPv4 traffic, each direction), which cannot be changed or removed;
//     a user's rule has a priority of 0 to 2147483547, unique in its
//     policy;
//   - a rule's action is allow, deny or goto_next (apply_security_profile_group
//     needs Cloud NGFW Enterprise's firewall endpoints and security profile
//     groups, which are not served: 501; a regional policy refuses it, as
//     Google's does); its direction is required; its match needs at least
//     one layer 4 config and, for ingress, a source (srcIpRanges,
//     srcAddressGroups or srcSecureTags) or, for egress, a destination
//     (destIpRanges or destAddressGroups); a goto_next rule cannot log;
//   - FQDN objects, geolocation objects (region codes), Google Threat
//     Intelligence lists and network contexts (srcNetworkType,
//     srcNetworkContext, srcNetworks, destNetworkType, destNetworkContext)
//     answer 501: their sources are Google's DNS answers, its geolocation
//     database and its threat feeds, which have no local equivalent here;
//     so do the INTERNAL_MANAGED_LB target type, packet mirroring rules,
//     RDMA and ULL policy types, and the policies' IAM methods;
//   - an association attaches a hierarchical policy to an organization or
//     folder, one policy a node, and a network policy to a network, one
//     global policy a network; replaceExistingAssociation moves a node's
//     or network's association to this policy; a policy with an
//     association cannot be deleted.
//
// Enforcement is fwpolicyeval.go's.

// orgPolicyPrefix is the relative name of every hierarchical policy.
const orgPolicyPrefix = "locations/global/firewallPolicies/"

// orgOpsPrefix is the relative name of every organization operation.
const orgOpsPrefix = "locations/global/operations/"

const (
	fpOrg    = "org"
	fpGlobal = "global"
	fpRegion = "region"
)

// fpMaxUserPriority is the largest priority a user's rule may have; the
// priorities above it are Google's (firewall-policies-rule-details,
// "Priority").
const fpMaxUserPriority = 2147483547

// Per-rule limits (firewall/docs/quotas, "Limits", and the
// FirewallPolicyRuleMatcher reference).
const (
	fpMaxRanges        = 5000
	fpMaxAddressGroups = 10
	fpMaxSecureTags    = 256
	fpMaxTargetSAs     = 10
)

var fpShortNameRE = regexp.MustCompile(`^[a-z]([-a-z0-9]{0,61}[a-z0-9])?$`)

// fpLoc locates a policy collection.
type fpLoc struct {
	kind            string // fpOrg, fpGlobal or fpRegion
	project, region string
}

func (l fpLoc) coll() string {
	switch l.kind {
	case fpOrg:
		return strings.TrimSuffix(orgPolicyPrefix, "/")
	case fpRegion:
		return "projects/" + l.project + "/regions/" + l.region + "/firewallPolicies"
	}
	return "projects/" + l.project + "/global/firewallPolicies"
}

// opType is the operationType Google gives an operation of this kind of
// policy (the recorded operations of firewall-policy calls: org policies'
// createFirewallPolicy and the like, network policies'
// compute.networkFirewallPolicy.VERB).
func (l fpLoc) opType(verb string) string {
	if l.kind == fpOrg {
		return map[string]string{"insert": "createFirewallPolicy", "patch": "updateFirewallPolicy", "delete": "deleteFirewallPolicy",
			"addRule": "addFirewallRuleToFirewallPolicy", "patchRule": "patchFirewallRuleInFirewallPolicy",
			"removeRule": "removeFirewallRuleFromFirewallPolicy", "addAssociation": "addAssociationToFirewallPolicy",
			"removeAssociation": "removeAssociationFromFirewallPolicy", "move": "moveFirewallPolicy",
			"cloneRules": "cloneRulesToFirewallPolicy"}[verb]
	}
	if l.kind == fpRegion {
		return "compute.regionNetworkFirewallPolicies." + verb
	}
	return "compute.networkFirewallPolicy." + verb
}

// fpDone records a finished operation of verb on the policy o.
func (s *Server) fpDone(l fpLoc, verb string, o obj) (obj, error) {
	rel := str(o, "selfLink")
	if l.kind != fpOrg {
		scope := "global"
		if l.kind == fpRegion {
			scope = "regions/" + l.region
		}
		op := s.newOpLocked(l.project, scope, l.opType(verb), rel)
		op["targetId"] = o["id"]
		return op, s.saveLocked()
	}
	org := s.fpOrgOf(str(o, "parent"))
	name := "org-" + org + "-operation-" + strconvU(uint64(s.opts.Now().UnixMilli())) + "-" + randHex(6)
	now := s.stamp()
	op := obj{"kind": "compute#operation", "id": newID(), "name": name, "operationType": l.opType(verb),
		"targetLink": rel, "targetId": o["id"], "status": "DONE", "user": "cloudburrow@localhost", "progress": 100.0,
		"insertTime": now, "startTime": now, "endTime": now, "selfLink": orgOpsPrefix + name}
	s.ops[orgOpsPrefix+name] = op
	return op, s.saveLocked()
}

// fpOrgOf is the organization number a hierarchical policy's parent is
// in: the local organization's for a folder.
func (s *Server) fpOrgOf(parent string) string {
	if strings.HasPrefix(parent, "organizations/") {
		return strings.TrimPrefix(parent, "organizations/")
	}
	if s.opts.NodeAncestry != nil {
		if a := s.opts.NodeAncestry(parent); len(a) > 0 {
			return strings.TrimPrefix(a[len(a)-1], "organizations/")
		}
	}
	return "0"
}

// DoOrg serves a call under /compute/v1/locations/global/: hierarchical
// firewall policies and the organization operations.
func (s *Server) DoOrg(method string, parts []string, query map[string][]string, body obj) (obj, error) {
	if body == nil {
		body = obj{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out, err := s.doOrgLocked(method, parts, query, body)
	return deepCopy(out).(obj), err
}

// CallOrg is DoOrg as the console makes it: path after
// /compute/v1/locations/global/, the result rendered with relative links.
func (s *Server) CallOrg(method, path string, query map[string][]string, body obj) (obj, error) {
	out, err := s.DoOrg(method, strings.Split(strings.Trim(path, "/"), "/"), query, body)
	if err != nil || out == nil {
		return out, err
	}
	b, _ := json.Marshal(renderAny(out, ""))
	var m obj
	_ = json.Unmarshal(b, &m)
	return m, nil
}

func (s *Server) doOrgLocked(method string, p []string, q map[string][]string, b obj) (obj, error) {
	// p is the path after locations/global/.
	if len(p) >= 1 && p[0] == "operations" {
		switch {
		case len(p) == 1 && method == http.MethodGet:
			var all []obj
			parent := first(q, "parentId")
			var keys []string
			for k := range s.ops {
				if strings.HasPrefix(k, orgOpsPrefix) {
					keys = append(keys, k)
				}
			}
			sort.Strings(keys)
			for _, k := range keys {
				if parent == "" || strings.HasPrefix(str(s.ops[k], "name"), "org-"+strings.TrimPrefix(parent, "organizations/")+"-") {
					all = append(all, s.ops[k])
				}
			}
			items, next, err := page(all, q)
			if err != nil {
				return nil, err
			}
			out := obj{"kind": "compute#operationList", "id": "locations/global/operations", "items": items, "selfLink": "locations/global/operations"}
			if items == nil {
				out["items"] = []obj{}
			}
			if next != "" {
				out["nextPageToken"] = next
			}
			return out, nil
		case len(p) == 2 && method == http.MethodGet:
			o, ok := s.ops[orgOpsPrefix+p[1]]
			if !ok {
				return nil, notFound(orgOpsPrefix + p[1])
			}
			return o, nil
		case len(p) == 2 && method == http.MethodDelete:
			if _, ok := s.ops[orgOpsPrefix+p[1]]; !ok {
				return nil, notFound(orgOpsPrefix + p[1])
			}
			delete(s.ops, orgOpsPrefix+p[1])
			return nil, s.saveLocked()
		}
		return nil, unimplemented("%s %slocations/global/%s", method, Prefix, strings.Join(p, "/"))
	}
	if len(p) >= 1 && p[0] == "firewallPolicies" {
		return s.firewallPolicies(call{method: method, query: q, body: b}, fpLoc{kind: fpOrg}, p[1:])
	}
	return nil, unimplemented("%s %slocations/global/%s is not served: the organization-level Compute Engine API serves firewall policies and their operations (#2359)",
		method, Prefix, strings.Join(p, "/"))
}

// firewallPolicies serves one collection of policies; p is the path after
// .../firewallPolicies.
func (s *Server) firewallPolicies(c call, l fpLoc, p []string) (obj, error) {
	get, post, del, patch := c.method == http.MethodGet, c.method == http.MethodPost, c.method == http.MethodDelete, c.method == http.MethodPatch
	n := len(p)
	switch {
	case n == 0 && get:
		return s.listFirewallPolicies(c, l)
	case n == 0 && post:
		return s.insertFirewallPolicy(c, l)
	case n == 1 && get && p[0] == "listAssociations" && l.kind == fpOrg:
		return s.listFPAssociations(c)
	case n == 1 && get && p[0] == "getEffectiveFirewalls" && l.kind == fpRegion:
		return s.regionEffectiveFirewalls(c, l)
	}
	if n == 0 {
		return nil, unimplemented("%s on %s", c.method, l.coll())
	}
	rel := l.coll() + "/" + p[0]
	o, ok := s.res[rel]
	if n >= 2 && (p[1] == "getIamPolicy" || p[1] == "setIamPolicy" || p[1] == "testIamPermissions") {
		return nil, unimplemented("%s on a firewall policy: firewall policies keep no allow policy of their own here; the project's or organization's applies (#2359)", p[1])
	}
	if n >= 2 && strings.Contains(p[1], "PacketMirroringRule") {
		return nil, unimplemented("%s: packet mirroring rules need Network Security Integration's mirroring endpoints, which are not served (#2359)", p[1])
	}
	if !ok {
		return nil, notFound(rel)
	}
	s.fpRefreshLocked(o)
	verb := ""
	if n == 2 {
		verb = p[1]
	}
	switch {
	case n == 1 && get:
		return o, nil
	case n == 1 && del:
		return s.deleteFirewallPolicy(l, rel, o)
	case n == 1 && patch:
		return s.patchFirewallPolicy(c, l, rel, o)
	case post && verb == "addRule":
		return s.addFPRule(c, l, o)
	case get && verb == "getRule":
		r, _, err := fpRuleAt(o, c.query)
		return r, err
	case post && verb == "patchRule":
		return s.patchFPRule(c, l, o)
	case post && verb == "removeRule":
		return s.removeFPRule(c, l, o)
	case post && verb == "addAssociation":
		return s.addFPAssociation(c, l, o)
	case get && verb == "getAssociation":
		a, _, err := fpAssociationNamed(o, first(c.query, "name"))
		return a, err
	case post && verb == "removeAssociation":
		return s.removeFPAssociation(c, l, o)
	case post && verb == "patchAssociation":
		return s.patchFPAssociation(c, l, o)
	case post && verb == "cloneRules":
		return s.cloneFPRules(c, l, o)
	case post && verb == "move" && l.kind == fpOrg:
		return s.moveFirewallPolicy(c, l, o)
	}
	return nil, unimplemented("%s on %s/%s", c.method, rel, verb)
}

func (s *Server) listFirewallPolicies(c call, l fpLoc) (obj, error) {
	if l.kind != fpOrg {
		out, err := s.listOut("compute#firewallPolicyList", l.coll(), s.res, c.query)
		if err == nil {
			for _, it := range out["items"].([]obj) {
				s.fpRefreshLocked(it)
			}
		}
		return out, err
	}
	parent := first(c.query, "parentId")
	if parent == "" {
		return nil, invalid("Invalid value for field 'parentId': ''. Must be organizations/{organization_id} or folders/{folder_id}.")
	}
	f, err := parseFilter(first(c.query, "filter"))
	if err != nil {
		return nil, err
	}
	var keys []string
	for k, o := range s.res {
		if strings.HasPrefix(k, orgPolicyPrefix) && str(o, "parent") == parent {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var all []obj
	for _, k := range keys {
		s.fpRefreshLocked(s.res[k])
		if f.match(s.res[k]) {
			all = append(all, s.res[k])
		}
	}
	items, next, err := page(all, c.query)
	if err != nil {
		return nil, err
	}
	out := obj{"kind": "compute#firewallPolicyList", "id": "locations/global/firewallPolicies", "items": items}
	if items == nil {
		out["items"] = []obj{}
	}
	if next != "" {
		out["nextPageToken"] = next
	}
	return out, nil
}

// checkFPParent checks a hierarchical policy's parent.
func (s *Server) checkFPParent(parent string) error {
	if !strings.HasPrefix(parent, "organizations/") && !strings.HasPrefix(parent, "folders/") {
		return invalid("Invalid value for field 'parentId': '%s'. Must be organizations/{organization_id} or folders/{folder_id}.", parent)
	}
	if s.opts.CheckParent == nil {
		return unimplemented("hierarchical firewall policies need Resource Manager's organization and folders: run the instance with resourcemanager served (#2359)")
	}
	if err := s.opts.CheckParent(parent); err != nil {
		return errf(http.StatusNotFound, "notFound", "The resource '%s' was not found", parent)
	}
	return nil
}

func (s *Server) insertFirewallPolicy(c call, l fpLoc) (obj, error) {
	b := c.body
	o := obj{"kind": "compute#firewallPolicy", "id": newID(), "creationTimestamp": s.stamp(), "fingerprint": newFingerprint()}
	if d := str(b, "description"); d != "" {
		o["description"] = d
	}
	if len(listOf(b["associations"])) > 0 {
		return nil, invalid("FirewallPolicy may not specify associations on creation.")
	}
	var rel string
	switch l.kind {
	case fpOrg:
		if str(b, "name") != "" {
			return nil, invalid("FirewallPolicy may not specify a name. One will be provided.")
		}
		parent := first(c.query, "parentId")
		if parent == "" {
			parent = str(b, "parent")
		}
		if err := s.checkFPParent(parent); err != nil {
			return nil, err
		}
		short := str(b, "shortName")
		if short == "" {
			short = str(b, "displayName") // the deprecated field
		}
		if !fpShortNameRE.MatchString(short) {
			return nil, invalid("Invalid value for field 'resource.shortName': '%s'. Must be a match of regex '[a-z]([-a-z0-9]*[a-z0-9])?'", short)
		}
		for k, x := range s.res {
			if strings.HasPrefix(k, orgPolicyPrefix) && str(x, "parent") == parent && str(x, "shortName") == short {
				return nil, errf(http.StatusConflict, "alreadyExists", "The firewall policy with short name '%s' already exists under %s.", short, parent)
			}
		}
		// A number of 9 to 15 digits, which gcloud takes for an ID rather
		// than a short name.
		id := strconv.FormatUint(uint64(s.opts.Now().UnixNano()/1000)%900000000000+100000000000+uint64(len(s.res)), 10)
		for s.res[orgPolicyPrefix+id] != nil {
			id = strconv.FormatUint(mustUint(id)+1, 10)
		}
		o["id"], o["name"], o["shortName"], o["displayName"], o["parent"] = id, id, short, short, parent
		rel = orgPolicyPrefix + id
	default:
		name := str(b, "name")
		if err := checkName("resource.name", name); err != nil {
			return nil, err
		}
		if t := str(b, "policyType"); t != "" && t != "VPC_POLICY" {
			return nil, unimplemented("policyType %s: RDMA and ULL network profiles are not served; only VPC_POLICY is (#2359)", t)
		}
		rel = l.coll() + "/" + name
		if _, ok := s.res[rel]; ok {
			return nil, errf(http.StatusConflict, "alreadyExists", "The resource '%s' already exists", rel)
		}
		o["name"], o["policyType"] = name, "VPC_POLICY"
		if l.kind == fpRegion {
			o["region"] = "projects/" + l.project + "/regions/" + l.region
		}
	}
	o["selfLink"] = rel
	rules := fpDefaultRules(l)
	if in := listOf(b["rules"]); len(in) > 0 {
		user, err := s.fpRulesFrom(l, in)
		if err != nil {
			return nil, err
		}
		rules = fpMergeRules(user, rules)
	}
	o["rules"] = rules
	fpTally(o)
	s.res[rel] = norm(o)
	return s.fpDone(l, "insert", s.res[rel])
}

func mustUint(s string) uint64 {
	n, _ := strconv.ParseUint(s, 10, 64)
	return n
}

// fpDefaultRules are the rules Google adds to every new policy
// (firewall/docs/pre-defined-rules and recorded responses): goto_next for
// all IPv6 and all IPv4 traffic in each direction, at the four lowest
// priorities. A network policy's carry targetType INSTANCES, and a
// hierarchical policy's IPv6 rules are described as such.
func fpDefaultRules(l fpLoc) []any {
	var out []any
	for i, d := range []struct{ dir, rng string }{{"EGRESS", "::/0"}, {"INGRESS", "::/0"}, {"EGRESS", "0.0.0.0/0"}, {"INGRESS", "0.0.0.0/0"}} {
		desc := "default " + strings.ToLower(d.dir) + " rule"
		if l.kind == fpOrg && d.rng == "::/0" {
			desc += " ipv6"
		}
		m := obj{"layer4Configs": []any{obj{"ipProtocol": "all"}}}
		if d.dir == "EGRESS" {
			m["destIpRanges"] = []any{d.rng}
		} else {
			m["srcIpRanges"] = []any{d.rng}
		}
		r := obj{"kind": "compute#firewallPolicyRule", "priority": float64(2147483644 + i), "action": "goto_next", "direction": d.dir,
			"description": desc, "enableLogging": false, "match": m, "ruleTupleCount": 2.0}
		if l.kind != fpOrg {
			r["targetType"] = "INSTANCES"
		}
		out = append(out, r)
	}
	return out
}

// fpMergeRules is user's rules with the predefined ones of def that user
// does not name, by priority.
func fpMergeRules(user, def []any) []any {
	have := map[float64]bool{}
	for _, r := range user {
		have[objOf(r)["priority"].(float64)] = true
	}
	out := append([]any{}, user...)
	for _, r := range def {
		if !have[objOf(r)["priority"].(float64)] {
			out = append(out, r)
		}
	}
	sortFPRules(out)
	return out
}

func sortFPRules(l []any) {
	sort.SliceStable(l, func(i, j int) bool {
		a, _ := objOf(l[i])["priority"].(float64)
		b, _ := objOf(l[j])["priority"].(float64)
		return a < b
	})
}

// fpFlatten is in with each list inside it spliced in its place.
func fpFlatten(in []any) []any {
	var out []any
	for _, e := range in {
		if l, ok := e.([]any); ok {
			out = append(out, fpFlatten(l)...)
		} else {
			out = append(out, e)
		}
	}
	return out
}

// fpRulesFrom checks a policy's rules as an insert or patch gives them:
// a predefined rule may be given back unchanged, never changed. A list
// inside the list is read as its rules: Google's JSON reader flattens a
// nested array in a repeated field, and hashicorp/google's
// google_compute_network_firewall_policy_with_rules sends its predefined
// rules that way ([rule, [predefined...]], provider 8.12.0).
func (s *Server) fpRulesFrom(l fpLoc, in []any) ([]any, error) {
	in = fpFlatten(in)
	def := map[float64]obj{}
	for _, r := range fpDefaultRules(l) {
		def[objOf(r)["priority"].(float64)] = objOf(r)
	}
	var out []any
	seen := map[float64]bool{}
	for _, e := range in {
		b := objOf(e)
		p, _ := b["priority"].(float64)
		if seen[p] {
			return nil, invalid("Can't have rules with the same priorities.")
		}
		seen[p] = true
		if d, ok := def[p]; ok {
			if !fpSameRule(b, d) {
				return nil, invalid("Invalid value for field 'priority': '%d'. The rule at priority %d is a predefined rule, which cannot be modified.", int64(p), int64(p))
			}
			out = append(out, d)
			continue
		}
		r, err := s.fpRuleFrom(l, b)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}

// fpSameRule is whether b states the predefined rule d (output fields
// aside).
func fpSameRule(b, d obj) bool {
	for _, k := range []string{"action", "direction"} {
		if v := str(b, k); v != "" && v != str(d, k) {
			return false
		}
	}
	bm, dm := objOf(b["match"]), objOf(d["match"])
	for _, k := range []string{"srcIpRanges", "destIpRanges"} {
		if v := strsAny(bm[k]); len(v) > 0 && !equalJSON(v, strsAny(dm[k])) {
			return false
		}
	}
	return b["disabled"] != true && b["enableLogging"] != true
}

// fpRuleFrom checks one rule a user gives and makes it as stored.
func (s *Server) fpRuleFrom(l fpLoc, b obj) (obj, error) {
	pv, ok := b["priority"].(float64)
	if !ok {
		return nil, required("rule.priority")
	}
	if pv < 0 || pv > fpMaxUserPriority || pv != float64(int64(pv)) {
		return nil, invalid("Invalid value for field 'rule.priority': '%v'. The priority must be an integer between 0 and %d: priorities above it are reserved for predefined rules.", pv, fpMaxUserPriority)
	}
	action := str(b, "action")
	switch action {
	case "allow", "deny", "goto_next":
	case "apply_security_profile_group":
		if l.kind == fpRegion {
			return nil, invalid("Invalid value for field 'rule.action': 'apply_security_profile_group'. A regional network firewall policy cannot use the apply_security_profile_group action.")
		}
		return nil, unimplemented("action apply_security_profile_group: Cloud NGFW Enterprise's firewall endpoints and security profile groups (layer 7 inspection) are not served (#2359)")
	case "":
		return nil, required("rule.action")
	default:
		return nil, invalid("Invalid value for field 'rule.action': '%s'. Must be one of [allow, deny, goto_next, apply_security_profile_group].", action)
	}
	if str(b, "securityProfileGroup") != "" {
		return nil, invalid("Invalid value for field 'rule.securityProfileGroup': '%s'. A security profile group can be set only when the action is apply_security_profile_group.", str(b, "securityProfileGroup"))
	}
	if b["tlsInspect"] == true {
		return nil, invalid("Invalid value for field 'rule.tlsInspect': 'true'. TLS inspection can be set only when the action is apply_security_profile_group.")
	}
	dir := str(b, "direction")
	if dir == "" {
		return nil, invalid("Direction must be specified for a firewall policy rule.")
	}
	if dir != "INGRESS" && dir != "EGRESS" {
		return nil, invalid("Invalid value for field 'rule.direction': '%s'. Must be one of [EGRESS, INGRESS].", dir)
	}
	if action == "goto_next" && b["enableLogging"] == true {
		return nil, invalid("Can't specify enable_logging on a goto_next rule.")
	}
	switch t := str(b, "targetType"); t {
	case "", "INSTANCES":
	case "INTERNAL_MANAGED_LB":
		return nil, unimplemented("targetType INTERNAL_MANAGED_LB: firewall policy rules for internal Application Load Balancers' forwarding rules are not enforced here (#2359)")
	default:
		return nil, invalid("Invalid value for field 'rule.targetType': '%s'. Must be one of [INSTANCES, INTERNAL_MANAGED_LB].", t)
	}
	if len(listOf(b["targetForwardingRules"])) > 0 {
		return nil, unimplemented("targetForwardingRules: firewall policy rules for internal Application Load Balancers' forwarding rules are not enforced here (#2359)")
	}
	m := objOf(b["match"])
	if m == nil {
		return nil, required("rule.match")
	}
	l4 := listOf(m["layer4Configs"])
	if len(l4) == 0 {
		return nil, invalid("Must specify at least one destination on Firewall policy rule.")
	}
	var l4out []any
	for i, e := range l4 {
		c, err := checkL4Config(fmt.Sprintf("rule.match.layer4Configs[%d]", i), objOf(e))
		if err != nil {
			return nil, err
		}
		l4out = append(l4out, c)
	}
	// Fields one direction only takes (gcloud's rules create, the
	// rule-details page's source and destination tables).
	ingressOnly := []string{"srcAddressGroups", "srcFqdns", "srcRegionCodes", "srcThreatIntelligences", "srcSecureTags", "srcNetworkType", "srcNetworkContext", "srcNetworks"}
	egressOnly := []string{"destAddressGroups", "destFqdns", "destRegionCodes", "destThreatIntelligences", "destNetworkType", "destNetworkContext"}
	set := func(k string) bool {
		switch v := m[k].(type) {
		case []any:
			return len(v) > 0
		case string:
			return v != "" && v != "UNSPECIFIED"
		}
		return false
	}
	wrong := egressOnly
	if dir == "EGRESS" {
		wrong = ingressOnly
	}
	for _, k := range wrong {
		if set(k) {
			return nil, invalid("Invalid value for field 'rule.match.%s': ''. The field cannot be set in a rule of direction %s.", k, dir)
		}
	}
	for _, k := range []string{"srcFqdns", "destFqdns"} {
		if set(k) {
			return nil, unimplemented("match.%s: FQDN objects resolve through Cloud DNS's answers for the network, which the firewall here does not follow (#2359)", k)
		}
	}
	for _, k := range []string{"srcRegionCodes", "destRegionCodes"} {
		if set(k) {
			return nil, unimplemented("match.%s: geolocation objects need Google's IP geolocation data, which has no local equivalent (#2359)", k)
		}
	}
	for _, k := range []string{"srcThreatIntelligences", "destThreatIntelligences"} {
		if set(k) {
			return nil, unimplemented("match.%s: Google Threat Intelligence's lists are Google's feeds, which have no local equivalent (#2359)", k)
		}
	}
	for _, k := range []string{"srcNetworkType", "srcNetworkContext", "srcNetworks", "destNetworkType", "destNetworkContext", "srcNetworkScope", "destNetworkScope"} {
		if set(k) {
			return nil, unimplemented("match.%s: network contexts are not enforced here (#2359)", k)
		}
	}
	mo := obj{"layer4Configs": l4out}
	for _, k := range []string{"srcIpRanges", "destIpRanges"} {
		rs := strsAny(m[k])
		if len(rs) > fpMaxRanges {
			return nil, invalid("Invalid value for field 'rule.match.%s': the rule has %d ranges; at most %d are allowed.", k, len(rs), fpMaxRanges)
		}
		v4, v6 := false, false
		for i, r := range rs {
			if err := checkFWRange(fmt.Sprintf("rule.match.%s[%d]", k, i), r); err != nil {
				return nil, err
			}
			if strings.Contains(r, ":") {
				v6 = true
			} else {
				v4 = true
			}
		}
		if v4 && v6 {
			return nil, invalid("Invalid value for field 'rule.match.%s': a rule's ranges are all IPv4 or all IPv6, not both.", k)
		}
		if len(rs) > 0 {
			mo[k] = anyList(rs)
		}
	}
	for _, k := range []string{"srcAddressGroups", "destAddressGroups"} {
		gs := strsAny(m[k])
		if len(gs) > fpMaxAddressGroups {
			return nil, invalid("Invalid value for field 'rule.match.%s': the rule names %d address groups; at most %d are allowed.", k, len(gs), fpMaxAddressGroups)
		}
		if len(gs) == 0 {
			continue
		}
		ag, ok := s.opts.NetSec.(FirewallAddressGroups)
		if !ok {
			return nil, unimplemented("match.%s: address groups need the Network Security API, which this instance does not serve (#2359)", k)
		}
		for _, g := range gs {
			if _, ok := ag.FirewallAddressGroupItems(g); !ok {
				return nil, errf(http.StatusNotFound, "notFound", "The resource '%s' was not found", g)
			}
		}
		mo[k] = anyList(gs)
	}
	srcTags, err := s.fpSecureTags(l, "rule.match.srcSecureTags", m["srcSecureTags"])
	if err != nil {
		return nil, err
	}
	if len(srcTags) > 0 {
		mo["srcSecureTags"] = srcTags
	}
	if dir == "INGRESS" && mo["srcIpRanges"] == nil && mo["srcAddressGroups"] == nil && mo["srcSecureTags"] == nil {
		return nil, invalid("Must specify at least one source on Firewall policy rule.")
	}
	if dir == "EGRESS" && mo["destIpRanges"] == nil && mo["destAddressGroups"] == nil {
		return nil, invalid("Must specify at least one destination on Firewall policy rule.")
	}
	r := obj{"kind": "compute#firewallPolicyRule", "priority": pv, "action": action, "direction": dir, "match": mo,
		"enableLogging": b["enableLogging"] == true, "disabled": b["disabled"] == true, "description": str(b, "description")}
	if n := str(b, "ruleName"); n != "" {
		r["ruleName"] = n
	}
	if l.kind != fpOrg {
		r["targetType"] = "INSTANCES"
	}
	if tr := strsAny(b["targetResources"]); len(tr) > 0 {
		if l.kind != fpOrg {
			return nil, invalid("Invalid value for field 'rule.targetResources': only a hierarchical firewall policy's rules target networks.")
		}
		for _, n := range tr {
			if _, ok := s.res[fpTargetRel(n)]; !ok || !strings.Contains(fpTargetRel(n), "/global/networks/") {
				return nil, notFound(fpTargetRel(n))
			}
		}
		r["targetResources"] = anyList(tr)
	}
	sas := strsAny(b["targetServiceAccounts"])
	if len(sas) > fpMaxTargetSAs {
		return nil, invalid("Invalid value for field 'rule.targetServiceAccounts': the rule names %d service accounts; at most %d are allowed.", len(sas), fpMaxTargetSAs)
	}
	tgtTags, err := s.fpSecureTags(l, "rule.targetSecureTags", b["targetSecureTags"])
	if err != nil {
		return nil, err
	}
	if len(sas) > 0 && len(tgtTags) > 0 {
		return nil, invalid("Invalid value for field 'rule.targetSecureTags': a rule has target secure tags or target service accounts, not both.")
	}
	if len(sas) > 0 {
		r["targetServiceAccounts"] = anyList(sas)
	}
	if len(tgtTags) > 0 {
		r["targetSecureTags"] = tgtTags
	}
	r["ruleTupleCount"] = float64(fpRuleTuples(r))
	return r, nil
}

// checkL4Config checks a layer4Configs entry: a protocol name or number,
// ports only for TCP and UDP.
func checkL4Config(field string, m obj) (obj, error) {
	p := str(m, "ipProtocol")
	if p == "" {
		return nil, required(field + ".ipProtocol")
	}
	lp := strings.ToLower(p)
	if !protocols[lp] {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || n > 255 {
			return nil, invalid("Invalid value for field '%s.ipProtocol': '%s'. Invalid IP protocol specification.", field, p)
		}
	}
	out := obj{"ipProtocol": lp}
	ports := strsAny(m["ports"])
	if len(ports) > 0 && lp != "tcp" && lp != "udp" && lp != "sctp" && p != "6" && p != "17" && p != "132" {
		return nil, invalid("Invalid value for field '%s.ports': ''. Ports may be specified only with the tcp, udp and sctp protocols.", field)
	}
	for i, pt := range ports {
		mm := portRE.FindStringSubmatch(pt)
		bad := mm == nil
		if !bad {
			lo, _ := strconv.Atoi(mm[1])
			hi := lo
			if mm[2] != "" {
				hi, _ = strconv.Atoi(mm[2])
			}
			bad = lo > 65535 || hi > 65535 || hi < lo
		}
		if bad {
			return nil, invalid("Invalid value for field '%s.ports[%d]': '%s'. Invalid port specification.", field, i, pt)
		}
	}
	if len(ports) > 0 {
		out["ports"] = anyList(ports)
	}
	return out, nil
}

// fpSecureTags checks a rule's secure tags: each a GCE_FIREWALL tag value
// (tagValues/ID); a hierarchical policy takes only organization-purpose
// tags (firewall/docs/tags-firewalls-overview).
func (s *Server) fpSecureTags(l fpLoc, field string, v any) ([]any, error) {
	in := listOf(v)
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) > fpMaxSecureTags {
		return nil, invalid("Invalid value for field '%s': the rule names %d secure tags; at most %d are allowed.", field, len(in), fpMaxSecureTags)
	}
	if s.opts.FirewallTag == nil {
		return nil, unimplemented("%s: secure tags need Resource Manager's tags, which this instance does not serve (#2359)", field)
	}
	var out []any
	for i, e := range in {
		name := str(objOf(e), "name")
		if !strings.HasPrefix(name, "tagValues/") {
			return nil, invalid("Invalid value for field '%s[%d].name': '%s'. Must be tagValues/{tag_value_id}.", field, i, name)
		}
		network, firewall, ok := s.opts.FirewallTag(name)
		if !ok {
			return nil, errf(http.StatusNotFound, "notFound", "The resource '%s' was not found", name)
		}
		if !firewall {
			return nil, invalid("Invalid value for field '%s[%d].name': '%s'. The tag's key must have the purpose GCE_FIREWALL.", field, i, name)
		}
		if l.kind == fpOrg && network != "" {
			return nil, invalid("Invalid value for field '%s[%d].name': '%s'. A hierarchical firewall policy takes only tags whose key's purpose data is organization=auto.", field, i, name)
		}
		out = append(out, obj{"name": name, "state": "EFFECTIVE"})
	}
	return out, nil
}

// fpRuleTuples is a rule's attribute count (firewall/docs/quotas,
// "Computation of rule attribute count"): one for each protocol, port
// range, IP range and source secure tag, and one for each address group
// (Google counts a group's capacity, which address groups do not report
// to Compute here).
func fpRuleTuples(r obj) int {
	m := objOf(r["match"])
	n := 0
	for _, e := range listOf(m["layer4Configs"]) {
		n += 1 + len(listOf(objOf(e)["ports"]))
	}
	for _, k := range []string{"srcIpRanges", "destIpRanges", "srcSecureTags", "srcAddressGroups", "destAddressGroups"} {
		n += len(listOf(m[k]))
	}
	return n
}

// fpTally sets a policy's ruleTupleCount and a new fingerprint.
func fpTally(o obj) {
	n := 0
	for _, r := range listOf(o["rules"]) {
		c, _ := objOf(r)["ruleTupleCount"].(float64)
		n += int(c)
	}
	o["ruleTupleCount"] = float64(n)
	o["fingerprint"] = newFingerprint()
}

// fpRefreshLocked brings a policy's secure tags' states up to date: a tag
// whose value or network was deleted is INEFFECTIVE.
func (s *Server) fpRefreshLocked(o obj) {
	if s.opts.FirewallTag == nil {
		return
	}
	state := func(t obj) {
		network, _, ok := s.opts.FirewallTag(str(t, "name"))
		st := "EFFECTIVE"
		if !ok {
			st = "INEFFECTIVE"
		} else if network != "" {
			if _, exists := s.res[network]; !exists {
				st = "INEFFECTIVE"
			}
		}
		t["state"] = st
	}
	for _, e := range listOf(o["rules"]) {
		r := objOf(e)
		for _, t := range listOf(r["targetSecureTags"]) {
			state(objOf(t))
		}
		for _, t := range listOf(objOf(r["match"])["srcSecureTags"]) {
			state(objOf(t))
		}
	}
}

// fpRuleAt is the rule at the query's priority and its index.
func fpRuleAt(o obj, q map[string][]string) (obj, int, error) {
	ps := first(q, "priority")
	p, err := strconv.ParseInt(ps, 10, 64)
	if ps == "" {
		p, err = 0, nil
	}
	if err != nil {
		return nil, -1, invalid("Invalid value for field 'priority': '%s'.", ps)
	}
	for i, e := range listOf(o["rules"]) {
		if v, _ := objOf(e)["priority"].(float64); int64(v) == p {
			return objOf(e), i, nil
		}
	}
	return nil, -1, invalid("Invalid value for field 'priority': '%d'. The firewall policy does not contain a rule at priority %d.", p, p)
}

func (s *Server) addFPRule(c call, l fpLoc, o obj) (obj, error) {
	b := obj{}
	for k, v := range c.body {
		b[k] = v
	}
	if _, ok := b["priority"]; !ok && l.kind != fpOrg {
		// networkFirewallPolicies.addRule's minPriority and maxPriority
		// choose an unused priority when the rule names none.
		lo, _ := strconv.ParseInt(first(c.query, "minPriority"), 10, 64)
		hi, err := strconv.ParseInt(first(c.query, "maxPriority"), 10, 64)
		if err != nil {
			hi = fpMaxUserPriority
		}
		used := map[int64]bool{}
		for _, e := range listOf(o["rules"]) {
			v, _ := objOf(e)["priority"].(float64)
			used[int64(v)] = true
		}
		for p := lo; p <= hi; p++ {
			if !used[p] {
				b["priority"] = float64(p)
				break
			}
		}
	}
	r, err := s.fpRuleFrom(l, b)
	if err != nil {
		return nil, err
	}
	for _, e := range listOf(o["rules"]) {
		if objOf(e)["priority"] == r["priority"] {
			return nil, invalid("Can't have rules with the same priorities.")
		}
	}
	rules := append(listOf(o["rules"]), r)
	sortFPRules(rules)
	o["rules"] = norm(obj{"r": rules})["r"]
	fpTally(o)
	return s.fpDone(l, "addRule", o)
}

func (s *Server) patchFPRule(c call, l fpLoc, o obj) (obj, error) {
	cur, i, err := fpRuleAt(o, c.query)
	if err != nil {
		return nil, err
	}
	p, _ := cur["priority"].(float64)
	if p > fpMaxUserPriority {
		return nil, invalid("Invalid value for field 'priority': '%d'. The rule at priority %d is a predefined rule, which cannot be modified.", int64(p), int64(p))
	}
	// patchRule replaces the rule with the one given, at the priority the
	// body names (the rule's own when it names none).
	b := obj{}
	for k, v := range c.body {
		b[k] = v
	}
	if _, ok := b["priority"]; !ok {
		b["priority"] = p
	}
	for _, k := range []string{"action", "direction", "match"} {
		if _, ok := b[k]; !ok {
			b[k] = cur[k]
		}
	}
	r, err := s.fpRuleFrom(l, b)
	if err != nil {
		return nil, err
	}
	rules := listOf(o["rules"])
	for j, e := range rules {
		if j != i && objOf(e)["priority"] == r["priority"] {
			return nil, invalid("Can't have rules with the same priorities.")
		}
	}
	rules[i] = r
	sortFPRules(rules)
	o["rules"] = norm(obj{"r": rules})["r"]
	fpTally(o)
	return s.fpDone(l, "patchRule", o)
}

func (s *Server) removeFPRule(c call, l fpLoc, o obj) (obj, error) {
	cur, i, err := fpRuleAt(o, c.query)
	if err != nil {
		return nil, err
	}
	if p, _ := cur["priority"].(float64); p > fpMaxUserPriority {
		return nil, invalid("Invalid value for field 'priority': '%d'. The rule at priority %d is a predefined rule, which cannot be removed.", int64(p), int64(p))
	}
	rules := listOf(o["rules"])
	o["rules"] = append(append([]any{}, rules[:i]...), rules[i+1:]...)
	fpTally(o)
	return s.fpDone(l, "removeRule", o)
}

func (s *Server) cloneFPRules(c call, l fpLoc, o obj) (obj, error) {
	src := first(c.query, "sourceFirewallPolicy")
	var rel string
	switch {
	case l.kind == fpOrg:
		rel = orgPolicyPrefix + lastSeg(src)
	case strings.Contains(src, "/"):
		rel = Rel(src, l.project)
	default:
		rel = l.coll() + "/" + src
	}
	from, ok := s.res[rel]
	if !ok {
		return nil, notFound(rel)
	}
	if (l.kind == fpOrg) != strings.HasPrefix(rel, orgPolicyPrefix) {
		return nil, invalid("Invalid value for field 'sourceFirewallPolicy': '%s'. Rules are cloned between policies of the same kind.", src)
	}
	var rules []any
	for _, e := range listOf(from["rules"]) {
		r := deepCopy(objOf(e)).(obj)
		if l.kind == fpOrg {
			delete(r, "targetType")
		} else {
			r["targetType"] = "INSTANCES"
			if len(listOf(r["targetResources"])) > 0 {
				delete(r, "targetResources")
			}
		}
		rules = append(rules, r)
	}
	o["rules"] = norm(obj{"r": rules})["r"]
	fpTally(o)
	return s.fpDone(l, "cloneRules", o)
}

func (s *Server) patchFirewallPolicy(c call, l fpLoc, rel string, o obj) (obj, error) {
	b := c.body
	if fp := str(b, "fingerprint"); fp != "" && !sameFingerprint(fp, str(o, "fingerprint")) {
		return nil, errf(http.StatusPreconditionFailed, "conditionNotMet", "Supplied fingerprint does not match current metadata fingerprint.")
	}
	if l.kind == fpOrg {
		if v := str(b, "shortName"); v != "" && v != str(o, "shortName") {
			return nil, invalid("Invalid value for field 'resource.shortName': '%s'. The short name of a firewall policy cannot be changed.", v)
		}
	} else if v := str(b, "name"); v != "" && v != str(o, "name") {
		return nil, invalid("Invalid value for field 'resource.name': '%s'. The name of a firewall policy cannot be changed.", v)
	}
	if _, ok := b["rules"]; ok {
		rules, err := s.fpRulesFrom(l, listOf(b["rules"]))
		if err != nil {
			return nil, err
		}
		o["rules"] = norm(obj{"r": fpMergeRules(rules, fpDefaultRules(l))})["r"]
	}
	if _, ok := b["description"]; ok {
		if d := str(b, "description"); d != "" {
			o["description"] = d
		} else {
			delete(o, "description")
		}
	}
	fpTally(o)
	s.res[rel] = o
	return s.fpDone(l, "patch", o)
}

func (s *Server) deleteFirewallPolicy(l fpLoc, rel string, o obj) (obj, error) {
	if as := listOf(o["associations"]); len(as) > 0 {
		return nil, inUse("firewall policy", rel, str(objOf(as[0]), "attachmentTarget"))
	}
	delete(s.res, rel)
	return s.fpDone(l, "delete", o)
}

func (s *Server) moveFirewallPolicy(c call, l fpLoc, o obj) (obj, error) {
	parent := first(c.query, "parentId")
	if err := s.checkFPParent(parent); err != nil {
		return nil, err
	}
	if s.fpOrgOf(parent) != s.fpOrgOf(str(o, "parent")) {
		return nil, invalid("Can't move firewall policy to a different organization.")
	}
	for k, x := range s.res {
		if strings.HasPrefix(k, orgPolicyPrefix) && str(x, "parent") == parent && str(x, "shortName") == str(o, "shortName") && x["id"] != o["id"] {
			return nil, errf(http.StatusConflict, "alreadyExists", "The firewall policy with short name '%s' already exists under %s.", str(o, "shortName"), parent)
		}
	}
	o["parent"] = parent
	o["fingerprint"] = newFingerprint()
	return s.fpDone(l, "move", o)
}

// fpAssociationNamed is the policy's association called name.
func fpAssociationNamed(o obj, name string) (obj, int, error) {
	for i, a := range listOf(o["associations"]) {
		if str(objOf(a), "name") == name {
			return objOf(a), i, nil
		}
	}
	return nil, -1, invalid("Invalid value for field 'name': '%s'. The firewall policy does not have an association named '%s'.", name, name)
}

func (s *Server) addFPAssociation(c call, l fpLoc, o obj) (obj, error) {
	b := c.body
	target := str(b, "attachmentTarget")
	if target == "" {
		return nil, required("firewallPolicyAssociation.attachmentTarget")
	}
	name := str(b, "name")
	var key string
	switch l.kind {
	case fpOrg:
		if !strings.HasPrefix(target, "organizations/") && !strings.HasPrefix(target, "folders/") {
			return nil, invalid("Invalid value for field 'firewallPolicyAssociation.attachmentTarget': '%s'. Must be organizations/{organization_id} or folders/{folder_id}.", target)
		}
		if err := s.checkFPParent(target); err != nil {
			return nil, err
		}
		key = target
		if name == "" {
			// gcloud's own default (firewall-policies associations create).
			name = strings.Replace(strings.TrimSuffix(target, "/"), "s/", "-", 1)
		}
	default:
		key = Rel(target, l.project)
		if !strings.Contains(key, "/global/networks/") {
			key = networkRel(l.project, lastSeg(target))
		}
		if _, ok := s.res[key]; !ok {
			return nil, notFound(key)
		}
		if name == "" {
			name = "network-" + lastSeg(key)
		}
	}
	if err := checkName("firewallPolicyAssociation.name", strings.ToLower(name)); err != nil && l.kind != fpOrg {
		return nil, err
	}
	for _, a := range listOf(o["associations"]) {
		if str(objOf(a), "name") == name {
			return nil, invalid("Invalid value for field 'firewallPolicyAssociation.name': '%s'. The firewall policy already has an association with this name.", name)
		}
		if fpTargetRel(str(objOf(a), "attachmentTarget")) == key {
			return nil, invalid("The attachment already has an association with this firewall policy.")
		}
	}
	// The attachment's existing association of another policy: one
	// hierarchical policy a node, one global policy a network (a network
	// may have several regional ones, ordered by their associations'
	// priority).
	replace := first(c.query, "replaceExistingAssociation") == "true"
	toReplace := first(c.query, "associatedPolicyToBeReplaced")
	var other obj
	if l.kind != fpRegion {
		for k, x := range s.res {
			if k == str(o, "selfLink") || !strings.Contains(k, "/firewallPolicies/") {
				continue
			}
			if (l.kind == fpOrg) != strings.HasPrefix(k, orgPolicyPrefix) || (l.kind == fpGlobal && str(x, "region") != "") {
				continue
			}
			if fpAssociated(x, key) {
				other = x
			}
		}
	} else if toReplace != "" {
		rel := toReplace
		if !strings.Contains(rel, "/") {
			rel = l.coll() + "/" + rel
		} else {
			rel = Rel(rel, l.project)
		}
		x, ok := s.res[rel]
		if !ok || !fpAssociated(x, key) {
			return nil, invalid("Invalid value for field 'associatedPolicyToBeReplaced': '%s'. That policy is not associated with %s.", toReplace, key)
		}
		other = x
		replace = true
	}
	if other != nil {
		if !replace {
			return nil, invalid("The attachment already has an association. Please set the option of replacing existing association to true if you want to replace the old one.")
		}
		var kept []any
		for _, a := range listOf(other["associations"]) {
			if fpTargetRel(str(objOf(a), "attachmentTarget")) != key {
				kept = append(kept, a)
			}
		}
		other["associations"] = kept
		if len(kept) == 0 {
			delete(other, "associations")
		}
		other["fingerprint"] = newFingerprint()
	}
	a := obj{"name": name, "attachmentTarget": target, "firewallPolicyId": o["id"]}
	if l.kind == fpOrg {
		a["shortName"], a["displayName"] = o["shortName"], o["shortName"]
	} else {
		a["attachmentTarget"] = key
		a["shortName"] = o["name"]
	}
	if l.kind == fpRegion {
		prio := 1000.0
		if v, ok := b["priority"].(float64); ok {
			if v < 1 || v > 2147483647 || v != float64(int64(v)) {
				return nil, invalid("Invalid value for field 'firewallPolicyAssociation.priority': '%v'. Must be between 1 and 2147483647.", v)
			}
			prio = v
		}
		a["priority"] = prio
	}
	o["associations"] = append(listOf(o["associations"]), a)
	o["fingerprint"] = newFingerprint()
	return s.fpDone(l, "addAssociation", o)
}

func (s *Server) removeFPAssociation(c call, l fpLoc, o obj) (obj, error) {
	_, i, err := fpAssociationNamed(o, first(c.query, "name"))
	if err != nil {
		return nil, err
	}
	as := listOf(o["associations"])
	as = append(append([]any{}, as[:i]...), as[i+1:]...)
	if len(as) == 0 {
		delete(o, "associations")
	} else {
		o["associations"] = as
	}
	o["fingerprint"] = newFingerprint()
	return s.fpDone(l, "removeAssociation", o)
}

// patchFPAssociation changes a regional association's priority.
func (s *Server) patchFPAssociation(c call, l fpLoc, o obj) (obj, error) {
	if l.kind != fpRegion {
		return nil, unimplemented("patchAssociation is a regional network firewall policy's method")
	}
	a, _, err := fpAssociationNamed(o, str(c.body, "name"))
	if err != nil {
		return nil, err
	}
	if v, ok := c.body["priority"].(float64); ok {
		if v < 1 || v > 2147483647 || v != float64(int64(v)) {
			return nil, invalid("Invalid value for field 'firewallPolicyAssociation.priority': '%v'. Must be between 1 and 2147483647.", v)
		}
		a["priority"] = v
	}
	o["fingerprint"] = newFingerprint()
	return s.fpDone(l, "patchAssociation", o)
}

// listFPAssociations is firewallPolicies.listAssociations: the
// associations of the hierarchical policies on targetResource, and with
// includeInheritedPolicies those of its ancestors'.
func (s *Server) listFPAssociations(c call) (obj, error) {
	target := first(c.query, "targetResource")
	targets := map[string]bool{target: true}
	if first(c.query, "includeInheritedPolicies") == "true" && s.opts.NodeAncestry != nil {
		for _, a := range s.opts.NodeAncestry(target) {
			targets[a] = true
		}
	}
	var keys []string
	for k := range s.res {
		if strings.HasPrefix(k, orgPolicyPrefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := []any{}
	for _, k := range keys {
		for _, a := range listOf(s.res[k]["associations"]) {
			if target == "" || targets[str(objOf(a), "attachmentTarget")] {
				out = append(out, a)
			}
		}
	}
	return obj{"kind": "compute#firewallPoliciesListAssociationsResponse", "associations": out}, nil
}

// fpNetworkPolicyUsers names the network firewall policies associated with
// network, which a network's deletion is refused while they exist.
func (s *Server) fpNetworkPolicyUsers(network string) []string {
	var out []string
	for k, o := range s.res {
		if strings.Contains(k, "/firewallPolicies/") && !strings.HasPrefix(k, orgPolicyPrefix) && fpAssociated(o, network) {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}
