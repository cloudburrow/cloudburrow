package main

import (
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"cloud.google.com/go/asset/apiv1/assetpb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/orgpolicy/apiv2/orgpolicypb"
	"google.golang.org/protobuf/proto"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/assetinv"
	"github.com/cloudburrow/cloudburrow/internal/iameval"
	"github.com/cloudburrow/cloudburrow/internal/orgpolicy"
	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
)

// Cloud Asset Inventory's analysis methods of round 2 (#2366), as their
// REST references document them (read 2026-12-01):
// https://docs.cloud.google.com/asset-inventory/docs/reference/rest/v1/effectiveIamPolicies/batchGet,
// .../v1/TopLevel/analyzeMove, .../v1/TopLevel/analyzeOrgPolicies,
// .../v1/TopLevel/analyzeOrgPolicyGovernedContainers and
// .../v1/TopLevel/analyzeOrgPolicyGovernedAssets.
//
// analyzeMove's guide (docs/analyzing-moves) no longer resolves, so which
// checks Google groups under which displayName, and its blockers' and
// warnings' wording, are UNVERIFIED (re-read 2026-12-01): here the
// blockers are the permissions projects.move needs (resourcemanager.projects.move
// on the project, its parent and the destination, checked as the caller
// when IAM enforcement is on), and the warnings the allow-policy bindings
// the project stops or starts inheriting, and each constraint whose
// effective organization policy on the project changes. The org policy
// analysis guide no longer resolves either, so the default policy's
// place in a policyBundle (last, attached to no resource, applied to the
// scope) and the asset types each canned constraint governs (by the
// constraint's product: compute.* instances, sql.* Cloud SQL instances,
// storage.* buckets, iam.* service accounts, gcp.resourceLocations every
// resource, iam.allowedPolicyMemberDomains allow policies) are
// UNVERIFIED (re-read 2026-12-01).

const (
	effectiveIAMSuffix     = "/effectiveIamPolicies:batchGet"
	analyzeMoveSuffix      = ":analyzeMove"
	analyzeOrgSuffix       = ":analyzeOrgPolicies"
	governedContainersSufx = ":analyzeOrgPolicyGovernedContainers"
	governedAssetsSuffix   = ":analyzeOrgPolicyGovernedAssets"
	maxEffectiveNames      = 20
	defaultOrgPolicyPage   = 20
	defaultGovernedPage    = 100
	maxOrgAnalysisPage     = 200
)

// ---- effectiveIamPolicies.batchGet ----

func (a iamAnalysis) batchGetEffectiveIamPolicies(r *http.Request, scope string) (any, error) {
	q := r.URL.Query()
	canon, err := a.canonicalParent(scope)
	if err != nil {
		return nil, err
	}
	names := q["names"]
	if len(names) == 0 {
		return nil, apierror.InvalidArgument("names is required.")
	}
	if len(names) > maxEffectiveNames {
		return nil, apierror.InvalidArgument("names has %d entries; at most %d resources' effective policies can be retrieved in a batch.", len(names), maxEffectiveNames)
	}
	inv := newAnalysisInventory(r.Context(), a)
	resp := &assetpb.BatchGetEffectiveIamPoliciesResponse{}
	for _, n := range names {
		if !strings.HasPrefix(n, "//") {
			return nil, apierror.InvalidArgument("Invalid name %q: it must be a full resource name, //{service}/{resource}.", n)
		}
		chain, err := inv.Chain(n)
		if err != nil {
			return nil, err
		}
		res := &assetpb.BatchGetEffectiveIamPoliciesResponse_EffectiveIamPolicy{FullResourceName: n}
		// The policies from the resource up to the scope; none when the
		// resource is not under it.
		var kept []*assetpb.BatchGetEffectiveIamPoliciesResponse_EffectiveIamPolicy_PolicyInfo
		under := false
		for _, at := range chain {
			full := a.canonicalFull(at.Resource)
			if at.Policy != nil && len(at.Policy.Bindings) > 0 {
				kept = append(kept, &assetpb.BatchGetEffectiveIamPoliciesResponse_EffectiveIamPolicy_PolicyInfo{
					AttachedResource: full, Policy: assetinv.Policy(at.Policy)})
			}
			if full == iameval.CRMPrefix+canon {
				under = true
				break
			}
		}
		if under {
			res.Policies = kept
		}
		resp.PolicyResults = append(resp.PolicyResults, res)
	}
	return resp, nil
}

