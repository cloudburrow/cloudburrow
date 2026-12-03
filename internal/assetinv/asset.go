package assetinv

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/asset/apiv1/assetpb"
	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/orgpolicy/apiv1/orgpolicypb"
	"google.golang.org/genproto/googleapis/type/expr"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/iampolicy"
)

// Policy is a stored allow policy as google.iam.v1.Policy: version 3 when
// a binding has a condition, as Google returns it.
func Policy(p *iampolicy.Stored) *iampb.Policy {
	if p == nil {
		return nil
	}
	out := &iampb.Policy{Version: 1, Etag: p.Etag}
	for _, b := range p.Bindings {
		nb := &iampb.Binding{Role: b.Role, Members: append([]string(nil), b.Members...)}
		if b.Condition != nil {
			nb.Condition = &expr.Expr{Title: b.Condition.Title, Description: b.Condition.Description, Expression: b.Condition.Expression}
			out.Version = 3
		}
		out.Bindings = append(out.Bindings, nb)
	}
	for _, a := range p.AuditConfigs {
		ac := &iampb.AuditConfig{Service: a.Service}
		for _, l := range a.LogConfigs {
			ac.AuditLogConfigs = append(ac.AuditLogConfigs, &iampb.AuditLogConfig{
				LogType: iampb.AuditLogConfig_LogType(iampb.AuditLogConfig_LogType_value[l.LogType]), ExemptedMembers: l.ExemptedMembers})
		}
		out.AuditConfigs = append(out.AuditConfigs, ac)
	}
	return out
}

// Asset is a resource as a Cloud Asset Inventory asset with every
// content: its resource, its allow policy, its organization policies and
// its relationships (kept in relatedAssets, which Content splits one a
// record). updateTime is at.
func (r Resource) Asset(at time.Time) (*assetpb.Asset, error) {
	a := &assetpb.Asset{Name: r.Name, AssetType: r.AssetType, Ancestors: r.Ancestors, UpdateTime: timestamppb.New(at)}
	data, err := structpb.NewStruct(jsonSafe(r.Data))
	if err != nil {
		return nil, fmt.Errorf("asset %s: %v", r.Name, err)
	}
	a.Resource = &assetpb.Resource{Version: r.Version, DiscoveryDocumentUri: r.DiscoveryURI, DiscoveryName: r.DiscoveryName,
		ResourceUrl: r.ResourceURL, Parent: r.Parent, Data: data, Location: r.Location}
	a.IamPolicy = Policy(r.IAMPolicy)
	for _, op := range r.OrgPolicies {
		b, _ := json.Marshal(op)
		p := &orgpolicypb.Policy{}
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(b, p); err != nil {
			return nil, fmt.Errorf("asset %s: organization policy: %v", r.Name, err)
		}
		a.OrgPolicy = append(a.OrgPolicy, p)
	}
	if len(r.Related) > 0 {
		types := make([]string, 0, len(r.Related))
		for t := range r.Related {
			types = append(types, t)
		}
		sort.Strings(types)
		ra := &assetpb.RelatedAssets{}
		for _, t := range types {
			for _, x := range r.Related[t] {
				ra.Assets = append(ra.Assets, &assetpb.RelatedAsset{Asset: x.Name, AssetType: x.AssetType, RelationshipType: t})
			}
		}
		a.RelatedAssets = ra
	}
	return a, nil
}

