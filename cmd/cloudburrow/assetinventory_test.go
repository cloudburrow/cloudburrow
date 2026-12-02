package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	adminpb "cloud.google.com/go/iam/admin/apiv1/adminpb"
	asset "google.golang.org/api/cloudasset/v1"
	crmv1 "google.golang.org/api/cloudresourcemanager/v1"

	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
)

// inventoryFixture is the analysis fixture with an inventory fed by the
// sources that need no in-cluster service: IAM's, beside the hierarchy.
func newInventoryFixture(t *testing.T) (analysisFixture, iamAnalysis) {
	t.Helper()
	f := newAnalysisFixture(t)
	h := f.h.(iamAnalysis)
	h.out = &assetOutputs{}
	registerAssetSources(&h.out.inventory().reg, assetDeps{out: h.out, e: h.e, reg: h.reg})
	f.h = h
	return f, h
}

func decode[T any](t *testing.T, code int, b []byte) *T {
	t.Helper()
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, b)
	}
	out := new(T)
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	return out
}

func listAll(t *testing.T, f analysisFixture, parent string, q url.Values) []*asset.Asset {
	t.Helper()
	code, b := f.call(t, http.MethodGet, "/v1/"+parent+"/assets", q, "")
	return decode[asset.ListAssetsResponse](t, code, b).Assets
}

func TestInventoryListAssets(t *testing.T) {
	f, _ := newInventoryFixture(t)
	num := strings.TrimPrefix(projectNumberName("an-proj"), "projects/")
	for _, a := range listAll(t, f, "projects/an-proj", nil) {
		if a.Resource != nil || a.IamPolicy != nil {
			t.Errorf("no contentType: %s has content, as Google's has none", a.Name)
		}
	}
	all := listAll(t, f, "projects/an-proj", url.Values{"contentType": {"RESOURCE"}})
	byName := map[string]*asset.Asset{}
	for _, a := range all {
		byName[a.Name] = a
	}
	proj := byName["//cloudresourcemanager.googleapis.com/projects/"+num]
	if proj == nil || proj.AssetType != "cloudresourcemanager.googleapis.com/Project" {
		t.Fatalf("no project asset by number in %d assets", len(all))
	}
	if proj.Resource == nil || proj.Resource.DiscoveryName != "Project" || !strings.Contains(string(proj.Resource.Data), `"projectId":"an-proj"`) {
		t.Errorf("project resource = %+v", proj.Resource)
	}
	if got := proj.Ancestors; len(got) != 3 || got[0] != "projects/"+num || !strings.HasPrefix(got[1], "folders/") || got[2] != resourcemanager.OrganizationName {
		t.Errorf("ancestors = %v", got)
	}
	saName := "//iam.googleapis.com/projects/an-proj/serviceAccounts/" + f.sa
	sa := byName[saName]
	if sa == nil || sa.AssetType != "iam.googleapis.com/ServiceAccount" || sa.Resource.Parent != "//cloudresourcemanager.googleapis.com/projects/"+num {
		t.Fatalf("service account asset = %+v", sa)
	}

	// assetTypes filters, as an anchored regular expression.
	only := listAll(t, f, "projects/an-proj", url.Values{"assetTypes": {"iam.googleapis.com/.*"}})
	for _, a := range only {
		if !strings.HasPrefix(a.AssetType, "iam.googleapis.com/") {
			t.Errorf("assetTypes iam.* listed %s", a.AssetType)
		}
	}
	if len(only) == 0 {
		t.Error("assetTypes iam.* listed nothing")
	}

	// IAM_POLICY: only what has a policy, with its bindings.
	pols := listAll(t, f, "projects/an-proj", url.Values{"contentType": {"IAM_POLICY"}})
	found := false
	for _, a := range pols {
		if a.IamPolicy == nil {
			t.Errorf("%s listed without a policy", a.Name)
		}
		if a.Name == proj.Name {
			for _, b := range a.IamPolicy.Bindings {
				found = found || b.Role == "roles/viewer"
			}
		}
	}
	if !found {
		t.Error("the project's roles/viewer binding is not in IAM_POLICY")
	}

	// Paging.
	code, b := f.call(t, http.MethodGet, "/v1/projects/an-proj/assets", url.Values{"pageSize": {"1"}}, "")
	page := decode[asset.ListAssetsResponse](t, code, b)
	if len(page.Assets) != 1 || page.NextPageToken == "" {
		t.Fatalf("pageSize 1 = %d assets, token %q", len(page.Assets), page.NextPageToken)
	}
	code, b = f.call(t, http.MethodGet, "/v1/projects/an-proj/assets", url.Values{"pageSize": {"1"}, "pageToken": {page.NextPageToken}}, "")
	if next := decode[asset.ListAssetsResponse](t, code, b); len(next.Assets) != 1 || next.Assets[0].Name == page.Assets[0].Name {
		t.Errorf("second page = %+v", next.Assets)
	}

	// The organization sees every project and folder.
	org := listAll(t, f, resourcemanager.OrganizationName, url.Values{"assetTypes": {"cloudresourcemanager.googleapis.com/Folder"}})
	if len(org) != 1 || org[0].Name != "//cloudresourcemanager.googleapis.com/"+f.folder {
		t.Errorf("the organization's folders = %+v", org)
	}
}

