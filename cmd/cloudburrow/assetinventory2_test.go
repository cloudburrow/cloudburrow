package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/orgpolicy/apiv2/orgpolicypb"
	asset "google.golang.org/api/cloudasset/v1"

	"github.com/cloudburrow/cloudburrow/internal/assetinv"
	"github.com/cloudburrow/cloudburrow/internal/iameval"
	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
)

// TestAssetRESTSourceListsAcrossLocations (#2366): a REST source lists a
// collection at locations/- where the API accepts it, at each location
// ListLocations answers where it does not, a global collection by its
// parent, and children under each item, with Google's names, types,
// locations and parents.
func TestAssetRESTSourceListsAcrossLocations(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		var body any
		switch r.URL.Path {
		case "/v1/projects/p1/secrets":
			body = map[string]any{"secrets": []any{map[string]any{"name": "projects/123/secrets/s1", "labels": map[string]any{"env": "prod"}}}}
		case "/v1/projects/123/secrets/s1/versions":
			body = map[string]any{"versions": []any{map[string]any{"name": "projects/123/secrets/s1/versions/1", "state": "ENABLED"}}}
		case "/v2/projects/p1/locations/-/queues":
			http.Error(w, `{"error":{"code":400}}`, http.StatusBadRequest)
			return
		case "/v2/projects/p1/locations":
			body = map[string]any{"locations": []any{map[string]any{"locationId": "us-central1"}, map[string]any{"locationId": "europe-west1"}}}
		case "/v2/projects/p1/locations/us-central1/queues":
			if r.URL.Query().Get("pageToken") == "" {
				body = map[string]any{"queues": []any{map[string]any{"name": "projects/p1/locations/us-central1/queues/q1"}}, "nextPageToken": "n"}
			} else {
				body = map[string]any{"queues": []any{map[string]any{"name": "projects/p1/locations/us-central1/queues/q2"}}}
			}
		case "/v2/projects/p1/locations/europe-west1/queues":
			body = map[string]any{}
		case "/v2/projects/p1/sinks":
			body = map[string]any{"sinks": []any{map[string]any{"name": "to-bq", "destination": "bigquery.googleapis.com/x"}}}
		default:
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(body)
	}))
	defer srv.Close()
	d := assetDeps{out: &assetOutputs{}, local: func(api string) string { return srv.URL }}
	find := func(api string) restSource {
		for _, s := range restAssetSources {
			if s.API == api {
				return s
			}
		}
		t.Fatalf("no source %s", api)
		return restSource{}
	}
	ctx := context.Background()
	list := func(d assetDeps, s restSource) []assetinv.Resource {
		rs, err := d.restAssets(s)(ctx, "p1")
		if err != nil {
			t.Errorf("%s: %v", s.API, err)
		}
		return rs
	}
	got := map[string]string{}
	for _, api := range []string{"secretmanager", "cloudtasks"} {
		for _, r := range list(d, find(api)) {
			got[r.Name] = r.AssetType + " " + r.Location + " " + r.Parent
		}
	}
	logging := find("logging")
	logging.Top = logging.Top[1:2] // its sinks
	for _, r := range list(d, logging) {
		got[r.Name] = r.AssetType + " " + r.Location + " " + r.Parent
	}
	num := projectNumberName("p1")
	want := map[string]string{
		"//secretmanager.googleapis.com/projects/123/secrets/s1":            "secretmanager.googleapis.com/Secret global ",
		"//secretmanager.googleapis.com/projects/123/secrets/s1/versions/1": "secretmanager.googleapis.com/SecretVersion global //secretmanager.googleapis.com/projects/123/secrets/s1",
		// Queues and sinks are named by project number, as Google's
		// resource name format names them.
		"//cloudtasks.googleapis.com/" + num + "/locations/us-central1/queues/q1": "cloudtasks.googleapis.com/Queue us-central1 ",
		"//cloudtasks.googleapis.com/" + num + "/locations/us-central1/queues/q2": "cloudtasks.googleapis.com/Queue us-central1 ",
		"//logging.googleapis.com/" + num + "/sinks/to-bq":                        "logging.googleapis.com/LogSink global ",
	}
	for n, w := range want {
		if got[n] != w {
			t.Errorf("%s = %q, want %q", n, got[n], w)
		}
	}
	if len(got) != len(want) {
		t.Errorf("listed %v", got)
	}
	// The version's parent type is the secret's.
	for _, r := range list(d, find("secretmanager")) {
		if r.AssetType == "secretmanager.googleapis.com/SecretVersion" && r.ParentType != "secretmanager.googleapis.com/Secret" {
			t.Errorf("version parent type = %q", r.ParentType)
		}
	}
	// A product with no base lists nothing.
	if rs := list(assetDeps{local: func(string) string { return "" }}, find("redis")); len(rs) != 0 {
		t.Errorf("unserved product listed %d", len(rs))
	}
}