// canonicalFull is a policy resource as Cloud Asset names it: the
// hierarchy's by full name, a project by number.
func (a iamAnalysis) canonicalFull(res string) string {
	if !strings.HasPrefix(res, "//") {
		res = iameval.CRMPrefix + res
	}
	if id, ok := strings.CutPrefix(res, iameval.CRMPrefix+"projects/"); ok && !strings.Contains(id, "/") {
		if _, err := strconv.ParseInt(id, 10, 64); err != nil {
			return iameval.CRMPrefix + projectNumberName(id)
		}
	}
	return res
}

// ---- analyzeMove ----

func (a iamAnalysis) analyzeMove(r *http.Request, res string) (any, error) {
	q := r.URL.Query()
	if !strings.HasPrefix(res, "projects/") {
		return nil, apierror.InvalidArgument("Invalid resource %q: only projects are supported, as projects/{PROJECT_ID} or projects/{PROJECT_NUMBER}.", res)
	}
	canon, err := a.canonicalParent(res)
	if err != nil {
		return nil, err
	}
	dest := q.Get("destinationParent")
	if dest == "" {
		return nil, apierror.InvalidArgument("destination_parent is required.")
	}
	if !strings.HasPrefix(dest, "folders/") && !strings.HasPrefix(dest, "organizations/") {
		return nil, apierror.InvalidArgument("Invalid destination_parent %q: it must be folders/{FOLDER_NUMBER} or organizations/{ORGANIZATION_NUMBER}.", dest)
	}
	if _, err := a.canonicalParent(dest); err != nil {
		return nil, apierror.InvalidArgument("Invalid destination_parent %q: it does not exist, or the caller cannot see it.", dest)
	}
	view := q.Get("view")
	switch view {
	case "", "ANALYSIS_VIEW_UNSPECIFIED", "FULL", "BASIC":
	default:
		return nil, apierror.InvalidArgument("Invalid view %q: it must be FULL or BASIC.", view)
	}
	basic := view == "BASIC"
	reg := a.registry()
	src := registrySource{reg: a.reg}
	pid := src.projectID(reg, strings.TrimPrefix(canon, "projects/"))
	from := src.Ancestry(pid) // projects/id, folders/..., organizations/N
	to := append([]string{"projects/" + pid}, src.HierarchyAncestry(dest)...)
	resp := &assetpb.AnalyzeMoveResponse{}

	// Resource Manager: what projects.move itself would refuse.
	rm := &assetpb.MoveAnalysisResult{}
	if len(from) > 1 && from[1] == dest {
		rm.Blockers = append(rm.Blockers, &assetpb.MoveImpact{Detail: fmt.Sprintf("The project %s is already in %s.", canon, dest)})
	}
	if a.e != nil && a.e.On != nil && a.e.On() {
		bearer := iameval.Bearer(r.Header.Get("Authorization"))
		checks := []string{"projects/" + pid, dest}
		if len(from) > 1 {
			checks = append(checks, from[1])
		}
		for _, on := range checks {
			if err := a.e.Authorize(r.Context(), iameval.ResourceManager, bearer, "resourcemanager.projects.move", on); err != nil {
				rm.Blockers = append(rm.Blockers, &assetpb.MoveImpact{Detail: fmt.Sprintf(
					"The caller does not have resourcemanager.projects.move on %s, which moving %s needs.", on, canon)})
			}
		}
	}
	resp.MoveAnalysis = append(resp.MoveAnalysis, &assetpb.MoveAnalysis{DisplayName: "Cloud Resource Manager",
		Result: &assetpb.MoveAnalysis_Analysis{Analysis: rm}})
	if basic {
		return resp, nil
	}

	// IAM: the bindings inherited from the ancestors the move leaves, and
	// those of the ancestors it joins.
	iam := &assetpb.MoveAnalysisResult{}
	inFrom, inTo := map[string]bool{}, map[string]bool{}
	for _, x := range from[1:] {
		inFrom[x] = true
	}
	for _, x := range to[1:] {
		inTo[x] = true
	}
	for _, x := range from[1:] {
		if inTo[x] {
			continue
		}
		if p := src.Policy(x); p != nil {
			for _, b := range p.Bindings {
				iam.Warnings = append(iam.Warnings, &assetpb.MoveImpact{Detail: fmt.Sprintf(
					"%s will no longer inherit the binding of %s to %s on %s.", canon, b.Role, strings.Join(b.Members, ", "), x)})
			}
		}
	}
	for _, x := range to[1:] {
		if inFrom[x] {
			continue
		}
		if p := src.Policy(x); p != nil {
			for _, b := range p.Bindings {
				iam.Warnings = append(iam.Warnings, &assetpb.MoveImpact{Detail: fmt.Sprintf(
					"%s will inherit the binding of %s to %s on %s.", canon, b.Role, strings.Join(b.Members, ", "), x)})
			}
		}
	}
	resp.MoveAnalysis = append(resp.MoveAnalysis, &assetpb.MoveAnalysis{DisplayName: "IAM",
		Result: &assetpb.MoveAnalysis_Analysis{Analysis: iam}})

	// Organization Policy: each constraint set on either ancestry whose
	// effective policy on the project changes.
	op := &assetpb.MoveAnalysisResult{}
	if reg != nil {
		constraints := map[string]bool{}
		for _, x := range append(append([]string{}, from...), to[1:]...) {
			ps, _ := reg.PoliciesV2(x)
			for _, p := range ps {
				constraints[p.GetName()[strings.LastIndex(p.GetName(), "/")+1:]] = true
			}
		}
		names := make([]string, 0, len(constraints))
		for c := range constraints {
			names = append(names, c)
		}
		sort.Strings(names)
		for _, c := range names {
			now, _ := reg.EffectivePolicyV2("projects/" + pid + "/policies/" + c)
			after := a.effectiveUnder(reg, to, c)
			if !proto.Equal(specOrEmpty(now.GetSpec()), specOrEmpty(after)) {
				op.Warnings = append(op.Warnings, &assetpb.MoveImpact{Detail: fmt.Sprintf(
					"The effective organization policy of constraints/%s on %s changes when it moves under %s.", c, canon, dest)})
			}
		}
	}
	resp.MoveAnalysis = append(resp.MoveAnalysis, &assetpb.MoveAnalysis{DisplayName: "Organization Policy",
		Result: &assetpb.MoveAnalysis_Analysis{Analysis: op}})
	return resp, nil
}