func TestInventoryErrors(t *testing.T) {
	f, _ := newInventoryFixture(t)
	for _, c := range []struct {
		path string
		q    url.Values
		want int
	}{
		{"/v1/projects/an-proj/assets", url.Values{"pageSize": {"abc"}}, http.StatusBadRequest},
		{"/v1/projects/an-proj/assets", url.Values{"assetTypes": {"nothing\\.example\\.com/.*"}}, http.StatusBadRequest},
		{"/v1/projects/an-proj/assets", url.Values{"contentType": {"ACCESS_POLICY"}}, http.StatusBadRequest},
		{"/v1/" + resourcemanager.OrganizationName + "/assets", url.Values{"contentType": {"ACCESS_POLICY"}}, http.StatusNotImplemented},
		{"/v1/projects/an-proj/assets", url.Values{"contentType": {"OS_INVENTORY"}}, http.StatusNotImplemented},
		{"/v1/projects/an-proj/assets", url.Values{"readTime": {time.Now().Add(-40 * 24 * time.Hour).UTC().Format(time.RFC3339)}}, http.StatusBadRequest},
		{"/v1/projects/no-such/assets", nil, http.StatusForbidden},
		{"/v1/projects/an-proj:searchAllResources", url.Values{"query": {"name:a AND name:b OR name:c"}}, http.StatusBadRequest},
		{"/v1/projects/an-proj:searchAllResources", url.Values{"query": {"bogusField:x"}}, http.StatusBadRequest},
		{"/v1/projects/an-proj:searchAllResources", url.Values{"orderBy": {"bogus"}}, http.StatusBadRequest},
		{"/v1/projects/an-proj:searchAllIamPolicies", url.Values{"query": {"NOT policy:x"}}, http.StatusBadRequest},
		{"/v1/" + f.folder + ":batchGetAssetsHistory", url.Values{"assetNames": {"//x"}, "contentType": {"RESOURCE"}}, http.StatusBadRequest},
		// queryAssets is served since #2366: an empty request is refused.
		{"/v1/projects/an-proj:queryAssets", nil, http.StatusBadRequest},
	} {
		method := http.MethodGet
		if strings.HasSuffix(c.path, ":queryAssets") {
			method = http.MethodPost
		}
		if code, b := f.call(t, method, c.path, c.q, ""); code != c.want {
			t.Errorf("%s %v = %d %s, want %d", c.path, c.q, code, b, c.want)
		}
	}
	names := make([]string, 101)
	for i := range names {
		names[i] = "//iam.googleapis.com/projects/an-proj/serviceAccounts/x"
	}
	if code, b := f.call(t, http.MethodGet, "/v1/projects/an-proj:batchGetAssetsHistory",
		url.Values{"assetNames": names, "contentType": {"RESOURCE"}}, ""); code != http.StatusBadRequest {
		t.Errorf("101 names = %d %s", code, b)
	}
}

