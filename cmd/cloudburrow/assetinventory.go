package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/asset/apiv1/assetpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/assetinv"
	"github.com/cloudburrow/cloudburrow/internal/iameval"
	"github.com/cloudburrow/cloudburrow/internal/resource"
	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
)

// Cloud Asset Inventory (#2361), on the Resource Manager port beside the
// IAM policy analysis (#2112): assets.list, batchGetAssetsHistory,
// exportAssets (assetexport.go), searchAllResources,
// searchAllIamPolicies and feeds (assetfeeds.go), over the inventory the
// served services feed (internal/assetinv; their sources in
// assetsources.go) and Resource Manager's hierarchy. The references read
// 2026-12-01: https://docs.cloud.google.com/asset-inventory/docs/reference/rest,
// https://docs.cloud.google.com/asset-inventory/docs/query-syntax,
// https://docs.cloud.google.com/asset-inventory/docs/quota.

// assetInventory is the instance's inventory.
type assetInventory struct {
	reg  assetinv.Registry
	once sync.Once
	hist *assetinv.History
	// feeds polls and publishes (assetfeeds.go).
	feeds feedRunner
}

// inventory is the instance's inventory, made on first use.
func (o *assetOutputs) inventory() *assetInventory {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.inv == nil {
		o.inv = &assetInventory{}
	}
	return o.inv
}

func (a iamAnalysis) history() (*assetinv.History, error) {
	inv := a.out.inventory()
	st, err := a.store()
	if err != nil {
		return nil, err
	}
	inv.once.Do(func() { inv.hist = &assetinv.History{St: st} })
	return inv.hist, nil
}

const (
	listAssetsSuffix    = "/assets"
	historySuffix       = ":batchGetAssetsHistory"
	exportSuffix        = ":exportAssets"
	searchSuffix        = ":searchAllResources"
	searchIAMSuffix     = ":searchAllIamPolicies"
	feedsPart           = "/feeds"
	exportOpMarker      = "/operations/ExportAssets/"
	defaultListPageSize = 100
	maxListPageSize     = 1000
	defaultSearchPage   = 100
	maxSearchPageSize   = 500
	maxHistoryNames     = 100
)

// analysisSuffixes are round 2's methods (#2366, assetquery.go and
// assetanalyze2.go).
var analysisSuffixes = []string{querySuffix, analyzeMoveSuffix, analyzeOrgSuffix, governedContainersSufx, governedAssetsSuffix, effectiveIAMSuffix}

// isInventoryPath is whether r is one of the inventory's methods.
func isInventoryPath(p string) bool {
	if !strings.HasPrefix(p, "/v1/") {
		return false
	}
	if strings.HasSuffix(p, listAssetsSuffix) || strings.HasSuffix(p, historySuffix) || strings.HasSuffix(p, exportSuffix) ||
		strings.HasSuffix(p, searchSuffix) || strings.HasSuffix(p, searchIAMSuffix) || strings.Contains(p, exportOpMarker) {
		return true
	}
	if i := strings.Index(p, feedsPart); i > 0 {
		rest := p[i+len(feedsPart):]
		return rest == "" || (strings.HasPrefix(rest, "/") && !strings.Contains(rest[1:], "/"))
	}
	for _, s := range analysisSuffixes {
		if strings.HasSuffix(p, s) {
			return true
		}
	}
	return false
}

// serveInventory routes the inventory's methods; ok is false when p is
// not one.
func (a iamAnalysis) serveInventory(r *http.Request, p string) (any, error) {
	if a.out == nil {
		return nil, assetUnavailable("Cloud Asset Inventory has not started on this instance")
	}
	camelQuery(r)
	get := r.Method == http.MethodGet || (r.Method == http.MethodPost && strings.EqualFold(r.Header.Get("X-HTTP-Method-Override"), "GET"))
	switch {
	case strings.HasSuffix(p, listAssetsSuffix) && get:
		return a.listAssets(r, strings.TrimSuffix(p, listAssetsSuffix))
	case strings.HasSuffix(p, historySuffix) && get:
		return a.assetsHistory(r, strings.TrimSuffix(p, historySuffix))
	case strings.HasSuffix(p, exportSuffix) && r.Method == http.MethodPost:
		return a.exportAssets(r, strings.TrimSuffix(p, exportSuffix))
	case strings.HasSuffix(p, searchSuffix) && get:
		return a.searchResources(r, strings.TrimSuffix(p, searchSuffix))
	case strings.HasSuffix(p, searchIAMSuffix) && get:
		return a.searchPolicies(r, strings.TrimSuffix(p, searchIAMSuffix))
	case strings.Contains(p, exportOpMarker) && r.Method == http.MethodGet:
		return a.operation(p)
	case strings.Contains(p, feedsPart):
		return a.serveFeeds(r, p)
	case strings.HasSuffix(p, effectiveIAMSuffix) && get:
		return a.batchGetEffectiveIamPolicies(r, strings.TrimSuffix(p, effectiveIAMSuffix))
	case strings.HasSuffix(p, querySuffix):
		return a.queryAssets(r, strings.TrimSuffix(p, querySuffix))
	case strings.HasSuffix(p, analyzeMoveSuffix) && get:
		return a.analyzeMove(r, strings.TrimSuffix(p, analyzeMoveSuffix))
	case strings.HasSuffix(p, analyzeOrgSuffix) && get:
		return a.analyzeOrgPolicies(r, strings.TrimSuffix(p, analyzeOrgSuffix))
	case strings.HasSuffix(p, governedContainersSufx) && get:
		return a.analyzeGovernedContainers(r, strings.TrimSuffix(p, governedContainersSufx))
	case strings.HasSuffix(p, governedAssetsSuffix) && get:
		return a.analyzeGovernedAssets(r, strings.TrimSuffix(p, governedAssetsSuffix))
	}
	return nil, apierror.NotFound("%s %s is not served", r.Method, r.URL.Path)
}

func assetUnimplemented(format string, a ...any) *apierror.Error {
	return &apierror.Error{Code: codes.Unimplemented, Message: fmt.Sprintf(format, a...), Reason: "notImplemented"}
}