func specOrEmpty(s *orgpolicypb.PolicySpec) *orgpolicypb.PolicySpec {
	if s == nil {
		return &orgpolicypb.PolicySpec{}
	}
	c := proto.Clone(s).(*orgpolicypb.PolicySpec)
	c.Etag, c.UpdateTime = "", nil
	return c
}

// effectiveUnder is constraint's effective spec on chain (the resource
// first, its ancestors after), merged from the top down.
func (a iamAnalysis) effectiveUnder(reg *resourcemanager.Registry, chain []string, constraint string) *orgpolicypb.PolicySpec {
	list := isListConstraintName(constraint)
	var spec *orgpolicypb.PolicySpec
	for i := len(chain) - 1; i >= 0; i-- {
		p, err := reg.PolicyV2(chain[i] + "/policies/" + constraint)
		if err != nil {
			continue
		}
		spec = orgpolicy.Merge(spec, p.GetSpec(), list)
	}
	return spec
}

func isListConstraintName(short string) bool {
	if c := resourcemanager.KnownConstraint("constraints/" + short); c != nil {
		return c.ListConstraint != nil
	}
	return false
}

// ---- analyzeOrgPolicies and its governed containers and assets ----

// orgAnalysis is one of the three calls' common inputs.
type orgAnalysis struct {
	a          iamAnalysis
	reg        *resourcemanager.Registry
	org        string
	constraint *assetpb.AnalyzerOrgPolicyConstraint
	// short is the policies' constraint ID ("compute.requireOsLogin",
	// "custom.myConstraint"); list whether it is a list constraint.
	short string
	list  bool
	// customTypes are a custom constraint's resource types.
	customTypes []string
	conds       []orgFilterCond
	size, off   int
}

type orgFilterCond struct{ field, op, value string }

var orgFilterClause = regexp.MustCompile(`^\s*([A-Za-z_.]+)\s*(=|:)\s*("([^"]*)"|[^\s"]+)\s*$`)

// parseOrgFilter reads a filter of field=value clauses joined by AND,
// each field one of allowed with its operators.
func parseOrgFilter(f string, allowed map[string]string) ([]orgFilterCond, error) {
	if strings.TrimSpace(f) == "" {
		return nil, nil
	}
	var out []orgFilterCond
	for _, clause := range regexp.MustCompile(`\s+AND\s+`).Split(f, -1) {
		m := orgFilterClause.FindStringSubmatch(clause)
		if m == nil {
			return nil, apierror.InvalidArgument("Invalid filter %q.", f)
		}
		// Google's reference spells the fields in snake case
		// (consolidated_policy.rules.enforce) and its examples in camel
		// case: either names the field.
		field, ops, ok := m[1], "", false
		for k, o := range allowed {
			if orgFilterCanon(k) == orgFilterCanon(m[1]) {
				field, ops, ok = k, o, true
			}
		}
		if !ok {
			return nil, apierror.InvalidArgument("Invalid filter %q: %s is not a field it can filter on.", f, m[1])
		}
		if !strings.Contains(ops, m[2]) {
			return nil, apierror.InvalidArgument("Invalid filter %q: %s supports only %s.", f, m[1], ops)
		}
		v := m[3]
		if m[4] != "" || strings.HasPrefix(v, `"`) {
			v = m[4]
		}
		out = append(out, orgFilterCond{field: field, op: m[2], value: v})
	}
	return out, nil
}

