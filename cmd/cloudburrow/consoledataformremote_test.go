package main

import (
	"context"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/dataform"
)

// TestConsoleDataformRemoteBranches (#2299): against a local git server
// (git http-backend) whose repository has main and dev, Connect with Git
// takes a default branch by name; once connected, Edit Git connection's
// Default remote branch name offers the remote's branches and Another
// branch; a workspace's Pull and Push are labelled with its branch (Pull
// from dev, Push to dev) and reach it, and are unavailable as Google's
// are: both with uncommitted changes, Pull with unpushed commits; a
// repository without a remote keeps Google's "default branch" labels.
func TestConsoleDataformRemoteBranches(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	root := t.TempDir()
	bare := filepath.Join(root, "p", "l", "r.git")
	run := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command(git, append([]string{"-c", "user.name=Seed", "-c", "user.email=seed@example.com"}, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	run(bare, "init", "-q", "--bare", "-b", "main")
	run(bare, "config", "http.receivepack", "true")
	seed := t.TempDir()
	run(seed, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "main.sqlx"), []byte("select 1 as m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(seed, "add", "-A")
	run(seed, "commit", "-q", "-m", "main")
	run(seed, "checkout", "-q", "-b", "dev")
	if err := os.WriteFile(filepath.Join(seed, "dev.sqlx"), []byte("select 2 as d\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(seed, "add", "-A")
	run(seed, "commit", "-q", "-m", "dev")
	run(seed, "push", "-q", bare, "main", "dev")
	mux := http.NewServeMux()
	mux.Handle("/sourcemanager/git/", http.StripPrefix("/sourcemanager/git", &cgi.Handler{Path: git, Args: []string{"http-backend"},
		Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}}))
	hs := httptest.NewServer(mux)
	defer hs.Close()
	url := hs.URL + "/sourcemanager/git/p/l/r.git"

	ctx := context.Background()
	api, err := dataform.NewServer(dataform.Options{DataDir: t.TempDir(), GitBase: func() string { return hs.URL },
		// A stand-in token: the local git server asks for none.
		AccessSecret: func(context.Context, string) ([]byte, error) { return []byte("local-token"), nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	p := dataformProvider{svc: &dataformService{api: api}}
	field := func(acts []console.Action, action, name string) *console.Field {
		for _, a := range acts {
			if a.ID != action {
				continue
			}
			for i := range a.Fields {
				if a.Fields[i].Name == name {
					return &a.Fields[i]
				}
			}
		}
		return nil
	}
	label := func(acts []console.Action, id string) string {
		for _, a := range acts {
			if a.ID == id {
				return a.Label
			}
		}
		return ""
	}

	repo, err := p.Create(ctx, "cp", map[string]string{"repositoryId": "remote", "region": "us-central1"})
	if err != nil {
		t.Fatal(err)
	}
	acts := p.DetailActions(ctx, "cp", []string{repo})
	if f := field(acts, "connectgit", "branch"); f == nil || f.Type != "text" || f.Default != "main" || field(acts, "connectgit", "otherBranch") != nil {
		t.Fatalf("Connect with Git's Default remote branch name before connecting: %+v", f)
	}
	unavailable := func(acts []console.Action, id string) string {
		for _, a := range acts {
			if a.ID == id {
				return a.Unavailable
			}
		}
		return ""
	}
	if err := p.ActAt(ctx, "cp", []string{repo}, "createworkspace", map[string]string{"workspaceId": "w"}); err != nil {
		t.Fatal(err)
	}
	ws := []string{repo, "workspaces", "w"}
	if err := p.ActAt(ctx, "cp", ws, "createfile", map[string]string{"path": "a.sqlx", "contents": "select 1\n"}); err != nil {
		t.Fatal(err)
	}
	if err := p.ActAt(ctx, "cp", ws, "commit", map[string]string{"message": "a", "authorName": "A", "authorEmail": "a@example.com"}); err != nil {
		t.Fatal(err)
	}
	wacts := p.DetailActions(ctx, "cp", ws)
	if label(wacts, "push") != "Push to default branch" || label(wacts, "pull") != "" {
		t.Errorf("a Dataform repository's workspace with a commit: Push %q, Pull %q; want Push to default branch only", label(wacts, "push"), label(wacts, "pull"))
	}
	if err := p.ActAt(ctx, "cp", ws, "deleteworkspace", nil); err != nil {
		t.Fatal(err)
	}

	if err := p.ActAt(ctx, "cp", []string{repo}, "connectgit", map[string]string{"url": url, "branch": "dev", "auth": "https",
		"secret": "projects/cp/secrets/t/versions/1"}); err != nil {
		t.Fatalf("Connect with Git: %v", err)
	}
	d, _ := p.Detail(ctx, "cp", []string{repo})
	if got := dataformProperty(d, "Default remote branch name"); got != "dev" {
		t.Errorf("Git connection's Default remote branch name = %q", got)
	}
	acts = p.DetailActions(ctx, "cp", []string{repo})
	f := field(acts, "connectgit", "branch")
	if f == nil || f.Type != "select" || f.Default != "dev" || !slices.Equal(f.Options, []string{"dev", "main", ""}) || f.OptionLabels[""] != "Another branch…" {
		t.Fatalf("Edit Git connection's Default remote branch name: %+v", f)
	}
	if o := field(acts, "connectgit", "otherBranch"); o == nil || o.ShowWhen != "auth=https|ssh|account&!branch" || !o.Required {
		t.Errorf("Another branch's Branch name: %+v", o)
	}

	// advance pushes a commit with file to the remote's dev, as another
	// user would.
	advance := func(file string) {
		t.Helper()
		d := t.TempDir()
		run(d, "clone", "-q", "-b", "dev", bare, ".")
		if err := os.WriteFile(filepath.Join(d, file), []byte("select 9\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		run(d, "add", "-A")
		run(d, "commit", "-q", "-m", file)
		run(d, "push", "-q", "origin", "dev")
	}

	// A new workspace starts from dev: in sync, it offers neither.
	if err := p.ActAt(ctx, "cp", []string{repo}, "createworkspace", map[string]string{"workspaceId": "w"}); err != nil {
		t.Fatal(err)
	}
	d, _ = p.Detail(ctx, "cp", ws)
	if files := workflowsSection(d, "files"); files == nil || !strings.Contains(listingNames(files.Listing), "dev.sqlx") {
		t.Fatalf("a new workspace of dev: %+v", files)
	}
	if ch := workflowsSection(d, "changes"); ch == nil || !strings.Contains(ch.Listing.Note, "0 ahead, 0 behind dev") {
		t.Errorf("Uncommitted changes' note: %+v", ch)
	}
	if got := dataformSummary(d, "Git"); !strings.Contains(got, "Workspace is up to date") {
		t.Errorf("an in-sync workspace's Git = %q", got)
	}
	wacts = p.DetailActions(ctx, "cp", ws)
	if label(wacts, "push") != "" || label(wacts, "pull") != "" {
		t.Errorf("an in-sync workspace offers %q, %q", label(wacts, "push"), label(wacts, "pull"))
	}
	if err := p.ActAt(ctx, "cp", ws, "push", nil); err == nil {
		t.Error("Push with nothing to push was performed")
	}

	// The remote moves on: Pull from dev, and it brings the commit.
	advance("seed2.sqlx")
	wacts = p.DetailActions(ctx, "cp", ws)
	if label(wacts, "pull") != "Pull from dev" || unavailable(wacts, "pull") != "" || label(wacts, "push") != "" {
		t.Errorf("a workspace behind dev: Pull %q (%q), Push %q; want Pull from dev only", label(wacts, "pull"), unavailable(wacts, "pull"), label(wacts, "push"))
	}
	if err := p.ActAt(ctx, "cp", ws, "pull", nil); err != nil {
		t.Fatalf("Pull from dev: %v", err)
	}
	d, _ = p.Detail(ctx, "cp", ws)
	if files := workflowsSection(d, "files"); files == nil || !strings.Contains(listingNames(files.Listing), "seed2.sqlx") {
		t.Fatalf("after Pull from dev: %+v", files)
	}

	// A commit: Push to dev; with uncommitted changes beside it, Push is
	// unavailable.
	if err := p.ActAt(ctx, "cp", ws, "createfile", map[string]string{"path": "definitions/x.sqlx", "contents": "select 3 as x\n"}); err != nil {
		t.Fatal(err)
	}
	if err := p.ActAt(ctx, "cp", ws, "commit", map[string]string{"message": "x", "authorName": "A", "authorEmail": "a@example.com"}); err != nil {
		t.Fatal(err)
	}
	wacts = p.DetailActions(ctx, "cp", ws)
	if label(wacts, "push") != "Push to dev" || unavailable(wacts, "push") != "" || label(wacts, "pull") != "" {
		t.Errorf("with an unpushed commit: Push %q (%q), Pull %q; want Push to dev only", label(wacts, "push"), unavailable(wacts, "push"), label(wacts, "pull"))
	}
	if err := p.ActAt(ctx, "cp", ws, "createfile", map[string]string{"path": "definitions/y.sqlx", "contents": "select 4 as y\n"}); err != nil {
		t.Fatal(err)
	}
	if wacts = p.DetailActions(ctx, "cp", ws); unavailable(wacts, "push") == "" {
		t.Error("with uncommitted changes Push is available")
	}
	if err := p.ActAt(ctx, "cp", ws, "push", nil); err == nil {
		t.Error("Push with uncommitted changes was performed")
	}
	if err := p.ActAt(ctx, "cp", ws, "commit", map[string]string{"message": "y", "authorName": "A", "authorEmail": "a@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := p.ActAt(ctx, "cp", ws, "push", nil); err != nil {
		t.Fatalf("Push to dev: %v", err)
	}
	if out := run(bare, "ls-tree", "-r", "--name-only", "dev"); !strings.Contains(out, "definitions/x.sqlx") || !strings.Contains(out, "definitions/y.sqlx") {
		t.Errorf("the remote's dev after Push: %s", out)
	}
	if out := run(bare, "ls-tree", "-r", "--name-only", "main"); strings.Contains(out, "definitions/x.sqlx") {
		t.Errorf("Push to dev reached main: %s", out)
	}
	if wacts = p.DetailActions(ctx, "cp", ws); label(wacts, "push") != "" || label(wacts, "pull") != "" {
		t.Errorf("after Push: %q, %q; want neither", label(wacts, "push"), label(wacts, "pull"))
	}

	// Behind with uncommitted changes, Pull is shown and unavailable;
	// behind with an unpushed commit too.
	advance("seed3.sqlx")
	if err := p.ActAt(ctx, "cp", ws, "createfile", map[string]string{"path": "definitions/z.sqlx", "contents": "select 5 as z\n"}); err != nil {
		t.Fatal(err)
	}
	if wacts = p.DetailActions(ctx, "cp", ws); label(wacts, "pull") != "Pull from dev" || !strings.Contains(unavailable(wacts, "pull"), "uncommitted") {
		t.Errorf("behind with uncommitted changes: Pull %q (%q)", label(wacts, "pull"), unavailable(wacts, "pull"))
	}
	if err := p.ActAt(ctx, "cp", ws, "pull", nil); err == nil {
		t.Error("Pull with uncommitted changes was performed")
	}
	if err := p.ActAt(ctx, "cp", ws, "commit", map[string]string{"message": "z", "authorName": "A", "authorEmail": "a@example.com"}); err != nil {
		t.Fatal(err)
	}
	if wacts = p.DetailActions(ctx, "cp", ws); !strings.Contains(unavailable(wacts, "pull"), "unpushed") || label(wacts, "push") != "Push to dev" {
		t.Errorf("behind with an unpushed commit: Pull %q, Push %q", unavailable(wacts, "pull"), label(wacts, "push"))
	}
	if err := p.ActAt(ctx, "cp", ws, "pull", nil); err == nil {
		t.Error("Pull with an unpushed commit was performed")
	}

	// Edit Git connection's Another branch: a branch the remote does not have.
	if err := p.ActAt(ctx, "cp", []string{repo}, "connectgit", map[string]string{"url": url, "branch": "", "otherBranch": "release",
		"auth": "https", "secret": "projects/cp/secrets/t/versions/1"}); err != nil {
		t.Fatalf("Edit Git connection with Another branch: %v", err)
	}
	wacts = p.DetailActions(ctx, "cp", ws)
	if label(wacts, "push") != "Push to release" {
		t.Errorf("after Another branch: %q", label(wacts, "push"))
	}
	if err := p.ActAt(ctx, "cp", ws, "push", nil); err != nil {
		t.Fatalf("Push to release: %v", err)
	}
	acts = p.DetailActions(ctx, "cp", []string{repo})
	if f := field(acts, "connectgit", "branch"); f == nil || !slices.Equal(f.Options, []string{"dev", "main", "release", ""}) || f.Default != "release" {
		t.Errorf("Default remote branch name after Push to release: %+v", f)
	}
}

func listingNames(l console.Listing) string {
	var names []string
	for _, it := range l.Items {
		names = append(names, it.Name)
	}
	return strings.Join(names, ",")
}