// requestValues are a GET's query parameters, or a POST's JSON body read
// as them (the documented POST with X-HTTP-Method-Override: GET).
func requestValues(r *http.Request) (url.Values, error) {
	v := r.URL.Query()
	if r.Method != http.MethodPost {
		return v, nil
	}
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || len(strings.TrimSpace(string(b))) == 0 {
		return v, nil
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, apierror.InvalidArgument("Invalid JSON payload received. %v", err)
	}
	var walk func(prefix string, x any)
	walk = func(prefix string, x any) {
		switch t := x.(type) {
		case map[string]any:
			for k, y := range t {
				walk(prefix+k+".", y)
			}
		case []any:
			for _, y := range t {
				walk(prefix, y)
			}
		default:
			v.Add(strings.TrimSuffix(prefix, "."), fmt.Sprint(t))
		}
	}
	walk("", m)
	return v, nil
}

// ---- scopes ----

// assetScope is a request's parent or scope, resolved.
type assetScope struct {
	// canon is projects/{number}, folders/{number} or organizations/{number}.
	canon string
	// projects are the active projects in it, by ID.
	projects []string
	// containers are the folders and organization in it (a folder's
	// subtree, or every folder and the organization).
	containers []string
}

func (a iamAnalysis) scope(parent string) (assetScope, error) {
	canon, err := a.canonicalParent(parent)
	if err != nil {
		return assetScope{}, err
	}
	reg := a.registry()
	s := assetScope{canon: canon}
	src := registrySource{reg: a.reg}
	switch {
	case strings.HasPrefix(canon, "projects/"):
		s.projects = []string{src.projectID(reg, strings.TrimPrefix(canon, "projects/"))}
	case strings.HasPrefix(canon, "folders/"):
		folders, _ := reg.Folders()
		in := map[string]bool{canon: true}
		for changed := true; changed; {
			changed = false
			for _, f := range folders {
				if f.State == resourcemanager.StateActive && in[f.Parent] && !in[f.Name] {
					in[f.Name] = true
					changed = true
				}
			}
		}
		for _, f := range folders {
			if in[f.Name] && f.State == resourcemanager.StateActive {
				s.containers = append(s.containers, f.Name)
			}
		}
		projects, _ := reg.List()
		for _, p := range projects {
			if p.State == resourcemanager.StateActive && in[p.Parent] {
				s.projects = append(s.projects, p.ProjectID)
			}
		}
	default:
		s.containers = append(s.containers, canon)
		folders, _ := reg.Folders()
		for _, f := range folders {
			if f.State == resourcemanager.StateActive {
				s.containers = append(s.containers, f.Name)
			}
		}
		projects, _ := reg.List()
		for _, p := range projects {
			if p.State == resourcemanager.StateActive {
				s.projects = append(s.projects, p.ProjectID)
			}
		}
	}
	sort.Strings(s.projects)
	sort.Strings(s.containers)
	return s, nil
}

func projectNumberName(id string) string {
	return "projects/" + strconv.FormatInt(resource.ProjectNumber(id), 10)
}

// projectAncestors are a project's ancestors by number, itself first.
func (a iamAnalysis) projectAncestors(id string) []string {
	out := registrySource{reg: a.reg}.Ancestry(id)
	if len(out) > 0 {
		out[0] = projectNumberName(id)
	}
	return out
}

// containerAncestors are a folder's or the organization's.
func (a iamAnalysis) containerAncestors(name string) []string {
	return registrySource{reg: a.reg}.HierarchyAncestry(name)
}

// ---- snapshots ----