func orgFilterCanon(f string) string { return strings.ToLower(strings.ReplaceAll(f, "_", "")) }

func (a iamAnalysis) orgAnalysisFor(r *http.Request, scope string, defPage int, allowed map[string]string) (*orgAnalysis, error) {
	q := r.URL.Query()
	if !strings.HasPrefix(scope, "organizations/") {
		return nil, apierror.InvalidArgument("Invalid scope %q: it can only be an organization, organizations/{ORGANIZATION_NUMBER}.", scope)
	}
	if _, err := a.canonicalParent(scope); err != nil {
		return nil, err
	}
	reg := a.registry()
	if reg == nil {
		return nil, assetUnavailable("Resource Manager has not started on this instance")
	}
	name := q.Get("constraint")
	if name == "" {
		return nil, apierror.InvalidArgument("constraint is required.")
	}
	o := &orgAnalysis{a: a, reg: reg, org: scope}
	switch {
	case strings.HasPrefix(name, "constraints/"):
		o.short = strings.TrimPrefix(name, "constraints/")
		cs, err := reg.ConstraintsV2(scope)
		if err != nil {
			return nil, err
		}
		var found *orgpolicypb.Constraint
		for _, c := range cs {
			if strings.HasSuffix(c.GetName(), "/constraints/"+o.short) && !strings.HasPrefix(o.short, "custom.") {
				found = c
			}
		}
		if found == nil {
			return nil, apierror.InvalidArgument("Invalid constraint %q: it is not a constraint this organization has.", name)
		}
		def := &assetpb.AnalyzerOrgPolicyConstraint_Constraint{Name: name, DisplayName: found.GetDisplayName(),
			Description: found.GetDescription(), ConstraintDefault: assetpb.AnalyzerOrgPolicyConstraint_Constraint_ConstraintDefault(found.GetConstraintDefault())}
		if lc := found.GetListConstraint(); lc != nil {
			o.list = true
			def.ConstraintType = &assetpb.AnalyzerOrgPolicyConstraint_Constraint_ListConstraint_{ListConstraint: &assetpb.AnalyzerOrgPolicyConstraint_Constraint_ListConstraint{
				SupportsIn: lc.GetSupportsIn(), SupportsUnder: lc.GetSupportsUnder()}}
		} else {
			def.ConstraintType = &assetpb.AnalyzerOrgPolicyConstraint_Constraint_BooleanConstraint_{BooleanConstraint: &assetpb.AnalyzerOrgPolicyConstraint_Constraint_BooleanConstraint{}}
		}
		o.constraint = &assetpb.AnalyzerOrgPolicyConstraint{ConstraintDefinition: &assetpb.AnalyzerOrgPolicyConstraint_GoogleDefinedConstraint{GoogleDefinedConstraint: def}}
	case strings.HasPrefix(name, scope+"/customConstraints/"):
		customs, err := reg.CustomConstraints(scope)
		if err != nil {
			return nil, err
		}
		for _, cc := range customs {
			if cc.GetName() != name {
				continue
			}
			o.short = name[strings.LastIndex(name, "/")+1:]
			o.customTypes = cc.GetResourceTypes()
			var methods []assetpb.AnalyzerOrgPolicyConstraint_CustomConstraint_MethodType
			for _, m := range cc.GetMethodTypes() {
				methods = append(methods, assetpb.AnalyzerOrgPolicyConstraint_CustomConstraint_MethodType(m))
			}
			o.constraint = &assetpb.AnalyzerOrgPolicyConstraint{ConstraintDefinition: &assetpb.AnalyzerOrgPolicyConstraint_CustomConstraint_{
				CustomConstraint: &assetpb.AnalyzerOrgPolicyConstraint_CustomConstraint{Name: name, ResourceTypes: cc.GetResourceTypes(),
					MethodTypes: methods, Condition: cc.GetCondition(), DisplayName: cc.GetDisplayName(), Description: cc.GetDescription(),
					ActionType: assetpb.AnalyzerOrgPolicyConstraint_CustomConstraint_ActionType(cc.GetActionType())}}}
		}
		if o.constraint == nil {
			return nil, apierror.InvalidArgument("Invalid constraint %q: no such custom constraint.", name)
		}
	default:
		return nil, apierror.InvalidArgument("Invalid constraint %q: it must be constraints/{CONSTRAINT} or %s/customConstraints/{CUSTOM_CONSTRAINT}.", name, scope)
	}
	var err error
	if o.conds, err = parseOrgFilter(q.Get("filter"), allowed); err != nil {
		return nil, err
	}
	if o.size, err = pageSize(q.Get("pageSize"), defPage, maxOrgAnalysisPage); err != nil {
		return nil, err
	}
	if o.off, err = parsePageToken(q.Get("pageToken")); err != nil {
		return nil, err
	}
	return o, nil
}