// TestRESTSourceTypesAreGoogles: every type a REST source reports is in
// Google's list (types.go), so assetTypes accepts it by name.
func TestRESTSourceTypesAreGoogles(t *testing.T) {
	g := map[string]bool{}
	for _, x := range assetinv.GoogleTypes {
		g[x] = true
	}
	for _, s := range append(append(append([]restSource(nil), restAssetSources...), restAssetSources3...), restAssetSources5...) {
		for _, ty := range s.types() {
			if !g[ty] {
				t.Errorf("%s reports %s, which GoogleTypes does not list", s.API, ty)
			}
		}
	}
}

func TestQueryTablesRewritesOnlyIdentifiers(t *testing.T) {
	known := map[string]bool{"compute_googleapis_com_Instance": true, "STANDARD_METADATA": true, "IAM_POLICY": true}
	stmt := "SELECT name, 'compute_googleapis_com_Instance' AS s FROM compute_googleapis_com_Instance i " +
		"JOIN `STANDARD_METADATA` m ON m.name = i.name -- IAM_POLICY\nWHERE i.resource.data.IAM_POLICY IS NULL"
	used, out := queryTables(stmt, known, "p", "ds")
	if !used["compute_googleapis_com_Instance"] || !used["STANDARD_METADATA"] || used["IAM_POLICY"] {
		t.Errorf("used = %v", used)
	}
	if !strings.Contains(out, "FROM `p.ds.compute_googleapis_com_Instance` i") || !strings.Contains(out, "JOIN `p.ds.STANDARD_METADATA` m") ||
		!strings.Contains(out, "'compute_googleapis_com_Instance' AS s") || !strings.Contains(out, "-- IAM_POLICY") ||
		!strings.Contains(out, "data.IAM_POLICY") {
		t.Errorf("rewritten = %s", out)
	}
	for stmt, want := range map[string]string{"select 1": "SELECT", " /* c */ WITH x AS (SELECT 1) SELECT * FROM x": "WITH",
		"-- c\nDELETE FROM t": "DELETE", "(SELECT 1)": "SELECT"} {
		if got := firstKeyword(stmt); got != want {
			t.Errorf("firstKeyword(%q) = %q, want %q", stmt, got, want)
		}
	}
}

func TestQueryAssetsRefusesWhatGoogleRefuses(t *testing.T) {
	f, _ := newInventoryFixture(t)
	for body, want := range map[string]string{
		`{}`: "statement or job_reference",
		`{"statement":"DELETE FROM compute_googleapis_com_Instance WHERE true"}`:                                          "must be a SELECT",
		`{"statement":"SELECT 1","readTimeWindow":{"startTime":"2026-11-01T00:00:00Z","endTime":"2026-11-20T00:00:00Z"}}`: "7 days",
		`{"jobReference":"nope"}`:                            "Invalid job_reference",
		`{"jobReference":"` + strings.Repeat("0", 64) + `"}`: "was not found",
		`{"statement":"SELECT 1","pageSize":-1}`:             "page_size",
		`{"statement":"SELECT 1","outputConfig":{"bigqueryDestination":{"dataset":"projects/an-proj/datasets/d"}}}`: "dataset and table",
	} {
		code, b := f.call(t, http.MethodPost, "/v1/projects/an-proj:queryAssets", nil, body)
		if code < 400 || !strings.Contains(string(b), want) {
			t.Errorf("%s = %d %s, want %q", body, code, b, want)
		}
	}
	// Without the instance's BigQuery a statement cannot run.
	code, b := f.call(t, http.MethodPost, "/v1/projects/an-proj:queryAssets", nil, `{"statement":"SELECT name FROM STANDARD_METADATA"}`)
	if code != http.StatusBadRequest || !strings.Contains(string(b), "BigQuery") {
		t.Errorf("no BigQuery = %d %s", code, b)
	}
}