// snapshot is the scope's resources now, each with its ancestors, and
// records them in the history: each project's and container's as one
// snapshot, complete for each type want keeps.
func (a iamAnalysis) snapshot(ctx context.Context, s assetScope, want *assetinv.TypeFilter) ([]assetinv.Resource, error) {
	inv := a.out.inventory()
	hist, err := a.history()
	if err != nil {
		return nil, err
	}
	keep := func(t string) bool { return want.Matches(t) }
	now := time.Now().UTC()
	var out []assetinv.Resource
	record := func(key string, rs []assetinv.Resource, failed map[string]bool) error {
		as := make([]*assetpb.Asset, 0, len(rs))
		for _, r := range rs {
			x, err := r.Asset(now)
			if err != nil {
				return apierror.Internal(err, "build the asset")
			}
			as = append(as, x)
		}
		// The snapshot holds every asset of each type the request keeps
		// whose source read its service, and so records their deletions
		// (#2366): updates and deletes reach the history and the feeds
		// from every source, while a type left out of the request, or
		// one whose source failed, keeps its last versions.
		covers := func(t string) bool { return want.Matches(t) && !failed[t] }
		if err := hist.Record(key, as, now, covers); err != nil {
			return apierror.Internal(err, "record the asset history")
		}
		out = append(out, rs...)
		return nil
	}
	for _, p := range s.projects {
		rs := a.hierarchyAssets(ctx, "projects/"+p, keep)
		srs, failed := inv.reg.ProjectStatus(ctx, p, keep)
		rs = append(rs, srs...)
		anc := a.projectAncestors(p)
		for i := range rs {
			if rs[i].Ancestors == nil {
				rs[i].Ancestors = anc
			}
			if rs[i].Parent == "" && rs[i].AssetType != "cloudresourcemanager.googleapis.com/Project" {
				// A resource directly in a project: its parent is the
				// project, by number, as Google names it.
				rs[i].Parent = iameval.CRMPrefix + anc[0]
				rs[i].ParentType = "cloudresourcemanager.googleapis.com/Project"
			}
		}
		if err := record("projects/"+p, rs, failed); err != nil {
			return nil, err
		}
	}
	for _, c := range s.containers {
		rs := a.hierarchyAssets(ctx, c, keep)
		crs, failed := inv.reg.ContainerStatus(ctx, c, keep)
		rs = append(rs, crs...)
		anc := a.containerAncestors(c)
		for i := range rs {
			if rs[i].Ancestors == nil {
				rs[i].Ancestors = anc
			}
		}
		if err := record(c, rs, failed); err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// atTime is the scope's assets at a past time, from the history.
func (a iamAnalysis) atTime(s assetScope, at time.Time, want *assetinv.TypeFilter) ([]*assetpb.Asset, error) {
	hist, err := a.history()
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, p := range s.projects {
		keys = append(keys, "projects/"+p)
	}
	keys = append(keys, s.containers...)
	seen := map[string]bool{}
	var out []*assetpb.Asset
	for _, k := range keys {
		for _, n := range hist.Indexed(k) {
			if seen[n] {
				continue
			}
			seen[n] = true
			v, ok, err := hist.At(n, at)
			if err != nil {
				return nil, apierror.Internal(err, "read the asset history")
			}
			if !ok {
				continue
			}
			x, err := v.Decode()
			if err != nil {
				return nil, apierror.Internal(err, "read the asset history")
			}
			if !want.Matches(x.GetAssetType()) {
				continue
			}
			out = append(out, x)
		}
	}
	// Deleted assets drop out of a scope's index; their history still
	// answers a time before the deletion.
	names, err := hist.Names()
	if err == nil {
		for _, n := range names {
			if seen[n] {
				continue
			}
			v, ok, err := hist.At(n, at)
			if err != nil || !ok {
				continue
			}
			x, err := v.Decode()
			if err != nil || !want.Matches(x.GetAssetType()) || !inScope(x.GetAncestors(), s) {
				continue
			}
			seen[n] = true
			out = append(out, x)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetName() < out[j].GetName() })
	return out, nil
}

// inScope is whether ancestors fall under the scope.
func inScope(ancestors []string, s assetScope) bool {
	for _, x := range ancestors {
		if x == s.canon {
			return true
		}
	}
	return false
}

// ---- common parameters ----

func parseContentType(v string) (assetpb.ContentType, error) {
	if v == "" {
		return assetpb.ContentType_CONTENT_TYPE_UNSPECIFIED, nil
	}
	n, ok := assetpb.ContentType_value[v]
	if !ok {
		return 0, apierror.InvalidArgument("Invalid value at 'content_type' (type.googleapis.com/google.cloud.asset.v1.ContentType), %q", v)
	}
	return assetpb.ContentType(n), nil
}

// checkContent refuses the content types the inventory cannot give:
// ACCESS_POLICY (Access Context Manager is not served) and OS_INVENTORY
// (VM Manager's OS inventory is not), 501; ACCESS_POLICY anywhere but
// the organization is INVALID_ARGUMENT, as on Google.
func checkContent(ct assetpb.ContentType, canon string, relTypes []string) error {
	switch ct {
	case assetpb.ContentType_ACCESS_POLICY:
		if !strings.HasPrefix(canon, "organizations/") {
			return apierror.InvalidArgument("ACCESS_POLICY content is only available for an organization parent, not %s.", canon)
		}
		return assetUnimplemented("ACCESS_POLICY content is not served by CloudBurrow: Access Context Manager (accesscontextmanager.googleapis.com) is not served, so no access policy exists.")
	case assetpb.ContentType_OS_INVENTORY:
		return assetUnimplemented("OS_INVENTORY content is not served by CloudBurrow: VM Manager's OS inventory is not collected.")
	}
	if len(relTypes) > 0 && ct != assetpb.ContentType_RELATIONSHIP {
		return apierror.InvalidArgument("relationship_types may only be given with content_type RELATIONSHIP.")
	}
	return nil
}

// checkRelationships checks relationshipTypes against the request's
// asset types by Google's catalog of relationship types
// (assetinv.Relationships): each must be a relationship of one of the
// types, each type a source of one of them, and with none given every
// type asked for must have relationships. It returns the types to keep,
// nil for every one.
func checkRelationships(ct assetpb.ContentType, rels, assetTypes []string, want *assetinv.TypeFilter) (map[string]bool, error) {
	if ct != assetpb.ContentType_RELATIONSHIP {
		return nil, nil
	}
	out, err := assetinv.CheckRelationshipTypes(rels, assetTypes, want)
	if err != nil {
		return nil, apierror.InvalidArgument("%v", err)
	}
	return out, nil
}

func parseReadTime(v string, now time.Time) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}, apierror.InvalidArgument("Invalid value at 'read_time' (type.googleapis.com/google.protobuf.Timestamp), %q", v)
	}
	if t.After(now.Add(time.Minute)) {
		return time.Time{}, apierror.InvalidArgument("read_time %s is in the future.", v)
	}
	if t.Before(now.Add(-assetinv.Retention)) {
		return time.Time{}, apierror.InvalidArgument("read_time %s is more than 35 days ago.", v)
	}
	return t, nil
}