// container is a policy container of the scope: its name, its ancestors
// (itself first) and its parent's full name.
type orgContainer struct {
	name      string
	ancestors []string
	parent    string
}

// containers are the organization, its active folders and its active
// projects (by number).
func (o *orgAnalysis) containers() []orgContainer {
	src := registrySource{reg: o.a.reg}
	out := []orgContainer{{name: o.org, ancestors: []string{o.org}}}
	folders, _ := o.reg.Folders()
	sort.Slice(folders, func(i, j int) bool { return folders[i].Name < folders[j].Name })
	for _, f := range folders {
		if f.State == resourcemanager.StateActive {
			out = append(out, orgContainer{name: f.Name, ancestors: src.HierarchyAncestry(f.Name), parent: iameval.CRMPrefix + f.Parent})
		}
	}
	projects, _ := o.reg.List()
	sort.Slice(projects, func(i, j int) bool { return projects[i].ProjectID < projects[j].ProjectID })
	for _, p := range projects {
		if p.State != resourcemanager.StateActive {
			continue
		}
		anc := o.a.projectAncestors(p.ProjectID)
		out = append(out, orgContainer{name: projectNumberName(p.ProjectID), ancestors: anc, parent: iameval.CRMPrefix + p.Parent})
	}
	return out
}

// policyAt is the policy set on a container for the constraint, nil for
// none.
func (o *orgAnalysis) policyAt(name string) *orgpolicypb.Policy {
	p, err := o.reg.PolicyV2(name + "/policies/" + o.short)
	if err != nil {
		return nil
	}
	return p
}

// analyzer is a spec as Cloud Asset's AnalyzerOrgPolicy.
func (o *orgAnalysis) analyzer(attached, applied string, s *orgpolicypb.PolicySpec) *assetpb.AnalyzerOrgPolicy {
	out := &assetpb.AnalyzerOrgPolicy{AttachedResource: attached, AppliedResource: applied,
		InheritFromParent: s.GetInheritFromParent(), Reset_: s.GetReset_()}
	for _, r := range s.GetRules() {
		rule := &assetpb.AnalyzerOrgPolicy_Rule{Condition: r.GetCondition()}
		switch {
		case r.GetValues() != nil:
			rule.Kind = &assetpb.AnalyzerOrgPolicy_Rule_Values{Values: &assetpb.AnalyzerOrgPolicy_Rule_StringValues{
				AllowedValues: r.GetValues().GetAllowedValues(), DeniedValues: r.GetValues().GetDeniedValues()}}
		case r.GetAllowAll():
			rule.Kind = &assetpb.AnalyzerOrgPolicy_Rule_AllowAll{AllowAll: true}
		case r.GetDenyAll():
			rule.Kind = &assetpb.AnalyzerOrgPolicy_Rule_DenyAll{DenyAll: true}
		default:
			rule.Kind = &assetpb.AnalyzerOrgPolicy_Rule_Enforce{Enforce: r.GetEnforce()}
		}
		out.Rules = append(out.Rules, rule)
	}
	return out
}

// defaultPolicy is the constraint's default, as a bundle's last policy:
// attached to no resource and applied to the scope.
func (o *orgAnalysis) defaultPolicy() *assetpb.AnalyzerOrgPolicy {
	p := &assetpb.AnalyzerOrgPolicy{AppliedResource: iameval.CRMPrefix + o.org}
	deny := o.constraint.GetGoogleDefinedConstraint().GetConstraintDefault() == assetpb.AnalyzerOrgPolicyConstraint_Constraint_DENY
	if o.list {
		if deny {
			p.Rules = []*assetpb.AnalyzerOrgPolicy_Rule{{Kind: &assetpb.AnalyzerOrgPolicy_Rule_DenyAll{DenyAll: true}}}
		} else {
			p.Rules = []*assetpb.AnalyzerOrgPolicy_Rule{{Kind: &assetpb.AnalyzerOrgPolicy_Rule_AllowAll{AllowAll: true}}}
		}
	} else {
		p.Rules = []*assetpb.AnalyzerOrgPolicy_Rule{{Kind: &assetpb.AnalyzerOrgPolicy_Rule_Enforce{Enforce: deny}}}
	}
	return p
}