// jsonSafe is v with every value structpb takes: JSON numbers, strings,
// bools, maps and lists, by a JSON round trip.
func jsonSafe(v map[string]any) map[string]any {
	if v == nil {
		return map[string]any{}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

// Content is the records of a full asset for a content type: with no
// content type, its name, type, ancestors and update time; RESOURCE, its
// resource; IAM_POLICY, its allow policy (none when it has none);
// ORG_POLICY, its organization policies (none when none is set);
// RELATIONSHIP, one record a related asset, filtered by types (all when
// nil).
func Content(full *assetpb.Asset, ct assetpb.ContentType, relTypes map[string]bool) []*assetpb.Asset {
	base := func() *assetpb.Asset {
		return &assetpb.Asset{Name: full.GetName(), AssetType: full.GetAssetType(), Ancestors: full.GetAncestors(), UpdateTime: full.GetUpdateTime()}
	}
	switch ct {
	case assetpb.ContentType_CONTENT_TYPE_UNSPECIFIED:
		return []*assetpb.Asset{base()}
	case assetpb.ContentType_RESOURCE:
		a := base()
		a.Resource = full.GetResource()
		return []*assetpb.Asset{a}
	case assetpb.ContentType_IAM_POLICY:
		if full.GetIamPolicy() == nil || len(full.GetIamPolicy().GetBindings()) == 0 {
			return nil
		}
		a := base()
		a.IamPolicy = full.GetIamPolicy()
		return []*assetpb.Asset{a}
	case assetpb.ContentType_ORG_POLICY:
		if len(full.GetOrgPolicy()) == 0 {
			return nil
		}
		a := base()
		a.OrgPolicy = full.GetOrgPolicy()
		return []*assetpb.Asset{a}
	case assetpb.ContentType_RELATIONSHIP:
		var out []*assetpb.Asset
		for _, r := range full.GetRelatedAssets().GetAssets() {
			if relTypes != nil && !relTypes[r.GetRelationshipType()] {
				continue
			}
			a := base()
			a.RelatedAsset = &assetpb.RelatedAsset{Asset: r.GetAsset(), AssetType: r.GetAssetType(), RelationshipType: r.GetRelationshipType(),
				Ancestors: r.GetAncestors()}
			out = append(out, a)
		}
		return out
	}
	return nil
}

// ContentKey is a content's comparable JSON: the history of one content
// type merges adjacent versions that are equal in it.
func ContentKey(full *assetpb.Asset, ct assetpb.ContentType, deleted bool) string {
	if deleted {
		return "deleted"
	}
	var parts []string
	for _, a := range Content(full, ct, nil) {
		c := &assetpb.Asset{Resource: a.Resource, IamPolicy: a.IamPolicy, OrgPolicy: a.OrgPolicy, RelatedAsset: a.RelatedAsset}
		b, _ := protojson.Marshal(c)
		parts = append(parts, Canonical(b))
	}
	if len(parts) == 0 {
		return "absent"
	}
	return strings.Join(parts, "\n")
}

// Canonical is JSON with its keys sorted and no spacing, for comparing.
func Canonical(b []byte) string {
	var v any
	if json.Unmarshal(b, &v) != nil {
		return string(b)
	}
	out, _ := json.Marshal(v)
	return string(out)
}

// ---- search ----

// SearchResult is a resource as a ResourceSearchResult, with every field
// set (the read mask is the caller's).
func (r Resource) SearchResult() *assetpb.ResourceSearchResult {
	out := &assetpb.ResourceSearchResult{Name: r.Name, AssetType: r.AssetType, DisplayName: r.DisplayName,
		Description: r.Description, Location: r.Location, Labels: r.Labels, NetworkTags: r.NetworkTags,
		KmsKeys: r.KMSKeys, State: r.State, ParentFullResourceName: r.Parent, ParentAssetType: r.ParentType}
	out.Project, out.Folders, out.Organization = Placement(r.Ancestors)
	if len(r.KMSKeys) > 0 {
		out.KmsKey = r.KMSKeys[0]
	}
	if !r.CreateTime.IsZero() {
		out.CreateTime = timestamppb.New(r.CreateTime.Truncate(time.Second))
	}
	if !r.UpdateTime.IsZero() {
		out.UpdateTime = timestamppb.New(r.UpdateTime.Truncate(time.Second))
	}
	if len(r.Additional) > 0 {
		if s, err := structpb.NewStruct(jsonSafe(r.Additional)); err == nil {
			out.AdditionalAttributes = s
		}
	}
	// The relationships the search carries (#2361): Google's types
	// without the relationship types page's "Not available in the
	// analysis and search APIs" note.
	if rels := r.SearchRelationships(); len(rels) > 0 {
		out.Relationships = map[string]*assetpb.RelatedResources{}
		for t, xs := range rels {
			rr := &assetpb.RelatedResources{}
			for _, x := range xs {
				rr.RelatedResources = append(rr.RelatedResources, &assetpb.RelatedResource{AssetType: x.AssetType, FullResourceName: x.Name})
			}
			out.Relationships[t] = rr
		}
	}
	if s, err := structpb.NewStruct(jsonSafe(r.Data)); err == nil {
		out.VersionedResources = []*assetpb.VersionedResource{{Version: r.Version, Resource: s}}
	}
	return out
}

// Placement is ancestors' project, folders and organization.
func Placement(ancestors []string) (project string, folders []string, org string) {
	for _, a := range ancestors {
		switch {
		case strings.HasPrefix(a, "projects/"):
			if project == "" {
				project = a
			}
		case strings.HasPrefix(a, "folders/"):
			folders = append(folders, a)
		case strings.HasPrefix(a, "organizations/"):
			org = a
		}
	}
	return project, folders, org
}

// ResourceGrammar is the resource search's fields.
var ResourceGrammar = Grammar{
	Fields: set("name", "displayName", "description", "location", "networkTags", "kmsKey", "kmsKeys", "state",
		"project", "folders", "organization", "parentFullResourceName", "parentAssetType", "tagKeys", "tagValues",
		"tagValueIds", "tagKeyIds", "effectiveTagKeys", "effectiveTagValues", "effectiveTagValueIds", "effectiveTagKeyIds"),
	Prefixed: set("labels", "relationships", "sccSecurityMarks"),
	Times:    set("createTime", "updateTime"),
}

// IAMGrammar is the IAM policy search's fields.
var IAMGrammar = Grammar{
	Fields:    set("policy", "policy.role.permissions", "resource", "memberTypes", "roles", "project", "folders", "organization"),
	NoNot:     true,
	ColonOnly: set("policy", "policy.role.permissions"),
}

func set(s ...string) map[string]bool {
	m := make(map[string]bool, len(s))
	for _, x := range s {
		m[x] = true
	}
	return m
}

// SearchDoc is a search result's searchable fields.
func SearchDoc(r *assetpb.ResourceSearchResult) Doc {
	d := Doc{Fields: map[string][]string{}, Times: map[string]time.Time{}, Prefixed: map[string]map[string][]string{}}
	add := func(k string, v ...string) {
		for _, x := range v {
			if x != "" {
				d.Fields[k] = append(d.Fields[k], x)
			}
		}
	}
	add("name", r.GetName())
	add("displayName", r.GetDisplayName())
	add("description", r.GetDescription())
	add("location", r.GetLocation())
	add("networkTags", r.GetNetworkTags()...)
	add("kmsKey", r.GetKmsKey())
	add("kmsKeys", r.GetKmsKeys()...)
	add("state", r.GetState())
	add("project", r.GetProject())
	add("folders", r.GetFolders()...)
	add("organization", r.GetOrganization())
	add("parentFullResourceName", r.GetParentFullResourceName())
	add("parentAssetType", r.GetParentAssetType())
	for _, t := range r.GetTags() {
		add("tagKeys", t.GetTagKey())
		add("tagKeyIds", t.GetTagKeyId())
		add("tagValues", t.GetTagValue())
		add("tagValueIds", t.GetTagValueId())
	}
	add("tagKeys", r.GetTagKeys()...)
	add("tagValues", r.GetTagValues()...)
	add("tagValueIds", r.GetTagValueIds()...)
	for _, et := range r.GetEffectiveTags() {
		for _, t := range et.GetEffectiveTags() {
			add("effectiveTagKeys", t.GetTagKey())
			add("effectiveTagKeyIds", t.GetTagKeyId())
			add("effectiveTagValues", t.GetTagValue())
			add("effectiveTagValueIds", t.GetTagValueId())
		}
	}
	if r.GetCreateTime() != nil {
		d.Times["createTime"] = r.GetCreateTime().AsTime()
	}
	if r.GetUpdateTime() != nil {
		d.Times["updateTime"] = r.GetUpdateTime().AsTime()
	}
	labels := map[string][]string{}
	for k, v := range r.GetLabels() {
		labels[k] = []string{v}
	}
	d.Prefixed["labels"] = labels
	marks := map[string][]string{}
	for k, v := range r.GetSccSecurityMarks() {
		marks[k] = []string{v}
	}
	d.Prefixed["sccSecurityMarks"] = marks
	rels := map[string][]string{}
	for k, v := range r.GetRelationships() {
		for _, x := range v.GetRelatedResources() {
			rels[k] = append(rels[k], x.GetFullResourceName())
		}
	}
	d.Prefixed["relationships"] = rels
	if a := r.GetAdditionalAttributes(); a != nil {
		d.FreeText = flatten(a.AsMap())
	}
	return d
}

func flatten(v any) []string {
	switch t := v.(type) {
	case string:
		return []string{t}
	case map[string]any:
		var out []string
		for _, x := range t {
			out = append(out, flatten(x)...)
		}
		return out
	case []any:
		var out []string
		for _, x := range t {
			out = append(out, flatten(x)...)
		}
		return out
	case float64, bool:
		return []string{fmt.Sprint(t)}
	}
	return nil
}

// MemberType is a member's type as memberTypes names it.
func MemberType(member string) string {
	if member == "allUsers" || member == "allAuthenticatedUsers" {
		return member
	}
	kind, _, _ := strings.Cut(member, ":")
	if strings.HasPrefix(kind, "deleted") {
		kind = strings.TrimPrefix(member, "deleted:")
		kind, _, _ = strings.Cut(kind, ":")
	}
	return kind
}

// BindingDoc is one binding of a policy on a resource as the IAM policy
// search matches it; perms are the role's permissions, which only
// policy.role.permissions matches.
func BindingDoc(res *assetpb.IamPolicySearchResult, b *iampb.Binding, perms []string) Doc {
	d := Doc{Fields: map[string][]string{}}
	pol := append([]string{b.GetRole()}, b.GetMembers()...)
	if c := b.GetCondition(); c != nil {
		pol = append(pol, c.GetExpression(), c.GetTitle(), c.GetDescription())
	}
	d.Fields["policy"] = pol
	d.Fields["resource"] = []string{res.GetResource()}
	d.Fields["roles"] = []string{b.GetRole()}
	for _, m := range b.GetMembers() {
		d.Fields["memberTypes"] = append(d.Fields["memberTypes"], MemberType(m))
	}
	if res.GetProject() != "" {
		d.Fields["project"] = []string{res.GetProject()}
	}
	d.Fields["folders"] = res.GetFolders()
	if res.GetOrganization() != "" {
		d.Fields["organization"] = []string{res.GetOrganization()}
	}
	d.NoFree = map[string][]string{"policy.role.permissions": perms}
	return d
}

// MatchedPermissions are perms the query's policy.role.permissions values
// match, for an explanation.
func (q *Query) MatchedPermissions(perms []string) []string {
	vals := q.Fields["policy.role.permissions"]
	var out []string
	for _, p := range perms {
		for _, v := range vals {
			if newPhrase(v, false).has(p) {
				out = append(out, p)
				break
			}
		}
	}
	return out
}