// pageToken is an offset, as the token encodes it.
func parsePageToken(tok string) (int, error) {
	if tok == "" {
		return 0, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(tok)
	if err == nil {
		if n, err := strconv.Atoi(strings.TrimPrefix(string(b), "o:")); err == nil && n >= 0 && strings.HasPrefix(string(b), "o:") {
			return n, nil
		}
	}
	return 0, apierror.InvalidArgument("Invalid page token %q.", tok)
}

// A search's page token carries a digest of the request's other
// parameters: "The values of all other method parameters must be
// identical to those in the previous call" (SearchAllResourcesRequest and
// SearchAllIamPoliciesRequest.page_token); a token sent with others is
// refused. Google does not publish that refusal's text (UNVERIFIED,
// re-read 2026-12-02). The page size may change between pages.
func searchSignature(scope string, q url.Values, params ...string) string {
	h := sha256.New()
	h.Write([]byte(scope))
	for _, p := range params {
		vs := append([]string(nil), q[p]...)
		h.Write([]byte{0})
		h.Write([]byte(p + "=" + strings.Join(vs, "\x00")))
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func searchPageToken(n int, sig string) string {
	return base64.RawURLEncoding.EncodeToString([]byte("o:" + strconv.Itoa(n) + ":" + sig))
}

func parseSearchPageToken(tok, sig string) (int, error) {
	if tok == "" {
		return 0, nil
	}
	b, err := base64.RawURLEncoding.DecodeString(tok)
	if err == nil {
		p := strings.Split(string(b), ":")
		if len(p) == 3 && p[0] == "o" {
			if n, err := strconv.Atoi(p[1]); err == nil && n >= 0 {
				if p[2] != sig {
					return 0, apierror.InvalidArgument("Invalid page token %q: the request's other parameters must be identical to those of the call that returned it.", tok)
				}
				return n, nil
			}
		}
	}
	return 0, apierror.InvalidArgument("Invalid page token %q.", tok)
}

func pageTokenAt(n int) string {
	return base64.RawURLEncoding.EncodeToString([]byte("o:" + strconv.Itoa(n)))
}

func pageSize(v string, def, max int) (int, error) {
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, apierror.InvalidArgument("Invalid value at 'page_size' (TYPE_INT32), %q", v)
	}
	if n <= 0 {
		return def, nil
	}
	if n > max {
		n = max
	}
	return n, nil
}

// ---- assets.list ----

func (a iamAnalysis) listAssets(r *http.Request, parent string) (any, error) {
	q := r.URL.Query()
	s, err := a.scope(parent)
	if err != nil {
		return nil, err
	}
	inv := a.out.inventory()
	want, err := assetinv.ParseTypes(q["assetTypes"], inv.reg.Types())
	if err != nil {
		return nil, apierror.InvalidArgument("%v", err)
	}
	ct, err := parseContentType(q.Get("contentType"))
	if err != nil {
		return nil, err
	}
	if err := checkContent(ct, s.canon, q["relationshipTypes"]); err != nil {
		return nil, err
	}
	rels, err := checkRelationships(ct, q["relationshipTypes"], q["assetTypes"], want)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	readTime, err := parseReadTime(q.Get("readTime"), now)
	if err != nil {
		return nil, err
	}
	size, err := pageSize(q.Get("pageSize"), defaultListPageSize, maxListPageSize)
	if err != nil {
		return nil, err
	}
	off, err := parsePageToken(q.Get("pageToken"))
	if err != nil {
		return nil, err
	}
	all, err := a.assetsAt(r.Context(), s, want, readTime)
	if err != nil {
		return nil, err
	}
	var recs []*assetpb.Asset
	for _, x := range all {
		if !assetinv.Listed(x.GetAssetType()) {
			continue
		}
		recs = append(recs, assetinv.Content(x, ct, rels)...)
	}
	resp := &assetpb.ListAssetsResponse{ReadTime: timestamppb.New(now)}
	if !readTime.IsZero() {
		resp.ReadTime = timestamppb.New(readTime)
	}
	if off > len(recs) {
		off = len(recs)
	}
	end := off + size
	if end < len(recs) {
		resp.NextPageToken = pageTokenAt(end)
	} else {
		end = len(recs)
	}
	resp.Assets = recs[off:end]
	return resp, nil
}

// assetsAt are the scope's full assets now (a snapshot) or at a past
// readTime (the history, after a snapshot records the present).
func (a iamAnalysis) assetsAt(ctx context.Context, s assetScope, want *assetinv.TypeFilter, readTime time.Time) ([]*assetpb.Asset, error) {
	rs, err := a.snapshot(ctx, s, want)
	if err != nil {
		return nil, err
	}
	// A past readTime reads the history, which the snapshot above has
	// just brought up to date.
	if !readTime.IsZero() && time.Now().After(readTime) {
		return a.atTime(s, readTime, want)
	}
	now := time.Now().UTC()
	out := make([]*assetpb.Asset, 0, len(rs))
	hist, _ := a.history()
	for _, r := range rs {
		x, err := r.Asset(now)
		if err != nil {
			return nil, apierror.Internal(err, "build the asset")
		}
		// updateTime is when the version began, as the history has it.
		if v, ok, _ := hist.At(r.Name, now); ok {
			x.UpdateTime = timestamppb.New(v.Start)
		}
		out = append(out, x)
	}
	return out, nil
}

// ---- batchGetAssetsHistory ----

func (a iamAnalysis) assetsHistory(r *http.Request, parent string) (any, error) {
	q := r.URL.Query()
	if strings.HasPrefix(parent, "folders/") {
		return nil, apierror.InvalidArgument("Invalid parent %q: batchGetAssetsHistory takes projects/{PROJECT_ID}, projects/{PROJECT_NUMBER} or organizations/{ORGANIZATION_NUMBER}.", parent)
	}
	s, err := a.scope(parent)
	if err != nil {
		return nil, err
	}
	names := q["assetNames"]
	if len(names) > maxHistoryNames {
		return nil, apierror.InvalidArgument("asset_names has %d names; at most %d may be given.", len(names), maxHistoryNames)
	}
	ct, err := parseContentType(q.Get("contentType"))
	if err != nil {
		return nil, err
	}
	if err := checkContent(ct, s.canon, q["relationshipTypes"]); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	start, end := time.Time{}, now
	endNow := q.Get("readTimeWindow.endTime") == ""
	if v := q.Get("readTimeWindow.startTime"); v != "" {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return nil, apierror.InvalidArgument("Invalid value at 'read_time_window.start_time', %q", v)
		}
		start = t
	}
	if v := q.Get("readTimeWindow.endTime"); v != "" {
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return nil, apierror.InvalidArgument("Invalid value at 'read_time_window.end_time', %q", v)
		}
		end = t
	}
	cut := now.Add(-assetinv.Retention)
	if (!start.IsZero() && start.Before(cut)) || end.Before(cut) {
		return nil, apierror.InvalidArgument("read_time_window must be within the last 35 days.")
	}
	if !start.IsZero() && start.After(end) {
		return nil, apierror.InvalidArgument("read_time_window.start_time is after its end_time.")
	}
	resp := &assetpb.BatchGetAssetsHistoryResponse{}
	if len(names) == 0 {
		return resp, nil
	}
	// The present is recorded first: the requested assets' types only,
	// which records their changes and deletions as a full snapshot does
	// without reading every service in scope (main CI 46893405408: a full
	// snapshot of the crossservice instance outlasted the client's
	// deadline). A name the history has never held is looked for in its
	// service's types, then, still not found, in every type.
	hist, err := a.history()
	if err != nil {
		return nil, err
	}
	for i, n := range names {
		names[i] = canonicalAssetName(a, n)
	}
	want, err := historyTypes(hist, names)
	if err != nil {
		return nil, apierror.Internal(err, "read the asset history")
	}
	if _, err := a.snapshot(r.Context(), s, want); err != nil {
		return nil, err
	}
	if !want.Empty() {
		for _, n := range names {
			if t, err := hist.Type(n); err == nil && t == "" {
				if _, err := a.snapshot(r.Context(), s, nil); err != nil {
					return nil, err
				}
				break
			}
		}
	}
	if endNow {
		// No end_time is now: after the snapshot, so a version it
		// starts is in the window.
		end = time.Now().UTC()
	}
	var rels map[string]bool
	for _, n := range names {
		vs, err := hist.Versions(n)
		if err != nil {
			return nil, apierror.Internal(err, "read the asset history")
		}
		if len(vs) == 0 {
			return nil, apierror.InvalidArgument("Asset %s does not exist in %s.", n, parent)
		}
		x, err := vs[len(vs)-1].Decode()
		if err == nil && !inScope(x.GetAncestors(), s) {
			return nil, apierror.InvalidArgument("Asset %s does not exist in %s.", n, parent)
		}
		if ct == assetpb.ContentType_RELATIONSHIP && rels == nil {
			f, _ := assetinv.ParseTypes([]string{x.GetAssetType()}, nil)
			if rels, err = checkRelationships(ct, q["relationshipTypes"], []string{x.GetAssetType()}, f); err != nil {
				return nil, err
			}
		}
		w, err := assetinv.Window(vs, start, end, ct)
		if err != nil {
			return nil, apierror.Internal(err, "read the asset history")
		}
		if start.IsZero() {
			// No start: the snapshot at end_time.
			var at []*assetpb.TemporalAsset
			for _, t := range w {
				if !t.GetWindow().GetStartTime().AsTime().After(end) &&
					(t.GetWindow().GetEndTime() == nil || t.GetWindow().GetEndTime().AsTime().After(end)) {
					at = append(at, t)
				}
			}
			w = at
		}
		resp.Assets = append(resp.Assets, w...)
	}
	_ = rels
	return resp, nil
}

