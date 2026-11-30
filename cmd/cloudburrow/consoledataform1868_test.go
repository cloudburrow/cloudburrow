package main

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/dataform"
)

// TestConsoleDataformFileSearch1868 (#1868): a workspace's Files pane has
// Google's "Type to search" field, which searches the workspace's files
// and directories by path with SearchFiles: text the path contains, or a
// filter in the API's syntax (path="*.sqlx", AIP-160's wildcard); a search
// that matches nothing says so, and a filter SearchFiles refuses is shown
// as its error under the field.
func TestConsoleDataformFileSearch1868(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	ctx := context.Background()
	api, err := dataform.NewServer(dataform.Options{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	p := dataformProvider{svc: &dataformService{api: api}}
	repo, err := p.Create(ctx, "cp", map[string]string{"repositoryId": "search", "region": "us-central1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.ActAt(ctx, "cp", []string{repo}, "createworkspace", map[string]string{"workspaceId": "dev"}); err != nil {
		t.Fatal(err)
	}
	ws := []string{repo, "workspaces", "dev"}
	for _, f := range []string{"definitions/orders.sqlx", "definitions/staging/orders_raw.sqlx", "includes/constants.js", "workflow_settings.yaml"} {
		if err := p.ActAt(ctx, "cp", ws, "createfile", map[string]string{"path": f, "contents": "x\n"}); err != nil {
			t.Fatal(err)
		}
	}
	files := func(search string) *console.Listing {
		t.Helper()
		c := ctx
		if search != "" {
			c = console.WithSectionFilter(ctx, "files", search)
		}
		d, err := p.Detail(c, "cp", ws)
		if err != nil {
			t.Fatal(err)
		}
		s := workflowsSection(d, "files")
		if s == nil {
			t.Fatal("no Files section")
		}
		return &s.Listing
	}
	names := func(l *console.Listing) string {
		var out []string
		for _, it := range l.Items {
			out = append(out, it.Name)
		}
		return strings.Join(out, ",")
	}

	all := files("")
	if sf := all.ServerFilter; sf == nil || sf.Label != "Type to search" || sf.Value != "" {
		t.Fatalf("the Files pane's search = %+v", sf)
	}
	if len(all.Items) != 7 {
		t.Errorf("Files = %s", names(all))
	}
	for search, want := range map[string]string{
		"orders":                       "definitions/orders.sqlx,definitions/staging/orders_raw.sqlx",
		"staging":                      "definitions/staging/,definitions/staging/orders_raw.sqlx",
		`path="*.sqlx"`:                "definitions/orders.sqlx,definitions/staging/orders_raw.sqlx",
		`path="includes/constants.js"`: "includes/constants.js",
	} {
		l := files(search)
		if l.ServerFilter.Value != search || l.ServerFilter.Error != "" || names(l) != want {
			t.Errorf("searching %s = %s (%+v), want %s", search, names(l), l.ServerFilter, want)
		}
	}
	// A file found opens its page; a directory does not.
	for _, it := range files("orders").Items {
		if strings.Join(it.Opens, "/") != strings.Join(ws, "/")+"/files/"+it.Name {
			t.Errorf("%s opens %v", it.Name, it.Opens)
		}
	}
	if l := files("nothing-like-this"); len(l.Items) != 0 || !strings.Contains(l.Note, `path:"nothing-like-this"`) {
		t.Errorf("a search matching nothing = %+v", l)
	}
	if l := files(`name="a"`); len(l.Items) != 0 || l.ServerFilter.Error == "" {
		t.Errorf("a filter SearchFiles refuses = %+v", l)
	}
}
