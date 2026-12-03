package dns

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	mdns "github.com/miekg/dns"
	dnsv1 "google.golang.org/api/dns/v1"
)

// Response policies and their rules (#2350, round 2):
// dns.responsePolicies.* and dns.responsePolicyRules.*, as
// https://docs.cloud.google.com/dns/docs/zones/manage-response-policies and
// the v1 reference (read 2026-12-01) describe them:
//   - "you can only attach one response policy per network" (and, here,
//     per Kubernetes Engine cluster);
//   - "You cannot delete a response policy that is associated with a
//     network or response policy rule";
//   - a rule's dnsName is a name or a wildcard (*.NAME); "The exact match
//     for www takes precedence over the wildcard *", the longest suffix
//     otherwise;
//   - a rule either answers with localData ("These ResourceRecordSets
//     override any other DNS behavior for the matched name ... No SOA nor
//     NS types are allowed") or has behavior bypassResponsePolicy ("Skip a
//     less-specific Response Policy Rule and let the query logic
//     continue").

// responsePolicyEntry is a response policy, its project and its rules.
type responsePolicyEntry struct {
	Policy  *dnsv1.ResponsePolicy                `json:"policy"`
	Project string                               `json:"project"`
	Rules   map[string]*dnsv1.ResponsePolicyRule `json:"rules"`
	// GKERules are the rules Cloud DNS for GKE keeps (gke.go): each
	// one's cluster, by rule name.
	GKERules map[string]string `json:"gkeRules,omitempty"`
}

func copyResponsePolicy(p *dnsv1.ResponsePolicy) *dnsv1.ResponsePolicy {
	c := *p
	c.Networks, c.GkeClusters = nil, nil
	for _, n := range p.Networks {
		nn := *n
		c.Networks = append(c.Networks, &nn)
	}
	for _, g := range p.GkeClusters {
		gg := *g
		c.GkeClusters = append(c.GkeClusters, &gg)
	}
	if p.Labels != nil {
		c.Labels = map[string]string{}
		for k, v := range p.Labels {
			c.Labels[k] = v
		}
	}
	c.ForceSendFields = []string{"Description"}
	return &c
}

func copyRule(r *dnsv1.ResponsePolicyRule) *dnsv1.ResponsePolicyRule {
	c := *r
	if r.LocalData != nil {
		ld := &dnsv1.ResponsePolicyRuleLocalData{}
		for _, rr := range r.LocalData.LocalDatas {
			ld.LocalDatas = append(ld.LocalDatas, copyRR(rr))
		}
		c.LocalData = ld
	}
	return &c
}

// rpNetworks and rpClusters are p's networks (relative) and clusters.
func rpNetworks(p *dnsv1.ResponsePolicy) []string {
	var out []string
	for _, n := range p.Networks {
		out = append(out, strings.TrimPrefix(n.NetworkUrl, computeURL))
	}
	return out
}

func rpClusters(p *dnsv1.ResponsePolicy) []string {
	var out []string
	for _, c := range p.GkeClusters {
		out = append(out, c.GkeClusterName)
	}
	return out
}

// checkResponsePolicy checks and normalises p at field.
func (s *Server) checkResponsePolicy(field, project string, p *dnsv1.ResponsePolicy) error {
	if len(p.Description) > 1024 {
		return invalidValue(field+".description", p.Description)
	}
	if err := checkLabels(field+".labels", p.Labels); err != nil {
		return err
	}
	if len(p.Networks) > int(Quotas.NetworksPerResponsePolicy) {
		return quotaExceeded("networksPerResponsePolicy")
	}
	seen := map[string]bool{}
	for i, n := range p.Networks {
		f := fmt.Sprintf("%s.networks[%d].networkUrl", field, i)
		if n == nil || n.NetworkUrl == "" {
			return required(f)
		}
		rel, ok := s.network(n.NetworkUrl, project)
		if !ok || seen[rel] {
			return invalidValue(f, n.NetworkUrl)
		}
		seen[rel] = true
		n.NetworkUrl = computeURL + rel
		n.Kind = "dns#responsePolicyNetwork"
	}
	if len(p.GkeClusters) > int(Quotas.GkeClustersPerResponsePolicy) {
		return quotaExceeded("gkeClustersPerResponsePolicy")
	}
	for i, c := range p.GkeClusters {
		f := fmt.Sprintf("%s.gkeClusters[%d].gkeClusterName", field, i)
		if c == nil || c.GkeClusterName == "" {
			return required(f)
		}
		name, ok := s.clusterName(c.GkeClusterName)
		if !ok || seen[name] {
			return invalidValue(f, c.GkeClusterName)
		}
		seen[name] = true
		c.GkeClusterName = name
		c.Kind = "dns#responsePolicyGKECluster"
	}
	return nil
}