// historyTypes are the asset types a snapshot for names takes: each
// recorded name's own type, and every type of the service of a name the
// history has not held (//pubsub.googleapis.com/... is
// pubsub.googleapis.com's); nil, every type, for a name with no service.
func historyTypes(hist *assetinv.History, names []string) (*assetinv.TypeFilter, error) {
	var types, services []string
	for _, n := range names {
		t, err := hist.Type(n)
		if err != nil {
			return nil, err
		}
		if t != "" {
			types = append(types, t)
			continue
		}
		host, _, ok := strings.Cut(strings.TrimPrefix(n, "//"), "/")
		if !strings.HasPrefix(n, "//") || !ok || host == "" {
			return nil, nil
		}
		services = append(services, host)
	}
	return assetinv.ForTypes(types, services), nil
}

// ---- searchAllResources ----

// searchOrderFields are orderBy's fields.
var searchOrderFields = map[string]bool{"name": true, "assetType": true, "project": true, "displayName": true,
	"description": true, "location": true, "createTime": true, "updateTime": true, "state": true,
	"parentFullResourceName": true, "parentAssetType": true}

// searchDefaultMask are the fields returned with no readMask.
var searchDefaultMask = []string{"name", "assetType", "project", "folders", "organization", "displayName", "description",
	"location", "labels", "tags", "effectiveTags", "networkTags", "kmsKeys", "createTime", "updateTime", "state",
	"additionalAttributes", "parentFullResourceName", "parentAssetType"}

type orderKey struct {
	field string
	desc  bool
}

func parseOrderBy(v string, allowed map[string]bool) ([]orderKey, error) {
	var out []orderKey
	if strings.TrimSpace(v) == "" {
		return nil, nil
	}
	for _, part := range strings.Split(v, ",") {
		f := strings.Fields(part)
		if len(f) == 0 || len(f) > 2 || (len(f) == 2 && !strings.EqualFold(f[1], "DESC") && !strings.EqualFold(f[1], "ASC")) {
			return nil, apierror.InvalidArgument("Invalid order_by %q.", v)
		}
		if !allowed[f[0]] {
			return nil, apierror.InvalidArgument("Invalid order_by %q: %s cannot be sorted on.", v, f[0])
		}
		out = append(out, orderKey{field: f[0], desc: len(f) == 2 && strings.EqualFold(f[1], "DESC")})
	}
	return out, nil
}

// fieldValue is a message's field, by its JSON name, as a sortable string.
func fieldValue(m proto.Message, jsonName string) string {
	rm := m.ProtoReflect()
	fd := rm.Descriptor().Fields().ByJSONName(jsonName)
	if fd == nil {
		return ""
	}
	v := rm.Get(fd)
	if fd.Kind() == protoreflect.MessageKind {
		if ts, ok := v.Message().Interface().(*timestamppb.Timestamp); ok && rm.Has(fd) {
			return ts.AsTime().UTC().Format(time.RFC3339Nano)
		}
		return ""
	}
	return v.String()
}

func sortBy[T proto.Message](items []T, keys []orderKey) {
	if len(keys) == 0 {
		return
	}
	sort.SliceStable(items, func(i, j int) bool {
		for _, k := range keys {
			a, b := fieldValue(items[i], k.field), fieldValue(items[j], k.field)
			if a == b {
				continue
			}
			if k.desc {
				return a > b
			}
			return a < b
		}
		return false
	})
}

// applyMask keeps a message's fields the mask names, by JSON or proto
// name; "*" keeps every field.
func applyMask(m proto.Message, paths []string) {
	keep := map[string]bool{}
	for _, p := range paths {
		if p == "*" {
			return
		}
		keep[p] = true
	}
	rm := m.ProtoReflect()
	fs := rm.Descriptor().Fields()
	for i := 0; i < fs.Len(); i++ {
		fd := fs.Get(i)
		if !keep[fd.JSONName()] && !keep[string(fd.Name())] {
			rm.Clear(fd)
		}
	}
}