func TestInventorySearch(t *testing.T) {
	f, _ := newInventoryFixture(t)
	search := func(scope string, q url.Values) *asset.SearchAllResourcesResponse {
		t.Helper()
		code, b := f.call(t, http.MethodGet, "/v1/"+scope+":searchAllResources", q, "")
		return decode[asset.SearchAllResourcesResponse](t, code, b)
	}
	r := search("projects/an-proj", url.Values{"query": {"name:robot*"}})
	if len(r.Results) != 1 || r.Results[0].AssetType != "iam.googleapis.com/ServiceAccount" {
		t.Fatalf("name:robot* = %+v", r.Results)
	}
	if got := r.Results[0]; got.Project != projectNumberName("an-proj") || got.ParentAssetType != "cloudresourcemanager.googleapis.com/Project" {
		t.Errorf("result = %+v", got)
	}
	// Free text and a type filter, organization-wide, ordered.
	r = search(resourcemanager.OrganizationName, url.Values{"assetTypes": {"cloudresourcemanager.googleapis.com/Project"}, "orderBy": {"name DESC"}})
	if len(r.Results) < 2 || r.Results[0].Name < r.Results[1].Name {
		t.Errorf("projects by name DESC = %+v", r.Results)
	}
	if r = search("projects/an-proj", url.Values{"query": {"NOT state:ENABLED AND name:robot*"}}); len(r.Results) != 0 {
		t.Errorf("NOT excluded nothing: %+v", r.Results)
	}
	// readMask narrows what each result carries.
	r = search("projects/an-proj", url.Values{"query": {"name:robot*"}, "readMask": {"name"}})
	if len(r.Results) != 1 || r.Results[0].AssetType != "" || r.Results[0].Name == "" {
		t.Errorf("readMask name = %+v", r.Results)
	}

	code, b := f.call(t, http.MethodGet, "/v1/projects/an-proj:searchAllIamPolicies", url.Values{"query": {"policy:carol"}}, "")
	p := decode[asset.SearchAllIamPoliciesResponse](t, code, b)
	if len(p.Results) != 1 || !strings.HasSuffix(p.Results[0].Resource, projectNumberName("an-proj")) {
		t.Fatalf("policy:carol = %+v", p.Results)
	}
	for _, bd := range p.Results[0].Policy.Bindings {
		if bd.Role != "roles/secretmanager.admin" {
			t.Errorf("policy:carol kept binding %s", bd.Role)
		}
	}
	// A permission resolves through the role.
	code, b = f.call(t, http.MethodGet, "/v1/"+resourcemanager.OrganizationName+":searchAllIamPolicies",
		url.Values{"query": {"policy.role.permissions:secretmanager.versions.access"}}, "")
	p = decode[asset.SearchAllIamPoliciesResponse](t, code, b)
	if len(p.Results) == 0 || p.Results[0].Explanation == nil {
		t.Fatalf("permission search = %+v", p.Results)
	}
}