// clusterName is a Kubernetes Engine cluster's relative name, when it
// exists.
func (s *Server) clusterName(ref string) (string, bool) {
	name := strings.TrimPrefix(strings.TrimPrefix(ref, "https://container.googleapis.com/v1/"), "//container.googleapis.com/")
	p := strings.Split(name, "/")
	if len(p) != 6 || p[0] != "projects" || p[2] != "locations" || p[4] != "clusters" || s.opts.Clusters == nil || !s.opts.Clusters(name) {
		return "", false
	}
	return name, true
}

// checkResponsePolicyBindingsLocked refuses a network or cluster another
// response policy is bound to. The refusal's text is
// UNVERIFIED (re-read 2026-12-01: https://docs.cloud.google.com/dns/docs/error-messages).
func (s *Server) checkResponsePolicyBindingsLocked(field, self string, p *dnsv1.ResponsePolicy) error {
	mine := map[string]string{}
	for i, n := range rpNetworks(p) {
		mine[n] = fmt.Sprintf("%s.networks[%d].networkUrl", field, i)
	}
	for i, c := range rpClusters(p) {
		mine[c] = fmt.Sprintf("%s.gkeClusters[%d].gkeClusterName", field, i)
	}
	for k, e := range s.respPolicies {
		if k == self {
			continue
		}
		for _, b := range append(rpNetworks(e.Policy), rpClusters(e.Policy)...) {
			if f, ok := mine[b]; ok {
				return errf(http.StatusBadRequest, "invalid",
					"Invalid value for '%s': '%s': it is already bound to response policy '%s'.", f, b, e.Policy.ResponsePolicyName)
			}
		}
	}
	return nil
}

func (s *Server) responsePolicyLocked(project, ref string) (*responsePolicyEntry, error) {
	if e, ok := s.respPolicies[policyKey(project, ref)]; ok {
		return e, nil
	}
	for _, e := range s.respPolicies {
		if e.Project == project && strconv.FormatInt(e.Policy.Id, 10) == ref {
			return e, nil
		}
	}
	return nil, notFound("parameters.responsePolicy", ref)
}

// CreateResponsePolicy is responsePolicies.create.
func (s *Server) CreateResponsePolicy(project string, p *dnsv1.ResponsePolicy) (*dnsv1.ResponsePolicy, error) {
	const field = "entity.responsePolicy"
	if p == nil {
		return nil, required(field)
	}
	if p.ResponsePolicyName == "" {
		return nil, required(field + ".responsePolicyName")
	}
	if !policyNameRE.MatchString(p.ResponsePolicyName) {
		return nil, invalidValue(field+".responsePolicyName", p.ResponsePolicyName)
	}
	if err := s.checkResponsePolicy(field, project, p); err != nil {
		return nil, err
	}
	if err := s.checkZonalResponsePolicy(field, p); err != nil {
		return nil, err
	}
	s.mu.Lock()
	key := policyKey(project, p.ResponsePolicyName)
	if _, ok := s.respPolicies[key]; ok {
		s.mu.Unlock()
		return nil, errf(http.StatusConflict, "alreadyExists", "The resource '%s' named '%s' already exists", field, p.ResponsePolicyName)
	}
	n := 0
	for _, e := range s.respPolicies {
		if e.Project == project {
			n++
		}
	}
	if n >= int(Quotas.ResponsePolicies) {
		s.mu.Unlock()
		return nil, quotaExceeded("responsePolicies")
	}
	if err := s.checkResponsePolicyBindingsLocked(field, "", p); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	out := copyResponsePolicy(p)
	out.Kind, out.Id = "dns#responsePolicy", int64(newID())
	s.respPolicies[key] = &responsePolicyEntry{Policy: out, Project: project, Rules: map[string]*dnsv1.ResponsePolicyRule{}}
	err := s.saveLocked()
	resp := copyResponsePolicy(out)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	s.changed()
	return resp, nil
}