func parseReadMask(v string, m proto.Message) ([]string, error) {
	if strings.TrimSpace(v) == "" {
		return searchDefaultMask, nil
	}
	fs := m.ProtoReflect().Descriptor().Fields()
	var out []string
	for _, p := range strings.Split(v, ",") {
		p = strings.TrimSpace(p)
		if p == "*" {
			return []string{"*"}, nil
		}
		root, _, _ := strings.Cut(p, ".")
		if fs.ByJSONName(root) == nil && fs.ByName(protoreflect.Name(root)) == nil {
			return nil, apierror.InvalidArgument("Invalid read_mask %q: %s is not a field of ResourceSearchResult.", v, p)
		}
		out = append(out, root)
	}
	return out, nil
}

func (a iamAnalysis) searchResources(r *http.Request, scope string) (any, error) {
	q, err := requestValues(r)
	if err != nil {
		return nil, err
	}
	s, err := a.scope(scope)
	if err != nil {
		return nil, err
	}
	inv := a.out.inventory()
	want, err := assetinv.ParseTypes(q["assetTypes"], inv.reg.Types())
	if err != nil {
		return nil, apierror.InvalidArgument("%v", err)
	}
	query, err := assetinv.Parse(q.Get("query"), assetinv.ResourceGrammar)
	if err != nil {
		return nil, apierror.InvalidArgument("%v", err)
	}
	order, err := parseOrderBy(q.Get("orderBy"), searchOrderFields)
	if err != nil {
		return nil, err
	}
	mask, err := parseReadMask(q.Get("readMask"), &assetpb.ResourceSearchResult{})
	if err != nil {
		return nil, err
	}
	size, err := pageSize(q.Get("pageSize"), defaultSearchPage, maxSearchPageSize)
	if err != nil {
		return nil, err
	}
	sig := searchSignature(scope, q, "query", "assetTypes", "orderBy", "readMask")
	off, err := parseSearchPageToken(q.Get("pageToken"), sig)
	if err != nil {
		return nil, err
	}
	rs, err := a.snapshot(r.Context(), s, want)
	if err != nil {
		return nil, err
	}
	tag := a.searchTagger()
	var results []*assetpb.ResourceSearchResult
	for _, x := range rs {
		if !assetinv.Searched(x.AssetType) {
			continue
		}
		res := x.SearchResult()
		tag(res)
		if query.Matches(assetinv.SearchDoc(res)) {
			results = append(results, res)
		}
	}
	sortBy(results, order)
	resp := &assetpb.SearchAllResourcesResponse{}
	if off > len(results) {
		off = len(results)
	}
	end := off + size
	if end < len(results) {
		resp.NextPageToken = searchPageToken(end, sig)
	} else {
		end = len(results)
	}
	for _, res := range results[off:end] {
		applyMask(res, mask)
	}
	resp.Results = results[off:end]
	return resp, nil
}

// ---- searchAllIamPolicies ----

var searchIAMOrderFields = map[string]bool{"resource": true, "assetType": true, "project": true}

func (a iamAnalysis) searchPolicies(r *http.Request, scope string) (any, error) {
	q, err := requestValues(r)
	if err != nil {
		return nil, err
	}
	s, err := a.scope(scope)
	if err != nil {
		return nil, err
	}
	inv := a.out.inventory()
	want, err := assetinv.ParseTypes(q["assetTypes"], inv.reg.Types())
	if err != nil {
		return nil, apierror.InvalidArgument("%v", err)
	}
	query, err := assetinv.Parse(q.Get("query"), assetinv.IAMGrammar)
	if err != nil {
		return nil, apierror.InvalidArgument("%v", err)
	}
	order, err := parseOrderBy(q.Get("orderBy"), searchIAMOrderFields)
	if err != nil {
		return nil, err
	}
	size, err := pageSize(q.Get("pageSize"), defaultSearchPage, maxSearchPageSize)
	if err != nil {
		return nil, err
	}
	sig := searchSignature(scope, q, "query", "assetTypes", "orderBy")
	off, err := parseSearchPageToken(q.Get("pageToken"), sig)
	if err != nil {
		return nil, err
	}
	rs, err := a.snapshot(r.Context(), s, want)
	if err != nil {
		return nil, err
	}
	explain := len(query.Fields["policy.role.permissions"]) > 0
	// A role's permissions: a predefined or custom role's own; a basic
	// role's, which are derived per permission, are the permissions the
	// query names that it grants.
	ev := &iameval.Evaluator{Source: registrySource{reg: a.reg}}
	if a.e != nil && a.e.Eval != nil {
		ev = a.e.Eval
	}
	var named []string
	for _, v := range query.Fields["policy.role.permissions"] {
		if !strings.Contains(v, "*") && strings.Count(v, ".") >= 2 {
			named = append(named, v)
		}
	}
	perms := map[string][]string{}
	permsOf := func(role string) []string {
		if p, ok := perms[role]; ok {
			return p
		}
		p := ev.RolePermissions(role)
		if p == nil {
			for _, n := range named {
				if ev.RoleGrants(role, n, "") {
					p = append(p, n)
				}
			}
		}
		perms[role] = p
		return p
	}
	var results []*assetpb.IamPolicySearchResult
	for _, x := range rs {
		pol := assetinv.Policy(x.IAMPolicy)
		if pol == nil || len(pol.GetBindings()) == 0 || !assetinv.Searched(x.AssetType) {
			continue
		}
		res := &assetpb.IamPolicySearchResult{Resource: x.Name, AssetType: x.AssetType}
		res.Project, res.Folders, res.Organization = assetinv.Placement(x.Ancestors)
		if x.AssetType == "cloudresourcemanager.googleapis.com/Folder" || x.AssetType == "cloudresourcemanager.googleapis.com/Organization" {
			res.Project = ""
		}
		matched := pol
		matched.Bindings = nil
		var exp *assetpb.IamPolicySearchResult_Explanation
		for _, b := range assetinv.Policy(x.IAMPolicy).GetBindings() {
			bp := permsOf(b.GetRole())
			if !query.Matches(assetinv.BindingDoc(res, b, bp)) {
				continue
			}
			matched.Bindings = append(matched.Bindings, b)
			if explain {
				if m := query.MatchedPermissions(bp); len(m) > 0 {
					if exp == nil {
						exp = &assetpb.IamPolicySearchResult_Explanation{MatchedPermissions: map[string]*assetpb.IamPolicySearchResult_Explanation_Permissions{}}
					}
					exp.MatchedPermissions[b.GetRole()] = &assetpb.IamPolicySearchResult_Explanation_Permissions{Permissions: m}
				}
			}
		}
		if len(matched.Bindings) == 0 {
			continue
		}
		res.Policy = matched
		res.Explanation = exp
		results = append(results, res)
	}
	sortBy(results, order)
	resp := &assetpb.SearchAllIamPoliciesResponse{}
	if off > len(results) {
		off = len(results)
	}
	end := off + size
	if end < len(results) {
		resp.NextPageToken = searchPageToken(end, sig)
	} else {
		end = len(results)
	}
	resp.Results = results[off:end]
	return resp, nil
}