func TestInventoryHistory(t *testing.T) {
	f, _ := newInventoryFixture(t)
	sa, err := f.reg.CreateServiceAccount(&adminpb.CreateServiceAccountRequest{Name: "projects/an-proj", AccountId: "fleeting"})
	if err != nil {
		t.Fatal(err)
	}
	name := "//iam.googleapis.com/projects/an-proj/serviceAccounts/" + sa.GetEmail()
	start := time.Now().UTC()
	listAll(t, f, "projects/an-proj", nil) // a snapshot sees it
	if err := f.reg.DeleteServiceAccount("projects/an-proj/serviceAccounts/" + sa.GetEmail()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	listAll(t, f, "projects/an-proj", nil) // and one sees it gone
	code, b := f.call(t, http.MethodGet, "/v1/projects/an-proj:batchGetAssetsHistory", url.Values{
		"assetNames": {name}, "contentType": {"RESOURCE"},
		"readTimeWindow.startTime": {start.Add(-time.Minute).Format(time.RFC3339Nano)}}, "")
	h := decode[asset.BatchGetAssetsHistoryResponse](t, code, b)
	if len(h.Assets) != 2 || h.Assets[0].Deleted || !h.Assets[1].Deleted {
		t.Fatalf("history = %s", b)
	}
	if h.Assets[0].Window.EndTime == "" || h.Assets[0].Window.EndTime != h.Assets[1].Window.StartTime {
		t.Errorf("windows = %+v then %+v", h.Assets[0].Window, h.Assets[1].Window)
	}
	// readTime before the deletion lists it; now does not.
	at := listAll(t, f, "projects/an-proj", url.Values{"readTime": {h.Assets[0].Window.StartTime}, "assetTypes": {"iam.googleapis.com/ServiceAccount"}})
	if !hasAsset(at, name) {
		t.Errorf("readTime %s does not list %s", h.Assets[0].Window.StartTime, name)
	}
	if hasAsset(listAll(t, f, "projects/an-proj", nil), name) {
		t.Errorf("%s still listed after deletion", name)
	}
	// An asset never seen is INVALID_ARGUMENT, as Google answers.
	if code, b := f.call(t, http.MethodGet, "/v1/projects/an-proj:batchGetAssetsHistory", url.Values{
		"assetNames": {"//iam.googleapis.com/projects/an-proj/serviceAccounts/never@x"}, "contentType": {"RESOURCE"}}, ""); code != http.StatusBadRequest {
		t.Errorf("unknown asset = %d %s", code, b)
	}
}

func hasAsset(as []*asset.Asset, name string) bool {
	for _, a := range as {
		if a.Name == name {
			return true
		}
	}
	return false
}

func TestInventoryFeeds(t *testing.T) {
	f, h := newInventoryFixture(t)
	var mu sync.Mutex
	var sent []string
	h.out.inventory().feeds.send = func(topic string, data []byte) error {
		mu.Lock()
		defer mu.Unlock()
		if topic != "projects/an-proj/topics/changes" {
			t.Errorf("published to %s", topic)
		}
		sent = append(sent, string(data))
		return nil
	}
	body := `{"feedId":"sa-feed","feed":{"assetTypes":["iam.googleapis.com/ServiceAccount"],"contentType":"RESOURCE",
		"feedOutputConfig":{"pubsubDestination":{"topic":"projects/an-proj/topics/changes"}},
		"condition":{"expression":"!temporal_asset.deleted"}}}`
	code, b := f.call(t, http.MethodPost, "/v1/projects/an-proj/feeds", nil, body)
	feed := decode[asset.Feed](t, code, b)
	if feed.Name != projectNumberName("an-proj")+"/feeds/sa-feed" {
		t.Errorf("feed name = %s", feed.Name)
	}
	if code, _ := f.call(t, http.MethodPost, "/v1/projects/an-proj/feeds", nil, body); code != http.StatusConflict {
		t.Errorf("a second create = %d, want 409", code)
	}
	for _, bad := range []string{
		`{"feedId":"x","feed":{"feedOutputConfig":{"pubsubDestination":{"topic":"projects/p/topics/t"}}}}`,
		`{"feedId":"x","feed":{"assetTypes":["iam.googleapis.com/ServiceAccount"]}}`,
		`{"feedId":"x","feed":{"assetTypes":["iam.googleapis.com/ServiceAccount"],"feedOutputConfig":{"pubsubDestination":{"topic":"projects/p/topics/t"}},"condition":{"expression":"temporal_asset.nope"}}}`,
	} {
		if code, b := f.call(t, http.MethodPost, "/v1/projects/an-proj/feeds", nil, bad); code != http.StatusBadRequest {
			t.Errorf("%s = %d %s", bad, code, b)
		}
	}
	mu.Lock()
	if len(sent) != 1 || strings.HasPrefix(sent[0], "{") {
		t.Errorf("the first message is not the welcome text: %q", sent)
	}
	sent = nil
	mu.Unlock()

	// A new account is published as TemporalAsset JSON; its deletion is
	// filtered out by the condition.
	sa, err := f.reg.CreateServiceAccount(&adminpb.CreateServiceAccountRequest{Name: "projects/an-proj", AccountId: "watched"})
	if err != nil {
		t.Fatal(err)
	}
	h.pollFeeds(context.Background())
	_ = f.reg.DeleteServiceAccount("projects/an-proj/serviceAccounts/" + sa.GetEmail())
	time.Sleep(10 * time.Millisecond)
	h.pollFeeds(context.Background())
	mu.Lock()
	if len(sent) != 1 {
		t.Fatalf("published %d messages, want 1: %q", len(sent), sent)
	}
	var ta asset.TemporalAsset
	if err := json.Unmarshal([]byte(sent[0]), &ta); err != nil || ta.Asset == nil || !strings.HasSuffix(ta.Asset.Name, sa.GetEmail()) || ta.PriorAssetState != "DOES_NOT_EXIST" {
		t.Errorf("message = %s (%v)", sent[0], err)
	}
	mu.Unlock()

	// get, list, patch, delete.
	code, b = f.call(t, http.MethodGet, "/v1/"+feed.Name, nil, "")
	decode[asset.Feed](t, code, b)
	code, b = f.call(t, http.MethodGet, "/v1/projects/an-proj/feeds", nil, "")
	if l := decode[asset.ListFeedsResponse](t, code, b); len(l.Feeds) != 1 {
		t.Errorf("feeds = %+v", l.Feeds)
	}
	if code, b := f.call(t, http.MethodPatch, "/v1/"+feed.Name, nil, `{"feed":{"contentType":"IAM_POLICY"}}`); code != http.StatusBadRequest {
		t.Errorf("patch without updateMask = %d %s", code, b)
	}
	code, b = f.call(t, http.MethodPatch, "/v1/"+feed.Name, nil, `{"feed":{"name":"`+feed.Name+`","contentType":"IAM_POLICY"},"updateMask":"contentType"}`)
	if got := decode[asset.Feed](t, code, b); got.ContentType != "IAM_POLICY" || len(got.AssetTypes) != 1 {
		t.Errorf("patched = %+v", got)
	}
	if code, b := f.call(t, http.MethodDelete, "/v1/"+feed.Name, nil, ""); code != http.StatusOK {
		t.Errorf("delete = %d %s", code, b)
	}
	if code, _ := f.call(t, http.MethodGet, "/v1/"+feed.Name, nil, ""); code != http.StatusNotFound {
		t.Errorf("get after delete = %d", code)
	}
}

func TestExportValidation(t *testing.T) {
	f, _ := newInventoryFixture(t)
	for _, body := range []string{
		`{}`,
		`{"outputConfig":{"gcsDestination":{"uri":"not-a-uri"}}}`,
		`{"outputConfig":{"gcsDestination":{"uri":"gs://b/o"}}}`, // Cloud Storage is not served by the fixture
		`{"outputConfig":{"bigqueryDestination":{"dataset":"datasets/x","table":"t"}}}`,
		`{"contentType":"ACCESS_POLICY","outputConfig":{"gcsDestination":{"uri":"gs://b/o"}}}`,
	} {
		if code, b := f.call(t, http.MethodPost, "/v1/projects/an-proj:exportAssets", nil, body); code != http.StatusBadRequest {
			t.Errorf("%s = %d %s", body, code, b)
		}
	}
	if got := assetTypeTable("t", "compute.googleapis.com/Instance"); got != "t_compute_googleapis_com_Instance" {
		t.Errorf("table = %s", got)
	}
}

func TestInventorySnakeCaseQueryAndProviderFeedShape(t *testing.T) {
	f, h := newInventoryFixture(t)
	h.out.inventory().feeds.send = func(string, []byte) error { return nil }
	code, b := f.call(t, http.MethodGet, "/v1/projects/an-proj:searchAllResources",
		url.Values{"asset_types": {"iam.googleapis.com/ServiceAccount"}, "page_size": {"1"}}, "")
	if r := decode[asset.SearchAllResourcesResponse](t, code, b); len(r.Results) != 1 || r.Results[0].AssetType != "iam.googleapis.com/ServiceAccount" {
		t.Errorf("asset_types = %s", b)
	}
	// hashicorp/google's shape: ?feedId= and ?updateMask=, the feed alone in the body.
	code, b = f.call(t, http.MethodPost, "/v1/projects/an-proj/feeds", url.Values{"feedId": {"tf"}},
		`{"feed":{"assetTypes":["iam.googleapis.com/Role"],"feedOutputConfig":{"pubsubDestination":{"topic":"projects/an-proj/topics/t"}}}}`)
	feed := decode[asset.Feed](t, code, b)
	code, b = f.call(t, http.MethodPatch, "/v1/"+feed.Name, url.Values{"updateMask": {"contentType,assetTypes"}},
		`{"feed":{"contentType":"IAM_POLICY","assetTypes":["iam.googleapis.com/ServiceAccount"]}}`)
	if got := decode[asset.Feed](t, code, b); got.ContentType != "IAM_POLICY" || got.AssetTypes[0] != "iam.googleapis.com/ServiceAccount" {
		t.Errorf("patched = %s", b)
	}
}

func TestFeedUpdateMaskSnakeCase(t *testing.T) {
	f, h := newInventoryFixture(t)
	h.out.inventory().feeds.send = func(string, []byte) error { return nil }
	code, b := f.call(t, http.MethodPost, "/v1/projects/an-proj/feeds", nil,
		`{"feedId":"g","feed":{"assetTypes":["iam.googleapis.com/Role"],"feedOutputConfig":{"pubsubDestination":{"topic":"projects/an-proj/topics/t"}}}}`)
	feed := decode[asset.Feed](t, code, b)
	// gcloud's shape: the mask in the body, its paths snake_case.
	code, b = f.call(t, http.MethodPatch, "/v1/"+feed.Name, nil,
		`{"feed":{"assetTypes":["iam.googleapis.com/Role","iam.googleapis.com/ServiceAccount"]},"updateMask":"asset_types"}`)
	if got := decode[asset.Feed](t, code, b); len(got.AssetTypes) != 2 {
		t.Errorf("patched = %s", b)
	}
}

// TestConsoleAssetInventoryCalls: the Asset Inventory page's calls reach
// Cloud Asset through the IAM page's provider, as the page sends them.
func TestConsoleAssetInventoryCalls(t *testing.T) {
	f, h := newInventoryFixture(t)
	p := projectIAMProvider{registry: f.reg, iam: h.e, assetOut: h.out}
	ctx := context.Background()
	out, err := p.StudioCall(ctx, "an-proj", "asset-search", json.RawMessage(`{"query":"name:robot*"}`))
	if err != nil {
		t.Fatalf("asset-search: %v", err)
	}
	b, _ := json.Marshal(out)
	if !strings.Contains(string(b), "robot-one@") {
		t.Errorf("asset-search = %s", b)
	}
	out, err = p.StudioCall(ctx, "an-proj", "asset-iam-search", json.RawMessage(`{"query":"policy:carol"}`))
	if b, _ = json.Marshal(out); err != nil || !strings.Contains(string(b), "roles/secretmanager.admin") {
		t.Errorf("asset-iam-search = %s, %v", b, err)
	}
	name := "//iam.googleapis.com/projects/an-proj/serviceAccounts/" + f.sa
	out, err = p.StudioCall(ctx, "an-proj", "asset-history", json.RawMessage(`{"name":"`+name+`"}`))
	if b, _ = json.Marshal(out); err != nil || !strings.Contains(string(b), `"window"`) {
		t.Errorf("asset-history = %s, %v", b, err)
	}
	if _, err := p.StudioCall(ctx, "an-proj", "asset-search", json.RawMessage(`{"query":"name:a AND name:b OR name:c"}`)); err == nil {
		t.Error("a malformed query was not refused")
	}
}

// TestCloudAssetUnservedAre501: the content types of products
// CloudBurrow does not serve (Access Context Manager's ACCESS_POLICY, VM
// Manager's OS_INVENTORY) are 501 NOT_IMPLEMENTED with why, wherever a
// method takes them; every method is served since #2366.
func TestCloudAssetUnservedAre501(t *testing.T) {
	f, _ := newInventoryFixture(t)
	org := resourcemanager.OrganizationName
	for _, c := range []struct{ method, path, body string }{
		{http.MethodGet, "/v1/" + org + "/assets?contentType=ACCESS_POLICY", ""},
		{http.MethodGet, "/v1/projects/an-proj/assets?contentType=OS_INVENTORY", ""},
		{http.MethodPost, "/v1/projects/an-proj:exportAssets", `{"contentType":"OS_INVENTORY","outputConfig":{"gcsDestination":{"uri":"gs://b/o"}}}`},
		{http.MethodPost, "/v1/projects/an-proj:queryAssets", `{"statement":"SELECT name FROM OS_INVENTORY"}`},
		{http.MethodPost, "/v1/" + org + ":queryAssets", `{"statement":"SELECT name FROM ACCESS_POLICY"}`},
	} {
		path, q, _ := strings.Cut(c.path, "?")
		v, _ := url.ParseQuery(q)
		if code, b := f.call(t, c.method, path, v, c.body); code != http.StatusNotImplemented || !strings.Contains(string(b), "not served") {
			t.Errorf("%s %s = %d %s, want 501", c.method, c.path, code, b)
		}
	}
}

// TestInventoryOrgPolicy: ORG_POLICY content is the organization policies
// set on a project, folder or organization, and a container with none
// has no ORG_POLICY asset.
func TestInventoryOrgPolicy(t *testing.T) {
	f, _ := newInventoryFixture(t)
	if _, err := f.reg.SetOrgPolicy("projects/an-proj", &crmv1.OrgPolicy{Constraint: "constraints/compute.disableSerialPortAccess",
		BooleanPolicy: &crmv1.BooleanPolicy{Enforced: true}}); err != nil {
		t.Fatal(err)
	}
	got := listAll(t, f, "projects/an-proj", url.Values{"contentType": {"ORG_POLICY"}})
	if len(got) != 1 || got[0].AssetType != "cloudresourcemanager.googleapis.com/Project" || len(got[0].OrgPolicy) != 1 ||
		got[0].OrgPolicy[0].Constraint != "constraints/compute.disableSerialPortAccess" || got[0].OrgPolicy[0].BooleanPolicy == nil || !got[0].OrgPolicy[0].BooleanPolicy.Enforced {
		t.Fatalf("ORG_POLICY = %+v", got)
	}
	if got := listAll(t, f, "projects/an-other", url.Values{"contentType": {"ORG_POLICY"}}); len(got) != 0 {
		t.Errorf("a project with no policy has ORG_POLICY assets: %+v", got)
	}
}