// GetResponsePolicy is responsePolicies.get.
func (s *Server) GetResponsePolicy(project, ref string) (*dnsv1.ResponsePolicy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, err := s.responsePolicyLocked(project, ref)
	if err != nil {
		return nil, err
	}
	return copyResponsePolicy(e.Policy), nil
}

// ListResponsePolicies is responsePolicies.list, by name.
func (s *Server) ListResponsePolicies(project string, maxResults int, pageToken string) (*dnsv1.ResponsePoliciesListResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	for _, e := range s.respPolicies {
		if e.Project == project {
			keys = append(keys, e.Policy.ResponsePolicyName)
		}
	}
	page, next, err := pageOf("responsePolicies/"+project, sortedStrings(keys), pageToken, maxResults)
	if err != nil {
		return nil, err
	}
	out := &dnsv1.ResponsePoliciesListResponse{NextPageToken: next, ResponsePolicies: []*dnsv1.ResponsePolicy{}}
	for _, k := range page {
		out.ResponsePolicies = append(out.ResponsePolicies, copyResponsePolicy(s.respPolicies[policyKey(project, k)].Policy))
	}
	return out, nil
}

// DeleteResponsePolicy is responsePolicies.delete: refused while it is
// bound or has rules (containerNotEmpty; UNVERIFIED that Google answers
// this case with it, re-read 2026-12-01:
// https://docs.cloud.google.com/dns/docs/error-messages).
func (s *Server) DeleteResponsePolicy(project, ref string) error {
	s.mu.Lock()
	e, err := s.responsePolicyLocked(project, ref)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	if len(e.Policy.Networks) > 0 || len(e.Policy.GkeClusters) > 0 || len(e.Rules) > 0 {
		s.mu.Unlock()
		return errf(http.StatusBadRequest, "containerNotEmpty",
			"The resource named '%s' cannot be deleted because it is not empty: remove its networks and clusters and delete its rules first.", ref)
	}
	delete(s.respPolicies, policyKey(project, e.Policy.ResponsePolicyName))
	err = s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.changed()
	return nil
}

// UpdateResponsePolicy is responsePolicies.patch and .update.
func (s *Server) UpdateResponsePolicy(project, ref string, p *dnsv1.ResponsePolicy, present map[string]bool, replace bool) (*dnsv1.ResponsePolicy, error) {
	const field = "entity.responsePolicy"
	if p == nil {
		return nil, required(field)
	}
	s.mu.Lock()
	e, err := s.responsePolicyLocked(project, ref)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	cur := e.Policy
	if p.ResponsePolicyName != "" && p.ResponsePolicyName != cur.ResponsePolicyName {
		s.mu.Unlock()
		return nil, invalidValue(field+".responsePolicyName", p.ResponsePolicyName)
	}
	if p.Id != 0 && p.Id != cur.Id {
		s.mu.Unlock()
		return nil, invalidValue(field+".id", p.Id)
	}
	next := copyResponsePolicy(cur)
	if replace || present["description"] {
		next.Description = p.Description
	}
	if replace || present["labels"] {
		next.Labels = p.Labels
	}
	if replace || present["networks"] {
		next.Networks = p.Networks
	}
	if replace || present["gkeClusters"] {
		next.GkeClusters = p.GkeClusters
	}
	s.mu.Unlock()
	if err := s.checkResponsePolicy(field, project, next); err != nil {
		return nil, err
	}
	if err := s.checkZonalResponsePolicy(field, next); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if err := s.checkResponsePolicyBindingsLocked(field, policyKey(project, cur.ResponsePolicyName), next); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	e.Policy = copyResponsePolicy(next)
	err = s.saveLocked()
	resp := copyResponsePolicy(e.Policy)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	s.changed()
	return resp, nil
}

// ruleTypes a rule's local data may have: the standard types but SOA and
// NS ("No SOA nor NS types are allowed").
func ruleType(t string) bool { return recordTypes[t] && t != "SOA" && t != "NS" }