// ---- the hierarchy's assets ----

const crmDiscovery = "https://www.googleapis.com/discovery/v1/apis/cloudresourcemanager/"

// hierarchyAssets are a container's own assets: a project's Project and
// the tag keys it parents (with their values); a folder's Folder; the
// organization's Organization and its tag keys.
func (a iamAnalysis) hierarchyAssets(ctx context.Context, container string, keep func(string) bool) []assetinv.Resource {
	reg := a.registry()
	if reg == nil {
		return nil
	}
	src := registrySource{reg: a.reg}
	var out []assetinv.Resource
	add := func(r assetinv.Resource) {
		if keep(r.AssetType) {
			out = append(out, r)
		}
	}
	parentFull := ""
	switch {
	case strings.HasPrefix(container, "projects/"):
		id := strings.TrimPrefix(container, "projects/")
		p, err := reg.Get(id)
		if err != nil {
			return nil
		}
		num := strconv.FormatInt(resource.ProjectNumber(id), 10)
		data := map[string]any{"projectNumber": num, "projectId": p.ProjectID, "lifecycleState": string(p.State),
			"name": p.DisplayName, "createTime": p.CreateTime}
		if len(p.Labels) > 0 {
			data["labels"] = p.Labels
		}
		if kind, pid, ok := strings.Cut(p.Parent, "/"); ok {
			data["parent"] = map[string]any{"type": strings.TrimSuffix(kind, "s"), "id": pid}
			if kind == "organizations" {
				data["parent"] = map[string]any{"type": "organization", "id": pid}
			}
			parentFull = iameval.CRMPrefix + p.Parent
		}
		pr := assetinv.Resource{Name: iameval.CRMPrefix + "projects/" + num, AssetType: "cloudresourcemanager.googleapis.com/Project",
			Project: id, Data: data, Parent: parentFull, Version: "v1", DiscoveryName: "Project",
			DiscoveryURI: crmDiscovery + "v1/rest", DisplayName: p.DisplayName, State: string(p.State),
			IAMPolicy: src.Policy("projects/" + id), OrgPolicies: a.orgPolicies("projects/" + id),
			Additional: map[string]any{"projectId": p.ProjectID}}
		if strings.HasPrefix(p.Parent, "folders/") {
			pr.ParentType = "cloudresourcemanager.googleapis.com/Folder"
		} else if p.Parent != "" {
			pr.ParentType = "cloudresourcemanager.googleapis.com/Organization"
		}
		add(pr)
		out = append(out, a.tagAssets(reg, []string{"projects/" + id, "projects/" + num}, id)...)
		out = append(out, a.bindingAssets(reg, container, id)...)
		out = append(out, a.lienAssets(reg, id)...)
	case strings.HasPrefix(container, "folders/"):
		f, err := reg.Folder(container)
		if err != nil {
			return nil
		}
		data := map[string]any{"name": f.Name, "parent": f.Parent, "displayName": f.DisplayName,
			"lifecycleState": string(f.State), "createTime": f.CreateTime}
		ptype := "cloudresourcemanager.googleapis.com/Organization"
		if strings.HasPrefix(f.Parent, "folders/") {
			ptype = "cloudresourcemanager.googleapis.com/Folder"
		}
		add(assetinv.Resource{Name: iameval.CRMPrefix + f.Name, AssetType: "cloudresourcemanager.googleapis.com/Folder",
			Data: data, Parent: iameval.CRMPrefix + f.Parent, ParentType: ptype, Version: "v1", DiscoveryName: "Folder",
			DiscoveryURI: crmDiscovery + "v1/rest", DisplayName: f.DisplayName, State: string(f.State),
			IAMPolicy: src.Policy(f.Name), OrgPolicies: a.orgPolicies(f.Name)})
		out = append(out, a.bindingAssets(reg, container, "")...)
	case container == resourcemanager.OrganizationName:
		data := map[string]any{"name": container, "displayName": resourcemanager.OrganizationDomain,
			"owner":        map[string]any{"directoryCustomerId": resourcemanager.OrganizationCustomerID},
			"creationTime": resourcemanager.OrganizationCreateTime, "lifecycleState": "ACTIVE"}
		add(assetinv.Resource{Name: iameval.CRMPrefix + container, AssetType: "cloudresourcemanager.googleapis.com/Organization",
			Data: data, Version: "v1", DiscoveryName: "Organization", DiscoveryURI: crmDiscovery + "v1/rest",
			DisplayName: resourcemanager.OrganizationDomain, State: "ACTIVE",
			IAMPolicy: src.Policy(container), OrgPolicies: a.orgPolicies(container)})
		out = append(out, a.tagAssets(reg, []string{container}, "")...)
		out = append(out, a.bindingAssets(reg, container, "")...)
	}
	_ = ctx
	var kept []assetinv.Resource
	for _, r := range out {
		if keep(r.AssetType) {
			kept = append(kept, assetinv.Derive(r))
		}
	}
	return kept
}

