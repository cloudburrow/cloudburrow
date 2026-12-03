package main

import (
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/asset/apiv1/assetpb"
	rmpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	asset "google.golang.org/api/cloudasset/v1"
	"google.golang.org/genproto/googleapis/type/expr"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/cloudburrow/cloudburrow/internal/assetinv"
	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
	"github.com/cloudburrow/cloudburrow/internal/store"
)

// The resource search's tag fields (#2361): tags and tagKeys/tagValues/
// tagValueIds are a resource's own bindings, effectiveTags its own and
// inherited ones by attached resource, and the query's tag fields match
// them.
func TestSearchTags2361(t *testing.T) {
	f, _ := newInventoryFixture(t)
	env, err := f.reg.CreateTagKey(&rmpb.TagKey{Parent: resourcemanager.OrganizationName, ShortName: "env"}, false)
	if err != nil {
		t.Fatal(err)
	}
	prod, err := f.reg.CreateTagValue(&rmpb.TagValue{Parent: env.GetName(), ShortName: "prod"}, false)
	if err != nil {
		t.Fatal(err)
	}
	team, err := f.reg.CreateTagKey(&rmpb.TagKey{Parent: "projects/an-proj", ShortName: "team"}, false)
	if err != nil {
		t.Fatal(err)
	}
	core, err := f.reg.CreateTagValue(&rmpb.TagValue{Parent: team.GetName(), ShortName: "core"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.reg.CreateTagBinding(&rmpb.TagBinding{Parent: resourcemanager.CRMPrefix + f.folder, TagValue: prod.GetName()}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reg.CreateTagBinding(&rmpb.TagBinding{Parent: resourcemanager.CRMPrefix + "projects/an-proj", TagValue: core.GetName()}, false); err != nil {
		t.Fatal(err)
	}
	search := func(q url.Values) []*asset.ResourceSearchResult {
		t.Helper()
		code, b := f.call(t, http.MethodGet, "/v1/"+resourcemanager.OrganizationName+":searchAllResources", q, "")
		return decode[asset.SearchAllResourcesResponse](t, code, b).Results
	}
	names := func(rs []*asset.ResourceSearchResult) []string {
		var out []string
		for _, r := range rs {
			out = append(out, r.AssetType)
		}
		slices.Sort(out)
		return out
	}
	// Directly attached: only the folder carries env.
	if got := names(search(url.Values{"query": {"tagKeys:env"}})); !slices.Equal(got, []string{"cloudresourcemanager.googleapis.com/Folder"}) {
		t.Errorf("tagKeys:env = %v", got)
	}
	if got := search(url.Values{"query": {"tagValueIds=" + prod.GetName()}}); len(got) != 1 {
		t.Errorf("tagValueIds=%s = %v", prod.GetName(), names(got))
	}
	// Inherited: the project and its service account carry env/prod from
	// the folder, and team/core from the project.
	got := search(url.Values{"query": {"effectiveTagValues:prod effectiveTagKeys:team"}, "readMask": {"name,assetType,tags,effectiveTags"}})
	want := []string{"cloudresourcemanager.googleapis.com/Project", "iam.googleapis.com/ServiceAccount"}
	if !slices.Equal(names(got), want) {
		t.Fatalf("effectiveTagValues:prod effectiveTagKeys:team = %v, want %v", names(got), want)
	}
	for _, r := range got {
		if r.AssetType != "cloudresourcemanager.googleapis.com/Project" {
			if len(r.Tags) != 0 {
				t.Errorf("%s has direct tags %+v", r.Name, r.Tags)
			}
			continue
		}
		if len(r.Tags) != 1 || !strings.HasSuffix(r.Tags[0].TagValue, "/team/core") || r.Tags[0].TagValueId != core.GetName() {
			t.Errorf("project tags = %+v", r.Tags)
		}
		if len(r.EffectiveTags) != 2 || r.EffectiveTags[1].AttachedResource != resourcemanager.CRMPrefix+f.folder ||
			r.EffectiveTags[1].EffectiveTags[0].TagKeyId != env.GetName() {
			t.Errorf("project effectiveTags = %+v", r.EffectiveTags)
		}
	}
	// The default read mask includes tags; tagKeys is asked for by name.
	if got := search(url.Values{"query": {"tagKeys:team"}}); len(got) != 1 || len(got[0].Tags) != 1 || len(got[0].TagKeys) != 0 {
		t.Errorf("tagKeys:team default mask = %+v", got)
	}
}

// A search page token holds only with the parameters it was returned
// for; the page size may change.
func TestSearchPageTokenBound2361(t *testing.T) {
	f, _ := newInventoryFixture(t)
	scope := "/v1/" + resourcemanager.OrganizationName + ":searchAllResources"
	q := url.Values{"assetTypes": {"cloudresourcemanager.googleapis.com/Project"}, "pageSize": {"1"}}
	code, b := f.call(t, http.MethodGet, scope, q, "")
	first := decode[asset.SearchAllResourcesResponse](t, code, b)
	if first.NextPageToken == "" {
		t.Fatal("no next page")
	}
	q.Set("pageToken", first.NextPageToken)
	q.Set("pageSize", "2")
	code, b = f.call(t, http.MethodGet, scope, q, "")
	next := decode[asset.SearchAllResourcesResponse](t, code, b)
	if len(next.Results) == 0 || next.Results[0].Name == first.Results[0].Name {
		t.Errorf("second page = %+v", next.Results)
	}
	q.Set("query", "name:an")
	if code, b := f.call(t, http.MethodGet, scope, q, ""); code != http.StatusBadRequest {
		t.Errorf("a token with another query = %d %s", code, b)
	}
	iam := "/v1/" + resourcemanager.OrganizationName + ":searchAllIamPolicies"
	code, b = f.call(t, http.MethodGet, iam, url.Values{"pageSize": {"1"}}, "")
	p := decode[asset.SearchAllIamPoliciesResponse](t, code, b)
	if p.NextPageToken == "" {
		t.Fatal("no next IAM page")
	}
	if code, b := f.call(t, http.MethodGet, iam, url.Values{"pageToken": {p.NextPageToken}, "orderBy": {"resource"}}, ""); code != http.StatusBadRequest {
		t.Errorf("an IAM token with another orderBy = %d %s", code, b)
	}
	if code, b := f.call(t, http.MethodGet, scope, url.Values{"pageToken": {p.NextPageToken}}, ""); code != http.StatusBadRequest {
		t.Errorf("an IAM token on the resource search = %d %s", code, b)
	}
}

// relationship_types against asset types, by Google's catalog, in
// ListAssets, ExportAssets and feeds; a feed condition's 3,000 characters.
func TestRelationshipTypeRules2361(t *testing.T) {
	f, _ := newInventoryFixture(t)
	list := "/v1/projects/an-proj/assets"
	for _, c := range []struct {
		types, rels []string
		want        int
	}{
		{[]string{"iam.googleapis.com/ServiceAccount"}, nil, http.StatusBadRequest},
		{[]string{"compute.googleapis.com/Instance"}, []string{"NO_SUCH_TYPE"}, http.StatusBadRequest},
		{[]string{"compute.googleapis.com/Instance"}, []string{"PUBSUB_TOPIC_TO_SUBSCRIPTION"}, http.StatusBadRequest},
		{[]string{"pubsub.googleapis.com/Topic", "pubsub.googleapis.com/Subscription"}, []string{"PUBSUB_TOPIC_TO_SUBSCRIPTION"}, http.StatusBadRequest},
		{[]string{"pubsub.googleapis.com.*"}, []string{"PUBSUB_TOPIC_TO_SUBSCRIPTION"}, http.StatusOK},
		{[]string{"compute.googleapis.com/Instance"}, []string{"INSTANCE_TO_INSTANCEGROUP", "COMPUTE_INSTANCE_USE_DISK"}, http.StatusOK},
		{[]string{"compute.googleapis.com/Instance"}, nil, http.StatusOK},
		{nil, nil, http.StatusOK},
	} {
		q := url.Values{"contentType": {"RELATIONSHIP"}, "assetTypes": c.types, "relationshipTypes": c.rels}
		if code, b := f.call(t, http.MethodGet, list, q, ""); code != c.want {
			t.Errorf("list %v %v = %d %s, want %d", c.types, c.rels, code, b, c.want)
		}
	}
	feed := func(id, extra string) string {
		return `{"feedId":"` + id + `","feed":{"feedOutputConfig":{"pubsubDestination":{"topic":"projects/an-proj/topics/t"}},` + extra + `}}`
	}
	for _, c := range []struct {
		body string
		want int
	}{
		{feed("r1", `"assetTypes":["iam.googleapis.com/ServiceAccount"],"contentType":"RELATIONSHIP"`), http.StatusBadRequest},
		{feed("r2", `"assetTypes":["compute.googleapis.com/Disk"],"contentType":"RELATIONSHIP","relationshipTypes":["COMPUTE_INSTANCE_USE_DISK"]`), http.StatusBadRequest},
		{feed("r3", `"assetTypes":["compute.googleapis.com/Disk"],"contentType":"RELATIONSHIP","relationshipTypes":["COMPUTE_DISK_BOOTED_FROM_IMAGE"]`), http.StatusOK},
		{feed("c1", `"assetTypes":["iam.googleapis.com/ServiceAccount"],"condition":{"expression":"`+strings.Repeat(" ", 2990)+`temporal_asset.deleted"}`), http.StatusBadRequest},
		{feed("c2", `"assetTypes":["iam.googleapis.com/ServiceAccount"],"condition":{"expression":"`+strings.Repeat(" ", 2970)+`temporal_asset.deleted"}`), http.StatusOK},
	} {
		if code, b := f.call(t, http.MethodPost, "/v1/projects/an-proj/feeds", nil, c.body); code != c.want {
			t.Errorf("feed %.120s = %d %s, want %d", c.body, code, b, c.want)
		}
	}
	exp := `{"outputConfig":{"gcsDestination":{"uri":"gs://b/o"}},"contentType":"RELATIONSHIP","assetTypes":["storage.googleapis.com/Bucket"],"relationshipTypes":["COMPUTE_BACKEND_BUCKET_TO_STORAGE_BUCKET"]}`
	if code, b := f.call(t, http.MethodPost, "/v1/projects/an-proj:exportAssets", nil, exp); code != http.StatusBadRequest {
		t.Errorf("export of a relationship another type starts = %d %s", code, b)
	}
}

func TestRelateCompute2361(t *testing.T) {
	const p = "//compute.googleapis.com/projects/p/"
	const g = "https://www.googleapis.com/compute/v1/projects/p/"
	res := func(kind, rel string, d map[string]any) assetinv.Resource {
		return assetinv.Resource{Name: p + rel, AssetType: "compute.googleapis.com/" + kind, Data: d}
	}
	rs := []assetinv.Resource{
		res("Instance", "zones/z/instances/vm-1", map[string]any{"metadata": map[string]any{"items": []any{
			map[string]any{"key": "created-by", "value": "projects/p/zones/z/instanceGroupManagers/mig"}}}}),
		res("Instance", "zones/z/instances/vm-2", nil),
		res("InstanceGroupManager", "zones/z/instanceGroupManagers/mig", map[string]any{"instanceGroup": g + "zones/z/instanceGroups/mig"}),
		res("InstanceGroup", "zones/z/instanceGroups/mig", nil),
		res("InstanceGroup", "zones/z/instanceGroups/plain", nil),
		res("TargetPool", "regions/r/targetPools/tp", map[string]any{"instances": []any{g + "zones/z/instances/vm-2"}}),
		res("ForwardingRule", "regions/r/forwardingRules/fr", map[string]any{"target": g + "regions/r/targetPools/tp"}),
		res("GlobalForwardingRule", "global/forwardingRules/gfr", map[string]any{"target": g + "global/targetHttpProxies/hp"}),
		res("TargetHttpProxy", "global/targetHttpProxies/hp", map[string]any{"urlMap": g + "global/urlMaps/um"}),
		res("UrlMap", "global/urlMaps/um", map[string]any{"defaultService": g + "global/backendServices/bs",
			"pathMatchers": []any{map[string]any{"pathRules": []any{map[string]any{"service": g + "global/backendBuckets/bb"}}}}}),
		res("BackendService", "global/backendServices/bs", map[string]any{"backends": []any{map[string]any{"group": g + "zones/z/instanceGroups/mig"}}}),
		res("BackendBucket", "global/backendBuckets/bb", map[string]any{"bucketName": "static"}),
		res("Disk", "zones/z/disks/d", map[string]any{"sourceImage": g + "global/images/img"}),
		res("Image", "global/images/img", nil),
	}
	relateCompute(rs, map[string][]string{p + "zones/z/instanceGroups/plain": {"projects/p/zones/z/instances/vm-2"}})
	get := func(rel, typ string) []string {
		for _, r := range rs {
			if r.Name == p+rel {
				var out []string
				for _, x := range r.Related[typ] {
					out = append(out, strings.TrimPrefix(x.Name, p))
				}
				return out
			}
		}
		t.Fatalf("no %s", rel)
		return nil
	}
	for _, c := range []struct {
		rel, typ string
		want     []string
	}{
		{"zones/z/instances/vm-1", "INSTANCE_TO_INSTANCEGROUPMANAGER", []string{"zones/z/instanceGroupManagers/mig"}},
		{"zones/z/instances/vm-1", "INSTANCE_TO_INSTANCEGROUP", []string{"zones/z/instanceGroups/mig"}},
		{"zones/z/instanceGroupManagers/mig", "COMPUTE_INSTANCE_GROUP_MANAGER_TO_INSTANCE", []string{"zones/z/instances/vm-1"}},
		{"zones/z/instanceGroupManagers/mig", "COMPUTE_INSTANCE_GROUP_MANAGER_TO_INSTANCE_GROUP", []string{"zones/z/instanceGroups/mig"}},
		{"zones/z/instanceGroups/mig", "INSTANCEGROUP_TO_INSTANCEGROUPMANAGER", []string{"zones/z/instanceGroupManagers/mig"}},
		{"zones/z/instanceGroups/plain", "COMPUTE_INSTANCE_GROUP_TO_INSTANCE", []string{"zones/z/instances/vm-2"}},
		{"zones/z/instances/vm-2", "INSTANCE_TO_INSTANCEGROUP", []string{"zones/z/instanceGroups/plain"}},
		{"zones/z/instances/vm-2", "COMPUTE_INSTANCE_IS_IN_TARGET_POOL", []string{"regions/r/targetPools/tp"}},
		{"regions/r/targetPools/tp", "COMPUTE_TARGET_POOL_TO_FORWARDING_RULE", []string{"regions/r/forwardingRules/fr"}},
		{"global/forwardingRules/gfr", "COMPUTE_FORWARDING_RULE_TO_TARGET_HTTP_PROXY", []string{"global/targetHttpProxies/hp"}},
		{"global/urlMaps/um", "COMPUTE_URLMAP_TO_TARGET_HTTP_PROXY", []string{"global/targetHttpProxies/hp"}},
		{"global/urlMaps/um", "COMPUTE_URLMAP_TO_BACKEND_BUCKET", []string{"global/backendBuckets/bb"}},
		{"global/backendServices/bs", "COMPUTE_BACKEND_SERVICE_TO_URLMAP", []string{"global/urlMaps/um"}},
		{"zones/z/instanceGroups/mig", "COMPUTE_INSTANCE_GROUP_TO_BACKEND_SERVICE", []string{"global/backendServices/bs"}},
		{"global/images/img", "COMPUTE_IMAGE_BOOT_DISK", []string{"zones/z/disks/d"}},
	} {
		if got := get(c.rel, c.typ); !slices.Equal(got, c.want) {
			t.Errorf("%s %s = %v, want %v", c.rel, c.typ, got, c.want)
		}
	}
	for _, r := range rs {
		if r.Name == p+"global/backendBuckets/bb" {
			if x := r.Related["COMPUTE_BACKEND_BUCKET_TO_STORAGE_BUCKET"]; len(x) != 1 || x[0].Name != "//storage.googleapis.com/static" {
				t.Errorf("backend bucket to bucket = %+v", x)
			}
		}
		// Only the search's relationship types reach a search result.
		sr := r.SearchResult()
		for k := range sr.GetRelationships() {
			if !assetinv.Relationships[k].Search {
				t.Errorf("%s search result carries %s", r.Name, k)
			}
		}
	}
	vm2 := rs[1].SearchResult().GetRelationships()
	if len(vm2) != 2 || vm2["COMPUTE_INSTANCE_IS_IN_TARGET_POOL"] == nil || vm2["INSTANCE_TO_INSTANCEGROUP"] == nil {
		t.Errorf("vm-2 search relationships = %v", vm2)
	}
	q, err := assetinv.Parse("relationships.INSTANCE_TO_INSTANCEGROUP:plain", assetinv.ResourceGrammar)
	if err != nil {
		t.Fatal(err)
	}
	if !q.Matches(assetinv.SearchDoc(rs[1].SearchResult())) || q.Matches(assetinv.SearchDoc(rs[0].SearchResult())) {
		t.Error("relationships.INSTANCE_TO_INSTANCEGROUP:plain matches the wrong instance")
	}
}

// A RELATIONSHIP feed publishes one TemporalAsset for each relationship a
// change adds or ends, filtered by its relationship types and condition.
func TestRelationshipFeedMessages2361(t *testing.T) {
	hist := &assetinv.History{St: store.NewMemory()}
	const topic = "//pubsub.googleapis.com/projects/p/topics/t"
	anc := []string{"projects/1", "organizations/" + resourcemanager.OrganizationNumber}
	version := func(subs ...string) *assetpb.Asset {
		r := assetinv.Resource{Name: topic, AssetType: "pubsub.googleapis.com/Topic", Ancestors: anc,
			Related: map[string][]assetinv.Related{}}
		for _, s := range subs {
			r.Related["PUBSUB_TOPIC_TO_SUBSCRIPTION"] = append(r.Related["PUBSUB_TOPIC_TO_SUBSCRIPTION"],
				assetinv.Related{AssetType: "pubsub.googleapis.com/Subscription", Name: "//pubsub.googleapis.com/projects/p/subscriptions/" + s})
		}
		a, err := r.Asset(time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	covers := func(string) bool { return true }
	t0 := time.Now().Add(-time.Minute).UTC()
	for i, subs := range [][]string{{"a"}, {"a", "b"}, {"b"}} {
		if err := hist.Record("projects/p", []*assetpb.Asset{version(subs...)}, t0.Add(time.Duration(i)*time.Second), covers); err != nil {
			t.Fatal(err)
		}
	}
	log, err := hist.Log("")
	if err != nil || len(log) != 3 {
		t.Fatalf("log = %v, %v", log, err)
	}
	a := iamAnalysis{}
	s := assetScope{canon: "projects/1", projects: []string{"p"}}
	f := &assetpb.Feed{AssetTypes: []string{"pubsub.googleapis.com/.*"}, ContentType: assetpb.ContentType_RELATIONSHIP}
	var got []string
	for _, e := range log {
		for _, m := range a.feedMessages(hist, f, s, e) {
			ta := &assetpb.TemporalAsset{}
			if err := protojson.Unmarshal(m, ta); err != nil {
				t.Fatal(err)
			}
			got = append(got, fmt.Sprintf("%v %s %s", ta.GetDeleted(), ta.GetPriorAssetState(), path.Base(ta.GetAsset().GetRelatedAsset().GetAsset())))
		}
	}
	want := []string{"false DOES_NOT_EXIST a", "false DOES_NOT_EXIST b", "true PRESENT a"}
	if !slices.Equal(got, want) {
		t.Errorf("messages = %q, want %q", got, want)
	}
	f.Condition = &expr.Expr{Expression: "temporal_asset.deleted"}
	got = nil
	for _, e := range log {
		got = append(got, fmt.Sprint(len(a.feedMessages(hist, f, s, e))))
	}
	if !slices.Equal(got, []string{"0", "0", "1"}) {
		t.Errorf("deletions only = %v", got)
	}
}
