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

	dfpb "cloud.google.com/go/dataform/apiv1/dataformpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/dataform"
)

// gitHTTPRemote serves bare repositories under root over Git's smart HTTP
// protocol (git http-backend), at base/sourcemanager/git/PROJECT/LOCATION/
// REPOSITORY.git, where Dataform takes a Secure Source Manager remote of
// the instance: a real remote, local to the test.
func gitHTTPRemote(t *testing.T, repos ...string) (base, root string) {
	t.Helper()
	execPath, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Skipf("git --exec-path: %v", err)
	}
	backend := filepath.Join(strings.TrimSpace(string(execPath)), "git-http-backend")
	if _, err := os.Stat(backend); err != nil {
		t.Skipf("git http-backend is not installed: %v", err)
	}
	root = t.TempDir()
	for _, r := range repos {
		dir := filepath.Join(root, r)
		if out, err := exec.Command("git", "init", "--quiet", "--bare", "--initial-branch=main", dir).CombinedOutput(); err != nil {
			t.Fatalf("git init --bare: %v\n%s", err, out)
		}
		if out, err := exec.Command("git", "-C", dir, "config", "http.receivepack", "true").CombinedOutput(); err != nil {
			t.Fatalf("git config: %v\n%s", err, out)
		}
	}
	h := &cgi.Handler{Path: backend, Root: "/sourcemanager/git", InheritEnv: []string{"PATH"},
		Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"}}
	mux := http.NewServeMux()
	mux.Handle("/sourcemanager/git/", h)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL, root
}

