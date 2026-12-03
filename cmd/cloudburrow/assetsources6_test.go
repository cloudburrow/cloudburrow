package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
)

// round6Source is restAssetSources6's source of api, served at base
// (under its prefix, as localAPIs' base is).
func round6Source(t *testing.T, api, base string) restSource {
	t.Helper()
	for _, s := range restAssetSources6 {
		if s.API == api {
			at := base + s.Prefix
			s.Base = func(assetDeps) string { return at }
			return s
		}
	}
	t.Fatalf("no round 6 source %s", api)
	return restSource{}
}

// round6Names lists api's source against a server answering paths with
// their bodies (anything else {}), as "name type" lines, sorted.
func round6Names(t *testing.T, api string, answers map[string]any, queries map[string]string) []string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if want, ok := queries[r.URL.Path]; ok && !strings.Contains(r.URL.RawQuery, want) {
			t.Errorf("%s?%s: want %s in the query", r.URL.Path, r.URL.RawQuery, want)
		}
		if b, ok := answers[r.URL.Path]; ok {
			if b == nil {
				http.Error(w, `{"error":{"code":501}}`, http.StatusNotImplemented)
				return
			}
			_ = json.NewEncoder(w).Encode(b)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{})
	}))
	defer srv.Close()
	got, err := assetDeps{}.restAssets(round6Source(t, api, srv.URL))(context.Background(), "p")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range got {
		out = append(out, r.Name+" "+r.AssetType)
	}
	sort.Strings(out)
	return out
}

func list(key string, names ...string) map[string]any {
	var items []any
	for _, n := range names {
		items = append(items, map[string]any{"name": n})
	}
	return map[string]any{key: items}
}

// TestRound6NameFormats (#2366 round 6): each new type under Google's
// resource name format: Spanner's own configurations only, and partitions
// under round 2's instances; Document AI's processors and versions, Cloud
// Build's builds and Storage Transfer's jobs by project number (the jobs
// listed by transferJobs.list's JSON filter, deleted ones left out);
// Eventarc's channel configuration only where it was set; GKE Hub's
// memberships and features by project ID.
func TestRound6NameFormats(t *testing.T) {
	num := projectNumberName("p")
	cases := []struct {
		api     string
		answers map[string]any
		queries map[string]string
		want    []string
	}{
		{"spanner", map[string]any{
			"/v1/projects/p/instanceConfigs": map[string]any{"instanceConfigs": []any{
				map[string]any{"name": "projects/p/instanceConfigs/regional-us-central1", "configType": "GOOGLE_MANAGED"},
				map[string]any{"name": "projects/p/instanceConfigs/custom-mine", "configType": "USER_MANAGED"}}},
			"/v1/projects/p/instances":                      list("instances", "projects/p/instances/i"),
			"/v1/projects/p/instances/i/instancePartitions": list("instancePartitions", "projects/p/instances/i/instancePartitions/q"),
		}, nil, []string{
			"//spanner.googleapis.com/projects/p/instanceConfigs/custom-mine spanner.googleapis.com/InstanceConfig",
			"//spanner.googleapis.com/projects/p/instances/i/instancePartitions/q spanner.googleapis.com/InstancePartition",
		}},
		{"documentai", map[string]any{
			"/v1/projects/p/locations/us/processors": list("processors", "projects/p/locations/us/processors/abc"),
			"/v1/projects/p/locations/us/processors/abc/processorVersions": list("processorVersions",
				"projects/p/locations/us/processors/abc/processorVersions/pretrained"),
		}, nil, []string{
			"//documentai.googleapis.com/" + num + "/locations/us/processors/abc documentai.googleapis.com/Processor",
			"//documentai.googleapis.com/" + num + "/locations/us/processors/abc/processorVersions/pretrained documentai.googleapis.com/ProcessorVersion",
		}},
		{"cloudbuild", map[string]any{
			"/v1/projects/p/builds": list("builds", "projects/p/locations/global/builds/b1", "projects/p/locations/us-east1/builds/b2"),
		}, nil, []string{
			"//cloudbuild.googleapis.com/" + num + "/locations/global/builds/b1 cloudbuild.googleapis.com/Build",
			"//cloudbuild.googleapis.com/" + num + "/locations/us-east1/builds/b2 cloudbuild.googleapis.com/Build",
		}},
		{"transfer", map[string]any{
			"/v1/transferJobs": map[string]any{"transferJobs": []any{
				map[string]any{"name": "transferJobs/1", "status": "ENABLED"},
				map[string]any{"name": "transferJobs/2", "status": "DELETED"}}},
		}, map[string]string{"/v1/transferJobs": "filter=%7B%22projectId%22%3A%22p%22%7D"}, []string{
			"//storagetransfer.googleapis.com/" + num + "/transferJobs/1 storagetransfer.googleapis.com/TransferJob",
		}},
		{"eventarc", map[string]any{
			"/eventarc/v1/projects/p/locations": map[string]any{"locations": []any{
				map[string]any{"locationId": "us-central1"}, map[string]any{"locationId": "europe-west1"}}},
			"/eventarc/v1/projects/p/locations/us-central1/googleChannelConfig": map[string]any{
				"name": "projects/p/locations/us-central1/googleChannelConfig", "updateTime": "2026-12-02T00:00:00Z"},
			"/eventarc/v1/projects/p/locations/europe-west1/googleChannelConfig": map[string]any{
				"name": "projects/p/locations/europe-west1/googleChannelConfig"},
		}, nil, []string{
			"//eventarc.googleapis.com/projects/p/locations/us-central1/googleChannelConfig eventarc.googleapis.com/GoogleChannelConfig",
		}},
		{"gkehub", map[string]any{
			"/gkehub/v1/projects/p/locations/-/memberships": list("resources", "projects/p/locations/us-central1/memberships/c"),
			"/gkehub/v1/projects/p/locations/-/features":    list("resources", "projects/p/locations/global/features/servicedirectory"),
		}, nil, []string{
			"//gkehub.googleapis.com/projects/p/locations/global/features/servicedirectory gkehub.googleapis.com/Feature",
			"//gkehub.googleapis.com/projects/p/locations/us-central1/memberships/c gkehub.googleapis.com/Membership",
		}},
		{"notebooks", map[string]any{
			"/v2/projects/p/locations/-/instances": list("instances", "projects/p/locations/us-central1-a/instances/wb"),
		}, nil, []string{
			"//notebooks.googleapis.com/projects/p/locations/us-central1-a/instances/wb notebooks.googleapis.com/Instance",
		}},
	}
	for _, c := range cases {
		got := round6Names(t, c.api, c.answers, c.queries)
		if strings.Join(got, "\n") != strings.Join(c.want, "\n") {
			t.Errorf("%s:\n  %s\nwant\n  %s", c.api, strings.Join(got, "\n  "), strings.Join(c.want, "\n  "))
		}
	}
}