// consolidated is the effective policy on c, attached to and applied at
// c, and the bundle of the policies set from c up to the scope, with the
// default last.
func (o *orgAnalysis) consolidated(c orgContainer) (*assetpb.AnalyzerOrgPolicy, []*assetpb.AnalyzerOrgPolicy) {
	full := iameval.CRMPrefix + c.name
	var bundle []*assetpb.AnalyzerOrgPolicy
	var spec *orgpolicypb.PolicySpec
	for i := len(c.ancestors) - 1; i >= 0; i-- {
		if p := o.policyAt(c.ancestors[i]); p != nil {
			spec = orgpolicy.Merge(spec, p.GetSpec(), o.list)
		}
	}
	for _, x := range c.ancestors {
		if p := o.policyAt(x); p != nil {
			at := iameval.CRMPrefix + x
			bundle = append(bundle, o.analyzer(at, at, p.GetSpec()))
		}
	}
	bundle = append(bundle, o.defaultPolicy())
	var cons *assetpb.AnalyzerOrgPolicy
	if spec == nil {
		cons = o.defaultPolicy()
		cons.AttachedResource, cons.AppliedResource = full, full
	} else {
		cons = o.analyzer(full, full, spec)
	}
	return cons, bundle
}

// enforced is whether a consolidated policy's rules enforce, for a
// consolidatedPolicy.rules.enforce filter.
func enforced(p *assetpb.AnalyzerOrgPolicy) bool {
	for _, r := range p.GetRules() {
		if r.GetEnforce() {
			return true
		}
	}
	return false
}