// TestConsoleDataformRemoteBranches2299 (#2299): a repository connected to
// a remote Git repository (a local bare repository over HTTP): Edit Git
// connection's Default remote branch name is a list of the remote's
// branches (FetchRemoteBranches) once it has any, typed while it has none
// or when they cannot be read; a workspace's Push and Pull name the branch
// they use, "Push to main", a branch-managed workspace's its checked-out
// branch, where a Dataform repository's keep "Push to default branch".
func TestConsoleDataformRemoteBranches2299(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	base, _ := gitHTTPRemote(t, "cp/us-central1/remote.git")
	ctx := context.Background()
	api, err := dataform.NewServer(dataform.Options{DataDir: t.TempDir(), GitBase: func() string { return base },
		AccessSecret: func(context.Context, string) ([]byte, error) { return []byte("local-token"), nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	p := dataformProvider{svc: &dataformService{api: api}}
	act := func(pth []string, action string, values map[string]string) {
		t.Helper()
		if err := p.ActAt(ctx, "cp", pth, action, values); err != nil {
			t.Fatalf("%s on %v: %v", action, pth, err)
		}
	}
	find := func(acts []console.Action, id string) *console.Action {
		for i := range acts {
			if acts[i].ID == id {
				return &acts[i]
			}
		}
		return nil
	}
	branchField := func(repo string) console.Field {
		t.Helper()
		a := find(p.DetailActions(ctx, "cp", []string{repo}), "connectgit")
		if a == nil {
			t.Fatal("the repository has no Connect with Git")
		}
		for _, f := range a.Fields {
			if f.Name == "branch" {
				return f
			}
		}
		t.Fatal("Connect with Git has no Default remote branch name")
		return console.Field{}
	}
	// labels are the workspace's Push and Pull labels, as the page draws
	// them when it shows them (it shows each only when there is something
	// to push or pull, dataformGitSync).
	labels := func(ws []string) (string, string) {
		t.Helper()
		r, err := api.GetRepository(ctx, &dfpb.GetRepositoryRequest{Name: ws[0]})
		if err != nil {
			t.Fatal(err)
		}
		name := ws[0] + "/workspaces/" + ws[2]
		return dataformPushLabel(ctx, api, r, name), dataformPullLabel(ctx, api, r, name)
	}

	// A Dataform repository: Google's "default branch" labels, and Connect
	// with Git's branch typed.
	local, err := p.Create(ctx, "cp", map[string]string{"repositoryId": "local", "region": "us-central1"})
	if err != nil {
		t.Fatal(err)
	}
	act([]string{local}, "createworkspace", map[string]string{"workspaceId": "dev"})
	if push, pull := labels([]string{local, "workspaces", "dev"}); push != "Push to default branch" || pull != "Pull from default branch" {
		t.Errorf("a Dataform repository's workspace: %q, %q", push, pull)
	}
	a := find(p.DetailActions(ctx, "cp", []string{local}), "connectgit")
	if a == nil || a.Label != "Connect with Git" || a.Submit != "Link" || a.Title != "Link to remote repository" {
		t.Fatalf("an unconnected repository's Connect with Git = %+v", a)
	}
	if f := branchField(local); f.Type != "text" || f.Default != "main" {
		t.Errorf("Connect with Git's branch = %+v", f)
	}

	repo, err := p.Create(ctx, "cp", map[string]string{"repositoryId": "remote", "region": "us-central1"})
	if err != nil {
		t.Fatal(err)
	}
	url := base + "/sourcemanager/git/cp/us-central1/remote.git"
	act([]string{repo}, "connectgit", map[string]string{"url": url, "branch": "main", "auth": "https",
		"secret": "projects/cp/secrets/token/versions/1"})
	a = find(p.DetailActions(ctx, "cp", []string{repo}), "connectgit")
	if a == nil || a.Label != "Edit Git connection" || a.Submit != "Update" {
		t.Fatalf("a connected repository's Edit Git connection = %+v", a)
	}
	// The remote is empty: the branch is typed, and the form says why.
	if f := branchField(repo); f.Type != "text" || f.Default != "main" || !strings.Contains(f.Help, "no branches yet") {
		t.Errorf("Edit Git connection's branch on an empty remote = %+v", f)
	}

	dev := []string{repo, "workspaces", "dev"}
	act([]string{repo}, "createworkspace", map[string]string{"workspaceId": "dev"})
	if push, pull := labels(dev); push != "Push to main" || pull != "Pull from main" {
		t.Errorf("a connected repository's workspace: %q, %q", push, pull)
	}
	act(dev, "createfile", map[string]string{"path": "definitions/a.sqlx", "contents": "select 1 as a\n"})
	act(dev, "commit", map[string]string{"message": "First", "authorName": "Dev", "authorEmail": "dev@example.com"})
	act(dev, "push", nil)

	// A branch-managed workspace pushes its own branch, and says so.
	feat := []string{repo, "workspaces", "feat"}
	act([]string{repo}, "createworkspace", map[string]string{"workspaceId": "feat", "branchManagement": "true"})
	act(feat, "checkout", map[string]string{"branch": "release", "create": "true"})
	if push, pull := labels(feat); push != "Push to release" || pull != "Pull from release" {
		t.Errorf("a workspace on branch release: %q, %q", push, pull)
	}
	act(feat, "createfile", map[string]string{"path": "definitions/b.sqlx", "contents": "select 2 as b\n"})
	act(feat, "commit", map[string]string{"message": "Second", "authorName": "Dev", "authorEmail": "dev@example.com"})
	act(feat, "push", nil)

	// Now the remote has main and release: Edit Git connection lists them,
	// the current default chosen, and Another branch ("").
	f := branchField(repo)
	if f.Type != "select" || f.Default != "main" || !slices.Equal(f.Options, []string{"main", "release", ""}) {
		t.Fatalf("Edit Git connection's branch = %+v", f)
	}
	d, err := p.Detail(ctx, "cp", []string{repo})
	if err != nil {
		t.Fatal(err)
	}
	if s := workflowsSection(d, "git"); s == nil || len(s.Actions) == 0 || s.Actions[0].Fields[1].Type != "select" {
		t.Errorf("the Git connection tab's Edit Git connection = %+v", s)
	}

	// Choosing release: the workspace now pulls from it and pushes to it.
	act([]string{repo}, "connectgit", map[string]string{"url": url, "branch": "release", "auth": "https",
		"secret": "projects/cp/secrets/token/versions/1"})
	if got := dataformProperty(mustDetail(t, p, ctx, repo), "Default remote branch name"); got != "release" {
		t.Errorf("the Git connection's default branch = %q", got)
	}
	if push, pull := labels(dev); push != "Push to release" || pull != "Pull from release" {
		t.Errorf("after choosing release the workspace: %q, %q", push, pull)
	}
	act(dev, "pull", nil)
	d = mustDetail(t, p, ctx, dev...)
	if s := workflowsSection(d, "files"); s == nil || !slices.ContainsFunc(s.Listing.Items, func(r console.Resource) bool { return r.Name == "definitions/b.sqlx" }) {
		t.Errorf("Pull from release did not bring release's file: %+v", s)
	}
	if s := workflowsSection(d, "changes"); s == nil || !strings.Contains(s.Listing.Note, "0 ahead, 0 behind release") {
		t.Errorf("the workspace's commits note = %+v", s)
	}

	// A remote that cannot be read: the branch is typed, with the reason.
	act([]string{repo}, "connectgit", map[string]string{"url": base + "/sourcemanager/git/cp/us-central1/missing.git", "branch": "main",
		"auth": "https", "secret": "projects/cp/secrets/token/versions/1"})
	if f := branchField(repo); f.Type != "text" || !strings.Contains(f.Help, "cannot be listed") {
		t.Errorf("Edit Git connection's branch on an unreadable remote = %+v", f)
	}
}

func mustDetail(t *testing.T, p dataformProvider, ctx context.Context, pth ...string) console.Detail {
	t.Helper()
	d, err := p.Detail(ctx, "cp", pth)
	if err != nil {
		t.Fatal(err)
	}
	if d.Unavailable != "" {
		t.Fatalf("%v: %s", pth, d.Unavailable)
	}
	return d
}