// TestRound6UnservedNetworkConnectivity: hubs, spokes, internal ranges and
// policy-based routes answer 501 here, so the source lists nothing and
// fails nothing; once served, a hub is named by project ID.
func TestRound6UnservedNetworkConnectivity(t *testing.T) {
	unserved := map[string]any{}
	for _, p := range []string{"locations/global/hubs", "locations/-/spokes", "locations/-/internalRanges", "locations/global/policyBasedRoutes"} {
		unserved["/v1/projects/p/"+p] = nil
	}
	if got := round6Names(t, "networkconnectivity", unserved, nil); len(got) != 0 {
		t.Errorf("unserved: %v", got)
	}
	got := round6Names(t, "networkconnectivity", map[string]any{
		"/v1/projects/p/locations/global/hubs": list("hubs", "projects/p/locations/global/hubs/h"),
	}, nil)
	if strings.Join(got, ",") != "//networkconnectivity.googleapis.com/projects/p/locations/global/hubs/h networkconnectivity.googleapis.com/Hub" {
		t.Errorf("served: %v", got)
	}
}

// TestRound6OrganizationAddressGroups: an organization's address groups
// are the organization's assets, listed at locations/-; a folder has none.
func TestRound6OrganizationAddressGroups(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/organizations/1/locations/-/addressGroups" {
			_ = json.NewEncoder(w).Encode(list("addressGroups", "organizations/1/locations/global/addressGroups/g"))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	saved := orgAddressGroupSource.Base
	orgAddressGroupSource.Base = func(assetDeps) string { return srv.URL }
	defer func() { orgAddressGroupSource.Base = saved }()
	d := assetDeps{out: &assetOutputs{}}
	got, err := d.orgAddressGroupAssets(context.Background(), "organizations/1")
	if err != nil || len(got) != 1 {
		t.Fatalf("assets = %v, %v", got, err)
	}
	if r := got[0]; r.Name != "//networksecurity.googleapis.com/organizations/1/locations/global/addressGroups/g" ||
		r.AssetType != "networksecurity.googleapis.com/AddressGroup" || r.Location != "global" ||
		r.Parent != "//cloudresourcemanager.googleapis.com/organizations/1" {
		t.Errorf("asset = %+v", r)
	}
	if got, _ := d.orgAddressGroupAssets(context.Background(), "folders/2"); len(got) != 0 {
		t.Errorf("a folder's: %v", got)
	}
}