func TestBatchGetEffectiveIamPolicies(t *testing.T) {
	f, _ := newInventoryFixture(t)
	num := projectNumberName("an-proj")
	sa := "//iam.googleapis.com/projects/an-proj/serviceAccounts/" + f.sa
	q := url.Values{"names": {sa, "//cloudresourcemanager.googleapis.com/projects/an-proj"}}
	code, b := f.call(t, http.MethodGet, "/v1/"+f.folder+"/effectiveIamPolicies:batchGet", q, "")
	resp := decode[asset.BatchGetEffectiveIamPoliciesResponse](t, code, b)
	if len(resp.PolicyResults) != 2 || resp.PolicyResults[0].FullResourceName != sa {
		t.Fatalf("results = %s", b)
	}
	var attached []string
	for _, p := range resp.PolicyResults[0].Policies {
		attached = append(attached, p.AttachedResource)
	}
	// The project's and the folder's (the scope), not the organization's.
	want := []string{"//cloudresourcemanager.googleapis.com/" + num, "//cloudresourcemanager.googleapis.com/" + f.folder}
	if strings.Join(attached, ",") != strings.Join(want, ",") {
		t.Errorf("attached = %v, want %v", attached, want)
	}
	// Under a scope it is not in, a resource has no policies.
	code, b = f.call(t, http.MethodGet, "/v1/projects/an-other/effectiveIamPolicies:batchGet", url.Values{"names": {sa}}, "")
	if r := decode[asset.BatchGetEffectiveIamPoliciesResponse](t, code, b); len(r.PolicyResults[0].Policies) != 0 {
		t.Errorf("outside the scope = %s", b)
	}
	many := url.Values{}
	for i := 0; i < 21; i++ {
		many.Add("names", sa)
	}
	if code, b := f.call(t, http.MethodGet, "/v1/projects/an-proj/effectiveIamPolicies:batchGet", many, ""); code != http.StatusBadRequest || !strings.Contains(string(b), "20") {
		t.Errorf("21 names = %d %s", code, b)
	}
}

func TestAnalyzeMove(t *testing.T) {
	f, _ := newInventoryFixture(t)
	if _, err := f.reg.SetPolicyV2(&orgpolicypb.Policy{Name: f.folder + "/policies/compute.requireOsLogin",
		Spec: &orgpolicypb.PolicySpec{Rules: []*orgpolicypb.PolicySpec_PolicyRule{{Kind: &orgpolicypb.PolicySpec_PolicyRule_Enforce{Enforce: true}}}}}, true); err != nil {
		t.Fatal(err)
	}
	code, b := f.call(t, http.MethodGet, "/v1/projects/an-proj:analyzeMove", url.Values{"destinationParent": {resourcemanager.OrganizationName}}, "")
	resp := decode[asset.AnalyzeMoveResponse](t, code, b)
	byName := map[string]*asset.MoveAnalysisResult{}
	for _, m := range resp.MoveAnalysis {
		byName[m.DisplayName] = m.Analysis
	}
	if len(byName["Cloud Resource Manager"].Blockers) != 0 {
		t.Errorf("blockers = %s", b)
	}
	if w := byName["IAM"].Warnings; len(w) != 1 || !strings.Contains(w[0].Detail, "roles/secretmanager.secretAccessor") || !strings.Contains(w[0].Detail, "no longer") {
		t.Errorf("IAM warnings = %s", b)
	}
	if w := byName["Organization Policy"].Warnings; len(w) != 1 || !strings.Contains(w[0].Detail, "constraints/compute.requireOsLogin") {
		t.Errorf("org policy warnings = %s", b)
	}
	// BASIC is the blockers alone.
	code, b = f.call(t, http.MethodGet, "/v1/projects/an-proj:analyzeMove", url.Values{"destinationParent": {f.folder}, "view": {"BASIC"}}, "")
	resp = decode[asset.AnalyzeMoveResponse](t, code, b)
	if len(resp.MoveAnalysis) != 1 || len(resp.MoveAnalysis[0].Analysis.Blockers) != 1 {
		t.Errorf("BASIC into its own folder = %s", b)
	}
	for q, want := range map[string]string{"": "destination_parent", "destinationParent=projects/x": "folders/", "destinationParent=folders/9": "does not exist"} {
		v, _ := url.ParseQuery(q)
		if code, b := f.call(t, http.MethodGet, "/v1/projects/an-proj:analyzeMove", v, ""); code != http.StatusBadRequest || !strings.Contains(string(b), want) {
			t.Errorf("%q = %d %s", q, code, b)
		}
	}
	if code, b := f.call(t, http.MethodGet, "/v1/"+f.folder+":analyzeMove", url.Values{"destinationParent": {resourcemanager.OrganizationName}}, ""); code != http.StatusBadRequest {
		t.Errorf("a folder = %d %s", code, b)
	}
}