// checkRule checks and normalises a rule at field. Each local data
// record set must be of the rule's own DNS name
// (UNVERIFIED, re-read 2026-12-01:
// https://docs.cloud.google.com/dns/docs/zones/manage-response-policies,
// whose examples all are).
func checkRule(field string, r *dnsv1.ResponsePolicyRule) error {
	if r.DnsName == "" {
		return required(field + ".dnsName")
	}
	name := r.DnsName
	if !strings.HasSuffix(name, ".") || strings.Contains(strings.TrimPrefix(name, "*."), "*") || strings.Contains(name, " ") {
		return invalidValue(field+".dnsName", name)
	}
	if _, ok := mdns.IsDomainName(name); !ok {
		return invalidValue(field+".dnsName", name)
	}
	switch r.Behavior {
	case "", "behaviorUnspecified", "bypassResponsePolicy":
	default:
		return invalidValue(field+".behavior", r.Behavior)
	}
	bypass := r.Behavior == "bypassResponsePolicy"
	hasData := r.LocalData != nil && len(r.LocalData.LocalDatas) > 0
	if bypass == hasData {
		return invalidValue(field, "a rule has either localData or behavior bypassResponsePolicy")
	}
	if !hasData {
		r.LocalData = nil
		return nil
	}
	types := map[string]bool{}
	for i, rr := range r.LocalData.LocalDatas {
		f := fmt.Sprintf("%s.localData.localDatas[%d]", field, i)
		if rr == nil {
			return required(f)
		}
		if rr.Name == "" {
			return required(f + ".name")
		}
		if !strings.EqualFold(rr.Name, name) {
			return invalidValue(f+".name", rr.Name)
		}
		rr.Type = strings.ToUpper(rr.Type)
		if rr.Type == "" {
			return required(f + ".type")
		}
		if !ruleType(rr.Type) || types[rr.Type] {
			return invalidValue(f+".type", rr.Type)
		}
		types[rr.Type] = true
		if rr.RoutingPolicy != nil {
			return unimplemented("routing policies (%s.routingPolicy) are not served yet", f)
		}
		if rr.Ttl < 0 || rr.Ttl > 1<<31-1 {
			return invalidValue(f+".ttl", rr.Ttl)
		}
		if len(rr.Rrdatas) == 0 {
			return required(f + ".rrdata")
		}
		for j, d := range rr.Rrdatas {
			if _, ok := parseRR(strings.Replace(rr.Name, "*", "wild", 1), rr.Type, rr.Ttl, d); !ok {
				return invalidValue(fmt.Sprintf("%s.rrdata[%d]", f, j), d)
			}
		}
		if rr.Type == "CNAME" && len(rr.Rrdatas) > 1 {
			return errf(http.StatusBadRequest, "invalidRecordCount", "The resource record set '%s' is only permitted to have one record.", f)
		}
		rr.Kind = "dns#resourceRecordSet"
	}
	if types["CNAME"] && len(types) > 1 {
		return errf(http.StatusBadRequest, "cnameResourceRecordSetConflict",
			"The resource record set '%s' is invalid because the DNS name '%s' may have either one CNAME resource record set or resource record sets of other types, but not both.", field+".localData", name)
	}
	return nil
}

// CreateRule is responsePolicyRules.create.
func (s *Server) CreateRule(project, policy string, r *dnsv1.ResponsePolicyRule) (*dnsv1.ResponsePolicyRule, error) {
	const field = "entity.responsePolicyRule"
	if r == nil {
		return nil, required(field)
	}
	if r.RuleName == "" {
		return nil, required(field + ".ruleName")
	}
	if !policyNameRE.MatchString(r.RuleName) {
		return nil, invalidValue(field+".ruleName", r.RuleName)
	}
	if err := checkRule(field, r); err != nil {
		return nil, err
	}
	s.mu.Lock()
	e, err := s.responsePolicyLocked(project, policy)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if _, ok := e.Rules[r.RuleName]; ok {
		s.mu.Unlock()
		return nil, errf(http.StatusConflict, "alreadyExists", "The resource '%s' named '%s' already exists", field, r.RuleName)
	}
	if err := ruleNameFreeLocked(e, field, r, ""); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	if len(e.Rules) >= int(Quotas.ResponsePolicyRulesPerResponsePolicy) {
		s.mu.Unlock()
		return nil, quotaExceeded("responsePolicyRulesPerResponsePolicy")
	}
	out := copyRule(r)
	out.Kind = "dns#responsePolicyRule"
	e.Rules[r.RuleName] = out
	err = s.saveLocked()
	resp := copyRule(out)
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	s.changed()
	return resp, nil
}