func (o *orgAnalysis) keep(fields map[string][]string) bool {
	for _, c := range o.conds {
		vals := fields[c.field]
		ok := false
		for _, v := range vals {
			if v == c.value {
				ok = true
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

func page[T any](items []T, off, size int) ([]T, string) {
	if off > len(items) {
		off = len(items)
	}
	end := off + size
	if end >= len(items) {
		return items[off:], ""
	}
	return items[off:end], pageTokenAt(end)
}

func (a iamAnalysis) analyzeOrgPolicies(r *http.Request, scope string) (any, error) {
	o, err := a.orgAnalysisFor(r, scope, defaultOrgPolicyPage, map[string]string{
		"consolidatedPolicy.attached_resource": "=", "consolidatedPolicy.rules.enforce": "="})
	if err != nil {
		return nil, err
	}
	var results []*assetpb.AnalyzeOrgPoliciesResponse_OrgPolicyResult
	for _, c := range o.containers() {
		if o.policyAt(c.name) == nil {
			continue
		}
		cons, bundle := o.consolidated(c)
		proj, folders, org := assetinv.Placement(c.ancestors)
		res := &assetpb.AnalyzeOrgPoliciesResponse_OrgPolicyResult{ConsolidatedPolicy: cons, PolicyBundle: bundle,
			Project: proj, Folders: folders, Organization: org}
		if !o.keep(map[string][]string{"consolidatedPolicy.attached_resource": {cons.GetAttachedResource()},
			"consolidatedPolicy.rules.enforce": {strconv.FormatBool(enforced(cons))}}) {
			continue
		}
		results = append(results, res)
	}
	resp := &assetpb.AnalyzeOrgPoliciesResponse{Constraint: o.constraint}
	resp.OrgPolicyResults, resp.NextPageToken = page(results, o.off, o.size)
	return resp, nil
}

func (a iamAnalysis) analyzeGovernedContainers(r *http.Request, scope string) (any, error) {
	o, err := a.orgAnalysisFor(r, scope, defaultGovernedPage, map[string]string{"parent": "=", "consolidatedPolicy.rules.enforce": "="})
	if err != nil {
		return nil, err
	}
	var out []*assetpb.AnalyzeOrgPolicyGovernedContainersResponse_GovernedContainer
	for _, c := range o.containers() {
		cons, bundle := o.consolidated(c)
		proj, folders, org := assetinv.Placement(c.ancestors)
		gc := &assetpb.AnalyzeOrgPolicyGovernedContainersResponse_GovernedContainer{FullResourceName: iameval.CRMPrefix + c.name,
			Parent: c.parent, ConsolidatedPolicy: cons, PolicyBundle: bundle, Project: proj, Folders: folders, Organization: org}
		if !o.keep(map[string][]string{"parent": {c.parent}, "consolidatedPolicy.rules.enforce": {strconv.FormatBool(enforced(cons))}}) {
			continue
		}
		out = append(out, gc)
	}
	resp := &assetpb.AnalyzeOrgPolicyGovernedContainersResponse{Constraint: o.constraint}
	resp.GovernedContainers, resp.NextPageToken = page(out, o.off, o.size)
	return resp, nil
}

// governedAssetTypes are the asset types a canned constraint governs, by
// its product; nil for one analyzeOrgPolicyGovernedAssets does not
// support. allowedPolicyMemberDomains governs allow policies instead.
var governedAssetTypes = map[string][]string{
	"compute.disableGuestAttributesAccess":               {"compute.googleapis.com/Instance"},
	"compute.disableInstanceDataAccessApis":              {"compute.googleapis.com/Instance"},
	"compute.disableNestedVirtualization":                {"compute.googleapis.com/Instance"},
	"compute.disableSerialPortAccess":                    {"compute.googleapis.com/Instance"},
	"compute.disableSerialPortLogging":                   {"compute.googleapis.com/Instance"},
	"compute.requireOsLogin":                             {"compute.googleapis.com/Instance"},
	"compute.requireShieldedVm":                          {"compute.googleapis.com/Instance"},
	"compute.vmCanIpForward":                             {"compute.googleapis.com/Instance"},
	"compute.vmExternalIpAccess":                         {"compute.googleapis.com/Instance"},
	"compute.trustedImageProjects":                       {"compute.googleapis.com/Instance", "compute.googleapis.com/Disk", "compute.googleapis.com/Image"},
	"compute.disableVpcExternalIpv6":                     {"compute.googleapis.com/Subnetwork"},
	"compute.restrictLoadBalancerCreationForTypes":       {"compute.googleapis.com/ForwardingRule", "compute.googleapis.com/GlobalForwardingRule"},
	"compute.restrictProtocolForwardingCreationForTypes": {"compute.googleapis.com/ForwardingRule"},
	"compute.skipDefaultNetworkCreation":                 {"cloudresourcemanager.googleapis.com/Project"},
	"compute.setNewProjectDefaultToZonalDNSOnly":         {"cloudresourcemanager.googleapis.com/Project"},
	"compute.restrictXpnProjectLienRemoval":              {"cloudresourcemanager.googleapis.com/Project"},
	"iam.disableServiceAccountCreation":                  {"cloudresourcemanager.googleapis.com/Project"},
	"iam.disableServiceAccountKeyCreation":               {"iam.googleapis.com/ServiceAccount"},
	"iam.disableServiceAccountKeyUpload":                 {"iam.googleapis.com/ServiceAccount"},
	"iam.serviceAccountKeyExpiryHours":                   {"iam.googleapis.com/ServiceAccount"},
	"iam.automaticIamGrantsForDefaultServiceAccounts":    {"iam.googleapis.com/ServiceAccount"},
	"iam.restrictCrossProjectServiceAccountLienRemoval":  {"cloudresourcemanager.googleapis.com/Project"},
	"resourcemanager.accessBoundaries":                   {"cloudresourcemanager.googleapis.com/Project"},
	"resourcemanager.allowedExportDestinations":          {"cloudresourcemanager.googleapis.com/Project"},
	"sql.restrictAuthorizedNetworks":                     {"sqladmin.googleapis.com/Instance"},
	"sql.restrictNoncompliantDiagnosticDataAccess":       {"sqladmin.googleapis.com/Instance"},
	"sql.restrictNoncompliantResourceCreation":           {"sqladmin.googleapis.com/Instance"},
	"sql.restrictPublicIp":                               {"sqladmin.googleapis.com/Instance"},
	"storage.publicAccessPrevention":                     {"storage.googleapis.com/Bucket"},
	"storage.restrictAuthTypes":                          {"storage.googleapis.com/Bucket"},
	"storage.uniformBucketLevelAccess":                   {"storage.googleapis.com/Bucket"},
	"gcp.detailedAuditLoggingMode":                       {"storage.googleapis.com/Bucket"},
	"gcp.resourceLocations":                              {"*"},
	"iam.allowedPolicyMemberDomains":                     {"IAM_POLICY"},
	"ainotebooks.accessMode":                             {"notebooks.googleapis.com/Instance"},
	"ainotebooks.disableFileDownloads":                   {"notebooks.googleapis.com/Instance"},
	"ainotebooks.disableRootAccess":                      {"notebooks.googleapis.com/Instance"},
	"ainotebooks.disableTerminal":                        {"notebooks.googleapis.com/Instance"},
	"ainotebooks.environmentOptions":                     {"notebooks.googleapis.com/Instance"},
	"ainotebooks.requireAutoUpgradeSchedule":             {"notebooks.googleapis.com/Instance"},
	"ainotebooks.restrictVpcNetworks":                    {"notebooks.googleapis.com/Instance"},
}

func (a iamAnalysis) analyzeGovernedAssets(r *http.Request, scope string) (any, error) {
	o, err := a.orgAnalysisFor(r, scope, defaultGovernedPage, map[string]string{
		"governedResource.project": "=", "governedResource.folders": "=:",
		"governedIamPolicy.project": "=", "governedIamPolicy.folders": "=:", "consolidatedPolicy.rules.enforce": "="})
	if err != nil {
		return nil, err
	}
	types := o.customTypes
	if o.constraint.GetGoogleDefinedConstraint() != nil {
		types = governedAssetTypes[o.short]
		if types == nil {
			return nil, apierror.InvalidArgument("constraints/%s is not supported by analyzeOrgPolicyGovernedAssets: it supports custom constraints and the canned constraints its reference lists.", o.short)
		}
	}
	policies := len(types) == 1 && types[0] == "IAM_POLICY"
	want := map[string]bool{}
	for _, t := range types {
		want[t] = true
	}
	s, err := a.scope(scope)
	if err != nil {
		return nil, err
	}
	// The governed types' assets only, unless the constraint governs
	// every resource (*) or the allow policies of all.
	var governed *assetinv.TypeFilter
	if !want["*"] && !want["IAM_POLICY"] {
		governed = assetinv.ForTypes(types, nil)
	}
	rs, err := a.snapshot(r.Context(), s, governed)
	if err != nil {
		return nil, err
	}
	// Each container's consolidated policy, computed once.
	type cons struct {
		p      *assetpb.AnalyzerOrgPolicy
		bundle []*assetpb.AnalyzerOrgPolicy
	}
	byContainer := map[string]cons{}
	for _, c := range o.containers() {
		p, b := o.consolidated(c)
		byContainer[c.name] = cons{p, b}
	}
	var out []*assetpb.AnalyzeOrgPolicyGovernedAssetsResponse_GovernedAsset
	for _, x := range rs {
		if len(x.Ancestors) == 0 {
			continue
		}
		c, ok := byContainer[x.Ancestors[0]]
		if !ok {
			continue
		}
		proj, folders, org := assetinv.Placement(x.Ancestors)
		enf := strconv.FormatBool(enforced(c.p))
		ga := &assetpb.AnalyzeOrgPolicyGovernedAssetsResponse_GovernedAsset{ConsolidatedPolicy: c.p, PolicyBundle: c.bundle}
		if policies {
			if x.IAMPolicy == nil || len(x.IAMPolicy.Bindings) == 0 {
				continue
			}
			if !o.keep(map[string][]string{"governedIamPolicy.project": {proj}, "governedIamPolicy.folders": folders,
				"consolidatedPolicy.rules.enforce": {enf}}) {
				continue
			}
			ga.GovernedAsset = &assetpb.AnalyzeOrgPolicyGovernedAssetsResponse_GovernedAsset_GovernedIamPolicy{
				GovernedIamPolicy: &assetpb.AnalyzeOrgPolicyGovernedAssetsResponse_GovernedIamPolicy{AttachedResource: x.Name,
					Policy: proto.Clone(assetinv.Policy(x.IAMPolicy)).(*iampb.Policy), Project: proj, Folders: folders, Organization: org, AssetType: x.AssetType}}
		} else {
			if !want["*"] && !want[x.AssetType] {
				continue
			}
			if want["*"] && x.Location == "" {
				continue
			}
			if !o.keep(map[string][]string{"governedResource.project": {proj}, "governedResource.folders": folders,
				"consolidatedPolicy.rules.enforce": {enf}}) {
				continue
			}
			ga.GovernedAsset = &assetpb.AnalyzeOrgPolicyGovernedAssetsResponse_GovernedAsset_GovernedResource{
				GovernedResource: &assetpb.AnalyzeOrgPolicyGovernedAssetsResponse_GovernedResource{FullResourceName: x.Name,
					Parent: x.Parent, Project: proj, Folders: folders, Organization: org, AssetType: x.AssetType}}
		}
		out = append(out, ga)
	}
	resp := &assetpb.AnalyzeOrgPolicyGovernedAssetsResponse{Constraint: o.constraint}
	resp.GovernedAssets, resp.NextPageToken = page(out, o.off, o.size)
	return resp, nil
}