func TestAnalyzeOrgPolicies(t *testing.T) {
	f, _ := newInventoryFixture(t)
	enforce := func(on bool) *orgpolicypb.PolicySpec {
		return &orgpolicypb.PolicySpec{Rules: []*orgpolicypb.PolicySpec_PolicyRule{{Kind: &orgpolicypb.PolicySpec_PolicyRule_Enforce{Enforce: on}}}}
	}
	if _, err := f.reg.SetPolicyV2(&orgpolicypb.Policy{Name: f.folder + "/policies/iam.disableServiceAccountKeyCreation", Spec: enforce(true)}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reg.SetPolicyV2(&orgpolicypb.Policy{Name: "projects/an-other/policies/iam.disableServiceAccountKeyCreation", Spec: enforce(false)}, true); err != nil {
		t.Fatal(err)
	}
	org := resourcemanager.OrganizationName
	c := url.Values{"constraint": {"constraints/iam.disableServiceAccountKeyCreation"}}
	code, b := f.call(t, http.MethodGet, "/v1/"+org+":analyzeOrgPolicies", c, "")
	resp := decode[asset.AnalyzeOrgPoliciesResponse](t, code, b)
	if len(resp.OrgPolicyResults) != 2 || resp.Constraint.GoogleDefinedConstraint == nil || resp.Constraint.GoogleDefinedConstraint.BooleanConstraint == nil {
		t.Fatalf("analyzeOrgPolicies = %s", b)
	}
	folderFull := "//cloudresourcemanager.googleapis.com/" + f.folder
	var folderRes *asset.OrgPolicyResult
	for _, r := range resp.OrgPolicyResults {
		if r.ConsolidatedPolicy.AttachedResource == folderFull {
			folderRes = r
		}
	}
	if folderRes == nil || !folderRes.ConsolidatedPolicy.Rules[0].Enforce || len(folderRes.PolicyBundle) != 2 || folderRes.PolicyBundle[1].AttachedResource != "" ||
		folderRes.Organization != org || len(folderRes.Folders) != 1 {
		t.Errorf("folder's result = %s", b)
	}
	cf := url.Values{"constraint": c["constraint"], "filter": {`consolidatedPolicy.attached_resource="` + folderFull + `"`}}
	if code, b := f.call(t, http.MethodGet, "/v1/"+org+":analyzeOrgPolicies", cf, ""); len(decode[asset.AnalyzeOrgPoliciesResponse](t, code, b).OrgPolicyResults) != 1 {
		t.Errorf("filtered = %s", b)
	}

	// Governed containers: every container, with what applies to it.
	code, b = f.call(t, http.MethodGet, "/v1/"+org+":analyzeOrgPolicyGovernedContainers",
		url.Values{"constraint": c["constraint"], "filter": {"consolidatedPolicy.rules.enforce=true"}}, "")
	gc := decode[asset.AnalyzeOrgPolicyGovernedContainersResponse](t, code, b)
	var names []string
	for _, x := range gc.GovernedContainers {
		names = append(names, x.FullResourceName)
	}
	wantProj := "//cloudresourcemanager.googleapis.com/" + projectNumberName("an-proj")
	if len(names) != 2 || names[0] != folderFull || names[1] != wantProj {
		t.Errorf("enforced containers = %v", names)
	}

	// Governed assets: the service accounts under the folder.
	code, b = f.call(t, http.MethodGet, "/v1/"+org+":analyzeOrgPolicyGovernedAssets",
		url.Values{"constraint": c["constraint"], "filter": {`governedResource.folders="` + f.folder + `"`}}, "")
	ga := decode[asset.AnalyzeOrgPolicyGovernedAssetsResponse](t, code, b)
	if len(ga.GovernedAssets) != 1 || ga.GovernedAssets[0].GovernedResource.AssetType != "iam.googleapis.com/ServiceAccount" ||
		!ga.GovernedAssets[0].ConsolidatedPolicy.Rules[0].Enforce {
		t.Errorf("governed assets = %s", b)
	}

	for q, want := range map[string]string{
		"constraint=constraints/iam.disableServiceAccountKeyCreation&filter=project=x": "not a field",
		"": "constraint is required", "constraint=constraints/no.such": "not a constraint"} {
		v, _ := url.ParseQuery(q)
		if code, b := f.call(t, http.MethodGet, "/v1/"+org+":analyzeOrgPolicies", v, ""); code != http.StatusBadRequest || !strings.Contains(string(b), want) {
			t.Errorf("%q = %d %s", q, code, b)
		}
	}
	if code, b := f.call(t, http.MethodGet, "/v1/projects/an-proj:analyzeOrgPolicies", c, ""); code != http.StatusBadRequest || !strings.Contains(string(b), "organization") {
		t.Errorf("project scope = %d %s", code, b)
	}
	if code, b := f.call(t, http.MethodGet, "/v1/"+org+":analyzeOrgPolicyGovernedAssets",
		url.Values{"constraint": {"constraints/run.allowedIngress"}}, ""); code != http.StatusBadRequest || !strings.Contains(string(b), "not supported") {
		t.Errorf("unsupported governed assets = %d %s", code, b)
	}
}

// TestCloudAssetPermissionsEnforced (#2366): with enforcement on, each
// method needs its cloudasset.* permission on the parent.
func TestCloudAssetPermissionsEnforced(t *testing.T) {
	f, h := newInventoryFixture(t)
	if _, err := f.reg.SetIAMPolicy("projects/an-other", &iampb.SetIamPolicyRequest{Resource: "projects/an-other", Policy: &iampb.Policy{Version: 3,
		Bindings: []*iampb.Binding{{Role: "roles/cloudasset.viewer", Members: []string{"user:ann@cloudburrow.local"}}}}}); err != nil {
		t.Fatal(err)
	}
	h.e.On = func() bool { return true }
	h.e.CallerOf = func(b string) iameval.Caller { return iameval.Caller{Email: b} }
	call := func(who, method, path string, q url.Values, body string) int {
		u := path
		if q != nil {
			u += "?" + q.Encode()
		}
		r := httptest.NewRequest(method, u, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+who)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if c := call("ann@cloudburrow.local", http.MethodGet, "/v1/projects/an-other/assets", nil, ""); c != http.StatusOK {
		t.Errorf("viewer lists = %d", c)
	}
	if c := call("bob@cloudburrow.local", http.MethodGet, "/v1/projects/an-other/assets", nil, ""); c != http.StatusForbidden {
		t.Errorf("bob lists = %d", c)
	}
	if c := call("ann@cloudburrow.local", http.MethodGet, "/v1/projects/an-proj:searchAllResources", nil, ""); c != http.StatusForbidden {
		t.Errorf("viewer elsewhere = %d", c)
	}
	// The viewer cannot create feeds (cloudasset.feeds.create is the owner's).
	if c := call("ann@cloudburrow.local", http.MethodPost, "/v1/projects/an-other/feeds", nil, `{"feedId":"f1","feed":{"assetTypes":[".*"],"feedOutputConfig":{"pubsubDestination":{"topic":"projects/an-other/topics/t"}}}}`); c != http.StatusForbidden {
		t.Errorf("viewer creates a feed = %d", c)
	}
	for _, tc := range []struct {
		method, path, body, ct string
		want                   []string
	}{
		{"GET", "projects/p/assets", "", "IAM_POLICY", []string{"cloudasset.assets.listIamPolicy"}},
		{"POST", "projects/p:exportAssets", `{"contentType":"ORG_POLICY"}`, "", []string{"cloudasset.assets.exportOrgPolicy"}},
		{"POST", "projects/p:queryAssets", `{"statement":"SELECT * FROM IAM_POLICY"}`, "", []string{"cloudasset.assets.queryIamPolicy"}},
		{"GET", "organizations/1:analyzeOrgPolicyGovernedAssets", "", "", []string{"cloudasset.assets.analyzeOrgPolicy", "cloudasset.assets.searchAllIamPolicies", "cloudasset.assets.searchAllResources"}},
		{"PATCH", "projects/p/feeds/f", `{"feed":{"contentType":"IAM_POLICY"}}`, "", []string{"cloudasset.feeds.update", "cloudasset.assets.exportIamPolicy"}},
		{"DELETE", "projects/p/savedQueries/q", "", "", []string{"cloudasset.savedqueries.delete"}},
		{"GET", "projects/p:analyzeMove", "", "", []string{"cloudasset.assets.analyzeMove"}},
	} {
		u := "/v1/" + tc.path
		if tc.ct != "" {
			u += "?contentType=" + tc.ct
		}
		r := httptest.NewRequest(tc.method, u, nil)
		perms, _ := assetPermissions(r, tc.path, []byte(tc.body))
		if strings.Join(perms, ",") != strings.Join(tc.want, ",") {
			t.Errorf("%s %s = %v, want %v", tc.method, tc.path, perms, tc.want)
		}
	}
}

// TestConsoleAssetAPICalls (#2366): the Asset Inventory page's Assets,
// Feeds, Export and Query tabs reach Cloud Asset through asset-api, which
// sends only Cloud Asset's own paths.
func TestConsoleAssetAPICalls(t *testing.T) {
	f, h := newInventoryFixture(t)
	p := projectIAMProvider{registry: f.reg, iam: h.e, assetOut: h.out}
	ctx := context.Background()
	out, err := p.StudioCall(ctx, "an-proj", "asset-api", json.RawMessage(`{"method":"GET","path":"projects/an-proj/assets",
		"query":{"assetTypes":["iam.googleapis.com/ServiceAccount"],"contentType":["RESOURCE"]}}`))
	if b, _ := json.Marshal(out); err != nil || !strings.Contains(string(b), "robot-one@") {
		t.Errorf("assets = %s, %v", b, err)
	}
	out, err = p.StudioCall(ctx, "an-proj", "asset-api", json.RawMessage(`{"method":"GET","path":"projects/an-proj/feeds"}`))
	if err != nil {
		t.Errorf("feeds = %v, %v", out, err)
	}
	if _, err := p.StudioCall(ctx, "an-proj", "asset-api", json.RawMessage(`{"method":"POST","path":"projects/an-proj:queryAssets",
		"body":{"statement":"DELETE FROM STANDARD_METADATA WHERE true"}}`)); err == nil || !strings.Contains(err.Error(), "must be a SELECT") {
		t.Errorf("a DELETE = %v", err)
	}
	for _, bad := range []string{`{"method":"GET","path":"projects/an-proj/serviceAccounts"}`, `{"method":"PUT","path":"projects/an-proj/feeds"}`,
		`{"method":"GET","path":"projects/an-proj/feeds/../../x"}`} {
		if _, err := p.StudioCall(ctx, "an-proj", "asset-api", json.RawMessage(bad)); err == nil {
			t.Errorf("%s was sent", bad)
		}
	}
}
