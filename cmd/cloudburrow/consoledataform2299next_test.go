package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	dfpb "cloud.google.com/go/dataform/apiv1/dataformpb"
	"google.golang.org/grpc"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/dataform"
)

func dataformAction(acts []console.Action, id string) *console.Action {
	for i := range acts {
		if acts[i].ID == id {
			return &acts[i]
		}
	}
	return nil
}

func dataformActionField(a *console.Action, name string) *console.Field {
	if a == nil {
		return nil
	}
	for i := range a.Fields {
		if a.Fields[i].Name == name {
			return &a.Fields[i]
		}
	}
	return nil
}

// TestConsoleDataformCommitRevertAndConflicts2299 (#2299), against a
// local remote over git's HTTP protocol, as Google's console has version
// control (docs.cloud.google.com/dataform/docs/version-control, read
// 2026-12-02): Commit is offered only while there are uncommitted
// changes; its New commit dialog lists them, none selected, ending in
// Commit All changes (SubmitCount: Commit 1 change, Commit X changes);
// committing one selected file leaves the other uncommitted; Revert to
// last commit is in the Files pane's More menu and discards the rest; a
// pull (PullGitCommits: the console offers Pull only without unpushed
// commits, as Google's does) that meets another user's change to the same
// file leaves the file with conflict markers and its state Has conflicts;
// the console then disables Push and Pull, and committing that file (a
// partial commit, during the merge) finishes the merge, which then pushes.
func TestConsoleDataformCommitRevertAndConflicts2299(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	base, root := gitHTTPRemote(t, "cp/us-central1/remote.git")
	ctx := context.Background()
	api, err := dataform.NewServer(dataform.Options{DataDir: t.TempDir(), GitBase: func() string { return base },
		AccessSecret: func(context.Context, string) ([]byte, error) { return []byte("local-token"), nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	p := dataformProvider{svc: &dataformService{api: api}}
	act := func(pth []string, action string, values map[string]string) error {
		t.Helper()
		return p.ActAt(ctx, "cp", pth, action, values)
	}
	must := func(pth []string, action string, values map[string]string) {
		t.Helper()
		if err := act(pth, action, values); err != nil {
			t.Fatalf("%s on %v: %v", action, pth, err)
		}
	}
	repo, err := p.Create(ctx, "cp", map[string]string{"repositoryId": "conflicts", "region": "us-central1"})
	if err != nil {
		t.Fatal(err)
	}
	must([]string{repo}, "connectgit", map[string]string{"url": base + "/sourcemanager/git/cp/us-central1/remote.git", "branch": "main",
		"auth": "https", "secret": "projects/cp/secrets/token/versions/1"})
	a := []string{repo, "workspaces", "a"}
	b := []string{repo, "workspaces", "b"}
	must([]string{repo}, "createworkspace", map[string]string{"workspaceId": "a"})
	ws := func(pth []string) string { return pth[0] + "/workspaces/" + pth[2] }
	uncommitted := func(pth []string) map[string]string {
		t.Helper()
		resp, err := api.FetchFileGitStatuses(ctx, &dfpb.FetchFileGitStatusesRequest{Name: ws(pth)})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, c := range resp.GetUncommittedFileChanges() {
			out[c.GetPath()] = c.GetState().String()
		}
		return out
	}

	// No changes: no Commit; Revert to last commit is in the Files pane's
	// More menu, and Linked among the page's actions.
	if c := dataformAction(p.DetailActions(ctx, "cp", a), "commit"); c != nil {
		t.Errorf("a workspace without changes offers Commit: %+v", c)
	}
	if r := dataformAction(p.DetailActions(ctx, "cp", a), "reset"); r == nil || r.Label != "Revert to last commit" || !r.Linked {
		t.Errorf("the page's Revert to last commit = %+v", r)
	}
	d, err := p.Detail(ctx, "cp", a)
	if err != nil {
		t.Fatal(err)
	}
	var files console.Section
	for _, s := range d.Sections {
		if s.ID == "files" {
			files = s
		}
	}
	if r := dataformAction(files.Actions, "reset"); r == nil || !r.Menu || r.Label != "Revert to last commit" || !r.Destructive {
		t.Errorf("the Files pane's More menu's Revert to last commit = %+v", r)
	}

	// Two changes: New commit lists both, none selected.
	must(a, "createfile", map[string]string{"path": "definitions/one.sqlx", "contents": "select 1 as one\n"})
	must(a, "createfile", map[string]string{"path": "definitions/two.sqlx", "contents": "select 2 as two\n"})
	c := dataformAction(p.DetailActions(ctx, "cp", a), "commit")
	if c == nil || c.Title != "New commit" || c.Submit != "Commit All changes" || c.SubmitCount == nil ||
		*c.SubmitCount != (console.SubmitCount{Prefix: "file", None: "Commit All changes", One: "Commit 1 change", Many: "Commit %d changes"}) {
		t.Fatalf("New commit = %+v", c)
	}
	if m := dataformActionField(c, "message"); m == nil || m.Label != "Add a commit message" || !m.Required {
		t.Errorf("New commit's message = %+v", m)
	}
	var shown []string
	for i := 0; ; i++ {
		f := dataformActionField(c, "file"+string(rune('0'+i)))
		if f == nil {
			break
		}
		if f.Type != "checkbox" || f.Default == "true" || f.Subsection != "Uncommitted changes" {
			t.Errorf("New commit's file box %d = %+v", i, f)
		}
		shown = append(shown, f.Label)
	}
	var paths []string
	if err := json.Unmarshal([]byte(dataformActionField(c, "paths").Default), &paths); err != nil || !slices.Equal(paths, shown) ||
		!slices.Equal(shown, []string{"definitions/one.sqlx", "definitions/two.sqlx"}) {
		t.Fatalf("New commit lists %v (paths %v, %v)", shown, paths, err)
	}
	commit := func(pth []string, msg string, chosen ...int) error {
		v := map[string]string{"message": msg, "authorName": "T", "authorEmail": "t@example.com", "paths": dataformActionField(c, "paths").Default}
		for _, i := range chosen {
			v["file"+string(rune('0'+i))] = "true"
		}
		return act(pth, "commit", v)
	}
	// One selected: only it is committed.
	if err := commit(a, "one", 0); err != nil {
		t.Fatal(err)
	}
	if got := uncommitted(a); len(got) != 1 || got["definitions/two.sqlx"] == "" {
		t.Errorf("after committing one.sqlx alone, uncommitted = %v; want two.sqlx", got)
	}
	// Revert to last commit discards two.sqlx.
	must(a, "reset", nil)
	if got := uncommitted(a); len(got) != 0 {
		t.Errorf("after Revert to last commit, uncommitted = %v", got)
	}
	if _, err := api.ReadFile(ctx, &dfpb.ReadFileRequest{Workspace: ws(a), Path: "definitions/one.sqlx"}); err != nil {
		t.Errorf("Revert to last commit lost the committed one.sqlx: %v", err)
	}
	must(a, "push", nil)
	// b starts from main as a pushed it.
	must([]string{repo}, "createworkspace", map[string]string{"workspaceId": "b"})

	// b changes one.sqlx too, and commits; a changes it again and pushes.
	must(b, "createfile", map[string]string{"path": "definitions/one.sqlx", "contents": "select 1 as theirs\n"})
	must(b, "createfile", map[string]string{"path": "definitions/b.sqlx", "contents": "select 3 as b\n"})
	c = dataformAction(p.DetailActions(ctx, "cp", b), "commit")
	if err := commit(b, "b's"); err != nil { // none selected: every change
		t.Fatal(err)
	}
	if got := uncommitted(b); len(got) != 0 {
		t.Errorf("Commit All changes left %v", got)
	}
	must(a, "createfile", map[string]string{"path": "definitions/one.sqlx", "contents": "select 1 as ours\n"})
	c = dataformAction(p.DetailActions(ctx, "cp", a), "commit")
	if err := commit(a, "a's"); err != nil {
		t.Fatal(err)
	}
	must(a, "push", nil)

	// b's push is refused (b is behind), and the console offers no Pull
	// while b has an unpushed commit (Google's rule); the API's
	// PullGitCommits meets the conflict.
	if err := act(b, "push", nil); err == nil {
		t.Error("b pushed over a's commit")
	}
	if err := act(b, "pull", nil); err == nil || !strings.Contains(err.Error(), "unpushed") {
		t.Errorf("the console's Pull with an unpushed commit = %v; want it refused, as Google's console does", err)
	}
	if _, err := api.PullGitCommits(ctx, &dfpb.PullGitCommitsRequest{Name: ws(b), Author: &dfpb.CommitAuthor{Name: "B", EmailAddress: "b@example.com"}}); err == nil ||
		!strings.Contains(strings.ToLower(err.Error()), "conflict") {
		t.Fatalf("PullGitCommits of a conflicting change = %v; want the conflict named", err)
	}
	if got := uncommitted(b); got["definitions/one.sqlx"] != "HAS_CONFLICTS" {
		t.Fatalf("after the conflicting pull, uncommitted = %v; want one.sqlx HAS_CONFLICTS", got)
	}
	rf, err := api.ReadFile(ctx, &dfpb.ReadFileRequest{Workspace: ws(b), Path: "definitions/one.sqlx"})
	if err != nil || !strings.Contains(string(rf.GetFileContents()), "<<<<<<< HEAD") || !strings.Contains(string(rf.GetFileContents()), "as ours") {
		t.Fatalf("the conflicting file reads %q, %v; want Google's markers", rf.GetFileContents(), err)
	}
	// Pull and Push are disabled while the conflict is uncommitted.
	for _, x := range p.DetailActions(ctx, "cp", b) {
		if (x.ID == "push" || x.ID == "pull") && x.Unavailable == "" {
			t.Errorf("%s is offered during the conflict", x.Label)
		}
	}
	// Resolve: edit the file, commit it alone; the merge finishes.
	if err := p.ActAt(ctx, "cp", []string{repo, "workspaces", "b", "files", "definitions/one.sqlx"}, "save",
		map[string]string{"contents": "select 1 as resolved\n"}); err != nil {
		t.Fatal(err)
	}
	c = dataformAction(p.DetailActions(ctx, "cp", b), "commit")
	idx := slices.Index(dataformCommitShown(t, c), "definitions/one.sqlx")
	if idx < 0 {
		t.Fatalf("New commit during the merge lists %v", dataformCommitShown(t, c))
	}
	if err := commit(b, "resolve", idx); err != nil {
		t.Fatalf("committing the resolved file during the merge: %v", err)
	}
	if got := uncommitted(b); len(got) != 0 {
		t.Errorf("after the merge commit, uncommitted = %v", got)
	}
	must(b, "push", nil)
	out, err := exec.Command("git", "-C", filepath.Join(root, "cp/us-central1/remote.git"), "show", "main:definitions/one.sqlx").CombinedOutput()
	if err != nil || string(out) != "select 1 as resolved\n" {
		t.Errorf("the remote's one.sqlx after the merge = %q, %v", out, err)
	}
	if out, err := exec.Command("git", "-C", filepath.Join(root, "cp/us-central1/remote.git"), "cat-file", "-e", "main:definitions/b.sqlx").CombinedOutput(); err != nil {
		t.Errorf("the merge left out b.sqlx: %s", out)
	}
}

func dataformCommitShown(t *testing.T, c *console.Action) []string {
	t.Helper()
	f := dataformActionField(c, "paths")
	if f == nil {
		t.Fatalf("New commit has no file list: %+v", c)
	}
	var out []string
	if err := json.Unmarshal([]byte(f.Default), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestConsoleDataformDeveloperConnect2299 (#2299): Connect with Git's
// Developer Connect choice (docs.cloud.google.com/dataform/docs/connect-repository,
// read 2026-12-02), on Secure Source Manager and Developer Connect served
// as the Run port serves them: Link new repository through Create new
// connection makes the connection and the repository's git repository
// link; the default branch is chosen from the repository's branches (main
// and dev); Link saves git_repository_link and the link's clone URI; a
// workspace pulls dev through the link's token; Edit Git connection then
// offers the link, its branches and Another branch; and without the Run
// port the choice is drawn unavailable, saying why.
func TestConsoleDataformDeveloperConnect2299(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if err := runadapter.UseSourceManagerRoot(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s := runadapter.NewServer(&runadapter.Knative{}, "t", time.Minute)
	cb := s.Builds(stubSource{}, blockingBuilder{}).CloudBuild()
	var srv *httptest.Server
	ssm := s.SecureSourceManager(func() string { return srv.URL })
	srv = httptest.NewServer(runadapter.SourceManagerHandlerOr(ssm, cb, func(g grpc.ServiceRegistrar) { ssm.Register(g) }, nil))
	t.Cleanup(srv.Close)
	g := grpc.NewServer()
	cb.Register(g)
	ssm.Register(g)
	s.DeveloperConnect().Register(g)
	runadapter.NewOperationsServer(s).Register(g)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = g.Serve(ln) }()
	t.Cleanup(g.Stop)
	runAddr := func() string { return ln.Addr().String() }
	proj := "console-dfdc"
	sm := sourceManagerProvider{b: runBuildsProvider{defaultProject: proj, runAddr: runAddr}}
	if _, err := sm.Create(ctx, proj, map[string]string{"name": "inst", "region": "us-central1"}); err != nil {
		t.Fatal(err)
	}
	if err := sm.ActAt(ctx, proj, []string{"inst"}, "create-repo", map[string]string{"id": "app", "branch": "main"}); err != nil {
		t.Fatal(err)
	}
	clone := runadapter.SourceManagerCloneURI("projects/" + proj + "/locations/us-central1/repositories/app")
	// The repository's main and dev branches, pushed as another user
	// would.
	work := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", work, "-c", "http.extraHeader=Authorization: " + apiauthtest.Bearer(), "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("clone", "--quiet", clone, ".")
	git("checkout", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(work, "main.sqlx"), []byte("select 1 as m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "-q", "-m", "main")
	git("push", "-q", "origin", "main")
	git("checkout", "-q", "-b", "dev")
	if err := os.WriteFile(filepath.Join(work, "dev.sqlx"), []byte("select 2 as d\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git("add", "-A")
	git("commit", "-q", "-m", "dev")
	git("push", "-q", "origin", "dev")

	svc := &dataformService{runAddr: runAddr}
	api, err := dataform.NewServer(dataform.Options{DataDir: t.TempDir(), GitBase: func() string { return srv.URL }, LinkToken: svc.linkToken})
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	svc.api = api
	p := dataformProvider{svc: svc}
	repo, err := p.Create(ctx, proj, map[string]string{"repositoryId": "dc", "region": "us-central1"})
	if err != nil {
		t.Fatal(err)
	}

	// Connect with Git: the protocol offers Developer Connect; with no
	// link yet the repository menu is Link new repository, the connection
	// Create new connection, the instance inst, its repository app, whose
	// branches are dev and main.
	connect := dataformAction(p.DetailActions(ctx, proj, []string{repo}), "connectgit")
	auth := dataformActionField(connect, "auth")
	if auth == nil || auth.Label != "Remote Git repository protocol" || !slices.Contains(auth.Options, dataformDevConnect) ||
		auth.OptionLabels[dataformDevConnect] != "Developer Connect" || auth.UnavailableOptions[dataformDevConnect] != "" {
		t.Fatalf("Connect with Git's protocol = %+v", auth)
	}
	if u := dataformActionField(connect, "url"); u == nil || u.ShowWhen != "auth=https|ssh|account" {
		t.Errorf("the URL field = %+v; want it hidden for Developer Connect", u)
	}
	link := dataformActionField(connect, "gitLink")
	if link == nil || !slices.Equal(link.Options, []string{""}) || link.OptionLabels[""] != "Link new repository" || link.ShowWhen != "auth="+dataformDevConnect {
		t.Fatalf("the repository menu = %+v", link)
	}
	conn := dataformActionField(connect, "linkConnection")
	if conn == nil || !slices.Equal(conn.Options, []string{""}) || conn.OptionLabels[""] != "Create new connection" {
		t.Fatalf("the connection menu = %+v", conn)
	}
	inst := dataformActionField(connect, "linkInstance")
	instName := "projects/" + proj + "/locations/us-central1/instances/inst"
	if inst == nil || !slices.Equal(inst.Options, []string{instName}) {
		t.Fatalf("the instance menu = %+v", inst)
	}
	lr := dataformActionField(connect, "linkRepo")
	if lr == nil || len(lr.OptionsWhen) != 1 || lr.OptionsWhen[0].When != "linkConnection=&linkInstance="+instName || !slices.Equal(lr.OptionsWhen[0].Options, []string{clone}) {
		t.Fatalf("the repository to link = %+v", lr)
	}
	br := dataformActionField(connect, "dcBranch")
	if br == nil || len(br.OptionsWhen) != 1 || br.OptionsWhen[0].When != "gitLink=&linkRepo="+clone ||
		!slices.Equal(br.OptionsWhen[0].Options, []string{"dev", "main", ""}) || br.OptionLabels[""] != "Another branch…" {
		t.Fatalf("the default branch = %+v", br)
	}
	if o := dataformActionField(connect, "dcOtherBranch"); o == nil || o.ShowWhen != "auth="+dataformDevConnect+"&!dcBranch" || !o.Required {
		t.Errorf("Another branch's Branch name = %+v", o)
	}
	// A bad connection name is refused before anything is made.
	if err := p.ActAt(ctx, proj, []string{repo}, "connectgit", map[string]string{"auth": dataformDevConnect, "gitLink": "", "linkConnection": "",
		"connectionId": "Bad_Name", "linkInstance": instName, "linkRepo": clone, "dcBranch": "dev"}); err == nil {
		t.Error("Link took the connection name Bad_Name")
	}
	if err := p.ActAt(ctx, proj, []string{repo}, "connectgit", map[string]string{"auth": dataformDevConnect, "gitLink": "", "linkConnection": "",
		"connectionId": "df-conn", "linkInstance": instName, "linkRepo": clone, "dcBranch": "dev"}); err != nil {
		t.Fatalf("Link through Developer Connect: %v", err)
	}
	r, err := api.GetRepository(ctx, &dfpb.GetRepositoryRequest{Name: repo})
	if err != nil {
		t.Fatal(err)
	}
	wantLink := "projects/" + proj + "/locations/us-central1/connections/df-conn/gitRepositoryLinks/app"
	if gr := r.GetGitRemoteSettings(); gr.GetGitRepositoryLink() != wantLink || gr.GetUrl() != clone || gr.GetDefaultBranch() != "dev" {
		t.Fatalf("git_remote_settings after Link = %+v", gr)
	}
	d, err := p.Detail(ctx, proj, []string{repo})
	if err != nil {
		t.Fatal(err)
	}
	if got := dataformProperty(d, "Authentication method"); got != "Developer Connect" {
		t.Errorf("Git connection's Authentication method = %q", got)
	}
	if got := dataformProperty(d, "Git repository link"); got != wantLink {
		t.Errorf("Git connection's Git repository link = %q", got)
	}

	// A workspace pulls dev through the link.
	if err := p.ActAt(ctx, proj, []string{repo}, "createworkspace", map[string]string{"workspaceId": "w"}); err != nil {
		t.Fatal(err)
	}
	if _, err := api.ReadFile(ctx, &dfpb.ReadFileRequest{Workspace: repo + "/workspaces/w", Path: "dev.sqlx"}); err != nil {
		t.Errorf("a new workspace of dev lacks dev.sqlx: %v", err)
	}
	if push, pull := dataformPushLabel(ctx, api, r, repo+"/workspaces/w"), dataformPullLabel(ctx, api, r, repo+"/workspaces/w"); push != "Push to dev" || pull != "Pull from dev" {
		t.Errorf("the workspace's labels = %q, %q", push, pull)
	}

	// Edit Git connection: Developer Connect chosen, the link, its
	// branches with dev chosen, and Another branch; main is chosen.
	connect = dataformAction(p.DetailActions(ctx, proj, []string{repo}), "connectgit")
	if connect.Label != "Edit Git connection" || dataformActionField(connect, "auth").Default != dataformDevConnect {
		t.Fatalf("Edit Git connection = %+v", connect)
	}
	if l := dataformActionField(connect, "gitLink"); l.Default != wantLink || !slices.Equal(l.Options, []string{wantLink, ""}) || !strings.Contains(l.OptionLabels[wantLink], "df-conn") {
		t.Errorf("the repository menu = %+v", l)
	}
	if c := dataformActionField(connect, "linkConnection"); !slices.Equal(c.Options, []string{"projects/" + proj + "/locations/us-central1/connections/df-conn", ""}) {
		t.Errorf("Link new repository's connections = %+v", c.Options)
	}
	br = dataformActionField(connect, "dcBranch")
	var linked []string
	for _, w := range br.OptionsWhen {
		if w.When == "gitLink="+wantLink {
			linked = w.Options
		}
	}
	if br.Default != "dev" || !slices.Equal(linked, []string{"dev", "main", ""}) {
		t.Errorf("Edit's default branch = %+v", br)
	}
	if err := p.ActAt(ctx, proj, []string{repo}, "connectgit", map[string]string{"auth": dataformDevConnect, "gitLink": wantLink, "dcBranch": "main"}); err != nil {
		t.Fatal(err)
	}
	if r, err := api.GetRepository(ctx, &dfpb.GetRepositoryRequest{Name: repo}); err != nil || r.GetGitRemoteSettings().GetDefaultBranch() != "main" ||
		r.GetGitRemoteSettings().GetGitRepositoryLink() != wantLink {
		t.Errorf("after choosing main: %+v, %v", r.GetGitRemoteSettings(), err)
	}
	// Another branch names one the repository does not have yet.
	if err := p.ActAt(ctx, proj, []string{repo}, "connectgit", map[string]string{"auth": dataformDevConnect, "gitLink": wantLink, "dcBranch": "",
		"dcOtherBranch": "release"}); err != nil {
		t.Fatal(err)
	}
	if r, _ := api.GetRepository(ctx, &dfpb.GetRepositoryRequest{Name: repo}); r.GetGitRemoteSettings().GetDefaultBranch() != "release" {
		t.Errorf("Another branch release: %+v", r.GetGitRemoteSettings())
	}

	// Without the Run port, Developer Connect is drawn unavailable.
	off := dataformProvider{svc: &dataformService{api: api}}
	other, err := off.Create(ctx, proj, map[string]string{"repositoryId": "nodc", "region": "us-central1"})
	if err != nil {
		t.Fatal(err)
	}
	if a := dataformActionField(dataformAction(off.DetailActions(ctx, proj, []string{other}), "connectgit"), "auth"); a == nil ||
		a.UnavailableOptions[dataformDevConnect] != dataformDevConnectNeedsRun {
		t.Errorf("without the Run port, the protocol = %+v", a)
	}
}
