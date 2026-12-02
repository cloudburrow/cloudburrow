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

// TestDataformFoldersWalk (#2366): Dataform has no list of folders, so the
// source walks the user root (:queryUserRootContents), each team folder
// (:queryContents, Google's REST verb for QueryTeamFolderContents) and
// each folder (:queryFolderContents), at any depth, each folder once.
func TestDataformFoldersWalk(t *testing.T) {
	const loc = "projects/p/locations/us-central1"
	folder := func(id string) map[string]any {
		return map[string]any{"folder": map[string]any{"name": loc + "/folders/" + id}}
	}
	answers := map[string]any{
		"/v1/" + loc + ":queryUserRootContents":                 map[string]any{"entries": []any{folder("root")}},
		"/v1/" + loc + "/teamFolders:search":                    map[string]any{"results": []any{map[string]any{"teamFolder": map[string]any{"name": loc + "/teamFolders/t"}}}},
		"/v1/" + loc + "/teamFolders/t:queryContents":           map[string]any{"entries": []any{folder("team"), map[string]any{"repository": map[string]any{"name": "r"}}}},
		"/v1/" + loc + "/folders/team:queryFolderContents":      map[string]any{"entries": []any{folder("deep"), folder("root")}},
		"/v1/" + loc + "/folders/root:queryFolderContents":      map[string]any{},
		"/v1/" + loc + "/folders/deep:queryFolderContents":      map[string]any{},
		"/v1/" + loc + "/teamFolders/t:queryTeamFolderContents": map[string]any{"entries": []any{folder("wrong-verb")}},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, ok := answers[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(a)
	}))
	defer srv.Close()
	l := &restLister{s: restSource{Version: "v1"}, base: srv.URL}
	got, ok := dataformFolders(context.Background(), l, restCollection{}, loc+"/folders")
	if !ok {
		t.Fatal("the walk failed")
	}
	var names []string
	for _, f := range got {
		names = append(names, strings.TrimPrefix(astr(f["name"]), loc+"/folders/"))
	}
	sort.Strings(names)
	if strings.Join(names, ",") != "deep,root,team" {
		t.Errorf("folders = %v, want deep, root and team", names)
	}
}

// TestBigtableListsWithoutPageSize (#2366): Bigtable's instances.list and
// clusters.list have no pageSize and refuse one, so the source pages them
// by pageToken alone.
func TestBigtableListsWithoutPageSize(t *testing.T) {
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path)
		if r.URL.Query().Has("pageSize") && !strings.Contains(r.URL.Path, "/tables") && !strings.Contains(r.URL.Path, "/appProfiles") &&
			!strings.Contains(r.URL.Path, "/backups") {
			http.Error(w, `{"error":{"code":400}}`, http.StatusBadRequest)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/instances") && r.URL.Query().Get("pageToken") == "":
			_ = json.NewEncoder(w).Encode(map[string]any{"instances": []any{map[string]any{"name": "projects/p/instances/a"}}, "nextPageToken": "2"})
		case strings.HasSuffix(r.URL.Path, "/instances"):
			_ = json.NewEncoder(w).Encode(map[string]any{"instances": []any{map[string]any{"name": "projects/p/instances/b"}}})
		case strings.HasSuffix(r.URL.Path, "/clusters"):
			_ = json.NewEncoder(w).Encode(map[string]any{"clusters": []any{map[string]any{"name": strings.TrimPrefix(r.URL.Path, "/v2/") + "/c"}}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{})
		}
	}))
	defer srv.Close()
	var bt restSource
	for _, s := range restAssetSources {
		if s.API == "bigtableadmin" {
			bt = s
		}
	}
	l := &restLister{s: bt, base: srv.URL}
	var got []string
	for _, c := range bt.Top {
		for _, r := range l.collection(context.Background(), "p", "projects/p", "", c) {
			got = append(got, r.Name)
		}
	}
	sort.Strings(got)
	want := "//bigtable.googleapis.com/projects/p/instances/a,//bigtable.googleapis.com/projects/p/instances/a/clusters/c," +
		"//bigtable.googleapis.com/projects/p/instances/b,//bigtable.googleapis.com/projects/p/instances/b/clusters/c"
	if strings.Join(got, ",") != want {
		t.Errorf("assets = %v (asked %v)", got, asked)
	}
}