// orgPolicies are the v1 organization policies set on a container.
func (a iamAnalysis) orgPolicies(name string) []map[string]any {
	reg := a.registry()
	if reg == nil {
		return nil
	}
	ps, err := reg.OrgPolicies(name)
	if err != nil {
		return nil
	}
	var out []map[string]any
	for _, p := range ps {
		b, err := json.Marshal(p)
		if err != nil {
			continue
		}
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

// tagAssets are the tag keys parented by one of parents, and their
// values (cloudresourcemanager.googleapis.com/TagKey and TagValue, v3).
func (a iamAnalysis) tagAssets(reg *resourcemanager.Registry, parents []string, project string) []assetinv.Resource {
	keys, err := reg.AllTagKeys()
	if err != nil {
		return nil
	}
	isParent := map[string]bool{}
	for _, p := range parents {
		isParent[p] = true
	}
	src := registrySource{reg: a.reg}
	var out []assetinv.Resource
	for _, k := range keys {
		if !isParent[k.GetParent()] {
			continue
		}
		kb, _ := protojson.Marshal(k)
		var kd map[string]any
		_ = json.Unmarshal(kb, &kd)
		ptype := "cloudresourcemanager.googleapis.com/Project"
		if strings.HasPrefix(k.GetParent(), "organizations/") {
			ptype = "cloudresourcemanager.googleapis.com/Organization"
		}
		out = append(out, assetinv.Resource{Name: iameval.CRMPrefix + k.GetName(), AssetType: "cloudresourcemanager.googleapis.com/TagKey",
			Project: project, Data: kd, Parent: iameval.CRMPrefix + k.GetParent(), ParentType: ptype, Version: "v3",
			DiscoveryName: "TagKey", DiscoveryURI: crmDiscovery + "v3/rest", DisplayName: k.GetShortName(),
			IAMPolicy: src.Policy(k.GetName())})
		vals, _ := reg.TagValues(k.GetName())
		for _, v := range vals {
			vb, _ := protojson.Marshal(v)
			var vd map[string]any
			_ = json.Unmarshal(vb, &vd)
			out = append(out, assetinv.Resource{Name: iameval.CRMPrefix + v.GetName(), AssetType: "cloudresourcemanager.googleapis.com/TagValue",
				Project: project, Data: vd, Parent: iameval.CRMPrefix + k.GetName(), ParentType: "cloudresourcemanager.googleapis.com/TagKey",
				Version: "v3", DiscoveryName: "TagValue", DiscoveryURI: crmDiscovery + "v3/rest", DisplayName: v.GetShortName(),
				IAMPolicy: src.Policy(v.GetName())})
		}
	}
	return out
}

// bindingAssets are the tag bindings under a container
// (cloudresourcemanager.googleapis.com/TagBinding, v3, #2366): a
// project's are those on it and on its other resources, each its own
// asset, //cloudresourcemanager.googleapis.com/tagBindings/{binding}.
func (a iamAnalysis) bindingAssets(reg *resourcemanager.Registry, container, project string) []assetinv.Resource {
	bs, err := reg.TagBindingsOf(container)
	if err != nil {
		return nil
	}
	var out []assetinv.Resource
	for _, b := range bs {
		bb, _ := protojson.Marshal(b)
		var d map[string]any
		_ = json.Unmarshal(bb, &d)
		r := assetinv.Resource{Name: iameval.CRMPrefix + b.GetName(), AssetType: "cloudresourcemanager.googleapis.com/TagBinding",
			Project: project, Data: d, Version: "v3", DiscoveryName: "TagBinding", DiscoveryURI: crmDiscovery + "v3/rest"}
		if !strings.HasPrefix(container, "projects/") {
			r.Parent = iameval.CRMPrefix + container
			r.ParentType = "cloudresourcemanager.googleapis.com/Folder"
			if strings.HasPrefix(container, "organizations/") {
				r.ParentType = "cloudresourcemanager.googleapis.com/Organization"
			}
		}
		out = append(out, r)
	}
	return out
}

// lienAssets are a project's liens (cloudresourcemanager.googleapis.com/Lien,
// v3, #2366), named //cloudresourcemanager.googleapis.com/liens/{id}.
// Google keeps them out of listing, export and feeds: search finds them.
func (a iamAnalysis) lienAssets(reg *resourcemanager.Registry, project string) []assetinv.Resource {
	ls, err := reg.Liens("projects/" + project)
	if err != nil {
		return nil
	}
	var out []assetinv.Resource
	for _, l := range ls {
		out = append(out, assetinv.Resource{Name: iameval.CRMPrefix + l.Name, AssetType: "cloudresourcemanager.googleapis.com/Lien",
			Project: project, Data: toMap(l), Version: "v3", DiscoveryName: "Lien", DiscoveryURI: crmDiscovery + "v3/rest",
			Description: l.Reason})
	}
	return out
}

// canonicalAssetName is an asset name as the inventory keeps it: a
// project's by number, as the resource name format allows either.
func canonicalAssetName(a iamAnalysis, n string) string {
	if id, ok := strings.CutPrefix(n, iameval.CRMPrefix+"projects/"); ok && !strings.Contains(id, "/") {
		if _, err := strconv.ParseInt(id, 10, 64); err != nil {
			return iameval.CRMPrefix + projectNumberName(id)
		}
	}
	return n
}

// camelQuery renames snake_case query parameters (asset_types,
// read_time_window.start_time) to the camelCase ones the handlers read, as
// Google's JSON transcoding accepts either: hashicorp/google's search data
// source sends asset_types.
func camelQuery(r *http.Request) {
	q := r.URL.Query()
	changed := false
	for k, v := range q {
		if !strings.Contains(k, "_") {
			continue
		}
		segs := strings.Split(k, ".")
		for i, s := range segs {
			parts := strings.Split(s, "_")
			for j := 1; j < len(parts); j++ {
				if parts[j] != "" {
					parts[j] = strings.ToUpper(parts[j][:1]) + parts[j][1:]
				}
			}
			segs[i] = strings.Join(parts, "")
		}
		c := strings.Join(segs, ".")
		if _, ok := q[c]; !ok {
			q[c] = v
		}
		delete(q, k)
		changed = true
	}
	if changed {
		r.URL.RawQuery = q.Encode()
	}
}