// ruleNameFreeLocked refuses a second rule of one DNS name in a policy
// ("Must be unique within the Response Policy Rule").
func ruleNameFreeLocked(e *responsePolicyEntry, field string, r *dnsv1.ResponsePolicyRule, self string) error {
	for n, o := range e.Rules {
		if n != self && strings.EqualFold(o.DnsName, r.DnsName) {
			return errf(http.StatusConflict, "alreadyExists", "The resource '%s.dnsName' named '%s' already exists (rule '%s')", field, r.DnsName, n)
		}
	}
	return nil
}

// GetRule is responsePolicyRules.get.
func (s *Server) GetRule(project, policy, rule string) (*dnsv1.ResponsePolicyRule, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, err := s.responsePolicyLocked(project, policy)
	if err != nil {
		return nil, err
	}
	r, ok := e.Rules[rule]
	if !ok {
		return nil, notFound("parameters.responsePolicyRule", rule)
	}
	return copyRule(r), nil
}

// ListRules is responsePolicyRules.list, by name.
func (s *Server) ListRules(project, policy string, maxResults int, pageToken string) (*dnsv1.ResponsePolicyRulesListResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, err := s.responsePolicyLocked(project, policy)
	if err != nil {
		return nil, err
	}
	var keys []string
	for n := range e.Rules {
		keys = append(keys, n)
	}
	page, next, err := pageOf("rules/"+project+"/"+e.Policy.ResponsePolicyName, sortedStrings(keys), pageToken, maxResults)
	if err != nil {
		return nil, err
	}
	out := &dnsv1.ResponsePolicyRulesListResponse{NextPageToken: next, ResponsePolicyRules: []*dnsv1.ResponsePolicyRule{}}
	for _, k := range page {
		out.ResponsePolicyRules = append(out.ResponsePolicyRules, copyRule(e.Rules[k]))
	}
	return out, nil
}

// DeleteRule is responsePolicyRules.delete.
func (s *Server) DeleteRule(project, policy, rule string) error {
	s.mu.Lock()
	e, err := s.responsePolicyLocked(project, policy)
	if err != nil {
		s.mu.Unlock()
		return err
	}
	if _, ok := e.Rules[rule]; !ok {
		s.mu.Unlock()
		return notFound("parameters.responsePolicyRule", rule)
	}
	delete(e.Rules, rule)
	err = s.saveLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	s.changed()
	return nil
}

// UpdateRule is responsePolicyRules.patch and .update: the DNS name, the
// local data and the behavior change; the name cannot.
func (s *Server) UpdateRule(project, policy, rule string, r *dnsv1.ResponsePolicyRule, present map[string]bool, replace bool) (*dnsv1.ResponsePolicyRule, error) {
	const field = "entity.responsePolicyRule"
	if r == nil {
		return nil, required(field)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, err := s.responsePolicyLocked(project, policy)
	if err != nil {
		return nil, err
	}
	cur, ok := e.Rules[rule]
	if !ok {
		return nil, notFound("parameters.responsePolicyRule", rule)
	}
	if r.RuleName != "" && r.RuleName != cur.RuleName {
		return nil, invalidValue(field+".ruleName", r.RuleName)
	}
	next := copyRule(cur)
	if replace || present["dnsName"] {
		next.DnsName = r.DnsName
	}
	if replace || present["localData"] || present["behavior"] {
		// One replaces the other: a rule has local data or a behavior.
		next.LocalData, next.Behavior = r.LocalData, r.Behavior
	}
	if err := checkRule(field, next); err != nil {
		return nil, err
	}
	if err := ruleNameFreeLocked(e, field, next, rule); err != nil {
		return nil, err
	}
	e.Rules[rule] = next
	if err := s.saveLocked(); err != nil {
		return nil, err
	}
	go s.changed()
	return copyRule(next), nil
}
