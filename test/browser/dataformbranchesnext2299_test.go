//go:build browser

package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dataform "cloud.google.com/go/dataform/apiv1"
	dfpb "cloud.google.com/go/dataform/apiv1/dataformpb"
	smpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/cloudburrow/cloudburrow/test/fixture/sshgit"
)

// envDataform is Dataform's endpoint, gRPC and JSON on one port.
const envDataform = "CLOUDBURROW_TEST_DATAFORM"

// dataformSDK is the official Dataform client on the instance's endpoint,
// for what Google's console cannot do: a pull that meets a conflict (the
// console offers Pull only without unpushed commits) and a push to a
// branch by name.
func dataformSDK(t *testing.T) *dataform.Client {
	t.Helper()
	addr := strings.TrimPrefix(strings.TrimSpace(os.Getenv(envDataform)), "http://")
	if addr == "" {
		t.Skipf("%s is not set", envDataform)
	}
	c, err := dataform.NewClient(context.Background(), option.WithEndpoint(addr), option.WithoutAuthentication(), instanceGRPC(),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// dataformUncommitted reads a workspace's Uncommitted changes through the
// console API: each file's state, by path.
func dataformUncommitted(t *testing.T, project string, path ...string) map[string]string {
	t.Helper()
	q := url.Values{"project": {project}, "name": path}
	code, body := consoleDo(t, http.MethodGet, "/api/detail/dataform?"+q.Encode(), "")
	if code != http.StatusOK {
		t.Fatalf("read %v = %d: %s", path, code, body)
	}
	var d struct {
		Sections []struct {
			ID      string
			Listing struct {
				Items []struct {
					Name   string
					Status string
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(body), &d); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, s := range d.Sections {
		if s.ID == "changes" {
			for _, it := range s.Listing.Items {
				out[it.Name] = it.Status
			}
		}
	}
	return out
}

// TestDataformNewCommitRevertAndConflictThroughThePage2299 (#2299),
// against a local git server (the sshd test fixture), as Google's console
// has version control (docs.cloud.google.com/dataform/docs/version-control,
// read 2026-12-02): a workspace without changes offers no Commit; with two
// it offers Commit, whose New commit dialog lists them under Add a commit
// message, none selected, and ends in Commit All changes, then Commit 1
// change and Commit 2 changes as files are selected; one selected file is
// committed alone; the Files pane's More menu holds Revert to last commit,
// which discards the other; after a pull that meets another user's change
// (through the API: the console offers Pull only without unpushed
// commits, as Google's does) the file reads "Has conflicts" with Google's
// markers, Push is disabled, and the file, edited and selected by
// keyboard in New commit, finishes the merge, which Push to main
// delivers. The dialog and the conflicted workspace meet WCAG 2.1 AA.
func TestDataformNewCommitRevertAndConflictThroughThePage2299(t *testing.T) {
	needService(t, "dataform")
	sm := secretsSDK(t)
	df := dataformSDK(t)
	for _, bin := range []string{"git", "ssh", "git-upload-pack"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s is required", bin)
		}
	}
	project := servedProject(t)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1e9)
	repoID := "browser-commit-" + suffix
	repo := "projects/" + project + "/locations/us-central1/repositories/" + repoID
	q := "?project=" + url.QueryEscape(project)
	act := func(action string, path []string, values map[string]string) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"Path": path, "Action": action, "Values": values})
		if code, body := consoleDo(t, http.MethodPost, "/api/actions/dataform"+q, string(b)); code != http.StatusOK {
			t.Fatalf("%s on %v = %d: %s", action, path, code, body)
		}
	}

	// The remote: main with main.sqlx.
	root := t.TempDir()
	bare := filepath.Join(root, "remote.git")
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=Seed", "-c", "user.email=seed@example.com"}, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return string(out)
	}
	seed := t.TempDir()
	git(root, "init", "-q", "--bare", "-b", "main", bare)
	git(seed, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "main.sqlx"), []byte("select 1 as m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(seed, "add", "-A")
	git(seed, "commit", "-q", "-m", "main")
	git(seed, "push", "-q", bare, "main")
	srv := sshgit.Start(t, root)
	host, port, _ := net.SplitHostPort(srv.Addr)
	remote := "ssh://git@" + host + ":" + port + "/remote.git"

	ctx := context.Background()
	secretName := "projects/" + project + "/secrets/df-commit-" + suffix
	if _, err := sm.CreateSecret(ctx, &smpb.CreateSecretRequest{Parent: "projects/" + project, SecretId: "df-commit-" + suffix,
		Secret: &smpb.Secret{Replication: &smpb.Replication{Replication: &smpb.Replication_Automatic_{Automatic: &smpb.Replication_Automatic{}}}}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sm.DeleteSecret(context.Background(), &smpb.DeleteSecretRequest{Name: secretName}) })
	version, err := sm.AddSecretVersion(ctx, &smpb.AddSecretVersionRequest{Parent: secretName, Payload: &smpb.SecretPayload{Data: srv.UserKey}})
	if err != nil {
		t.Fatal(err)
	}
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/dataform"+q, `{"repositoryId":"`+repoID+`","region":"us-central1"}`); code != http.StatusOK {
		t.Fatalf("create repository = %d: %s", code, body)
	}
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{repo}, "Action": "delete", "Values": map[string]string{}})
		consoleDo(t, http.MethodPost, "/api/actions/dataform"+q, string(b))
	})
	act("connectgit", []string{repo}, map[string]string{"url": remote, "branch": "main", "auth": "ssh", "sshSecret": version.GetName(), "hostKey": srv.HostPub})
	act("createworkspace", []string{repo}, map[string]string{"workspaceId": "w"})
	ws := []string{repo, "workspaces", "w"}

	p := open(t)
	p.navigate("/bigquery-dataform" + q)
	p.follow(repo)
	p.waitFor(`[...document.querySelectorAll("#view [role=tab]")].some((b) => b.textContent.trim() === "Development workspaces")`)
	p.follow("w")
	var wsPath string
	p.eval(`location.pathname + location.search`, &wsPath)
	buttons := func() string {
		var labels string
		p.eval(`[...document.querySelectorAll("#view .page-actions button")].map((b) => b.textContent.trim()).join("|")`, &labels)
		return labels
	}
	p.waitFor(`document.querySelector("#view").textContent.includes("Workspace is up to date")`)
	if got := buttons(); strings.Contains(got, "Commit") {
		t.Errorf("a workspace without changes offers %q; Google's offers no Commit", got)
	}

	// Two changes: New commit, none selected, its button following them.
	act("createfile", ws, map[string]string{"path": "definitions/one.sqlx", "contents": "select 1 as one\n"})
	act("createfile", ws, map[string]string{"path": "definitions/two.sqlx", "contents": "select 2 as two\n"})
	p.navigate(wsPath)
	p.clickText(p.findAction("Commit"), "Commit")
	p.waitFor(`document.querySelector(".modal.is-open #f-file1") !== null`)
	type dialog struct {
		Title, Message, Submit, Note string
		Files                        []string
		Checked                      int
	}
	read := func() dialog {
		var d dialog
		p.eval(`(() => { const m = document.querySelector(".modal.is-open");
			const boxes = [...m.querySelectorAll('input[type="checkbox"][name^="file"]')];
			return { Title: m.querySelector("h2").textContent, Message: m.querySelector('label[for="f-message"]').textContent,
				Submit: m.querySelector('button[type="submit"]').textContent.trim(),
				Note: (m.querySelector(".form-subsection-note") || {}).textContent || "",
				Files: boxes.map((b) => m.querySelector('label[for="' + b.id + '"]').textContent),
				Checked: boxes.filter((b) => b.checked).length }; })()`, &d)
		return d
	}
	d := read()
	if d.Title != "New commit" || !strings.HasPrefix(d.Message, "Add a commit message") || d.Submit != "Commit All changes" || d.Checked != 0 ||
		strings.Join(d.Files, ",") != "definitions/one.sqlx,definitions/two.sqlx" || !strings.Contains(d.Note, "If you don't select any files") {
		t.Fatalf("New commit = %+v", d)
	}
	click := func(id string) {
		// As the other dialogs' boxes are ticked (alloydbparity2251): the
		// element's click toggles it and sends the change a user's does.
		p.eval(`(() => { document.querySelector(".modal.is-open #`+id+`").click(); return true; })()`, nil)
	}
	click("f-file0")
	p.waitFor(`document.querySelector(".modal.is-open button[type=submit]").textContent.trim() === "Commit 1 change"`)
	click("f-file1")
	p.waitFor(`document.querySelector(".modal.is-open button[type=submit]").textContent.trim() === "Commit 2 changes"`)
	click("f-file1")
	p.waitFor(`document.querySelector(".modal.is-open button[type=submit]").textContent.trim() === "Commit 1 change"`)
	p.setField(".modal.is-open #f-message", "one only")
	p.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	if got := dataformUncommitted(t, project, ws...); len(got) != 1 || got["definitions/two.sqlx"] == "" {
		t.Fatalf("after committing one.sqlx alone, Uncommitted changes = %v", got)
	}

	// Revert to last commit, from the Files pane's More menu.
	p.navigate(wsPath)
	p.clickText(`#view [role="tab"]`, "Files")
	trigger := `#section-actions-files .overflow-trigger`
	p.waitFor(fmt.Sprintf(`document.querySelector(%q) !== null`, trigger))
	if got := buttons(); strings.Contains(got, "Revert") {
		t.Errorf("Revert is a page button %q; Google's is in the Files pane's More menu", got)
	}
	p.eval(fmt.Sprintf(`(() => { document.querySelector(%q).click(); return true; })()`, trigger), nil)
	p.waitFor(`[...document.querySelectorAll(".overflow-menu:not([hidden]) [role=menuitem]")].some((b) => b.textContent === "Revert to last commit")`)
	p.eval(`(() => { [...document.querySelectorAll(".overflow-menu:not([hidden]) [role=menuitem]")].find((b) => b.textContent === "Revert to last commit").click(); return true; })()`, nil)
	p.pressConfirm("Revert to last commit")
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	for deadline := time.Now().Add(20 * time.Second); len(dataformUncommitted(t, project, ws...)) != 0; time.Sleep(500 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("after Revert to last commit, Uncommitted changes = %v", dataformUncommitted(t, project, ws...))
		}
	}
	p.navigate(wsPath)
	p.clickText(p.findAction("Push to main"), "Push to main")
	p.waitFor(`document.querySelector(".modal") === null`)
	for deadline := time.Now().Add(20 * time.Second); !strings.Contains(git(bare, "ls-tree", "-r", "--name-only", "main"), "definitions/one.sqlx"); time.Sleep(500 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("Push to main did not deliver one.sqlx")
		}
	}

	// Another user changes main.sqlx on main; the workspace changes and
	// commits it too; the API's pull meets the conflict.
	upstream := t.TempDir()
	git(upstream, "clone", "-q", "-b", "main", bare, ".")
	if err := os.WriteFile(filepath.Join(upstream, "main.sqlx"), []byte("select 1 as theirs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(upstream, "commit", "-q", "-am", "theirs")
	git(upstream, "push", "-q", "origin", "main")
	act("createfile", ws, map[string]string{"path": "main.sqlx", "contents": "select 1 as ours\n"})
	act("commit", ws, map[string]string{"message": "ours", "authorName": "B", "authorEmail": "b@example.com"})
	wsName := repo + "/workspaces/w"
	if _, err := df.PullGitCommits(ctx, &dfpb.PullGitCommitsRequest{Name: wsName, Author: &dfpb.CommitAuthor{Name: "B", EmailAddress: "b@example.com"}}); err == nil ||
		!strings.Contains(strings.ToLower(err.Error()), "conflict") {
		t.Fatalf("PullGitCommits meeting the conflict = %v", err)
	}
	p.navigate(wsPath)
	p.clickText(`#view [role="tab"]`, "Uncommitted changes")
	p.waitFor(`[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes("main.sqlx") && r.textContent.includes("Has conflicts"))`)
	p.waitFor(`[...document.querySelectorAll("#view button")].some((b) => b.textContent.trim() === "Push to main" && b.disabled)`)
	rf, err := df.ReadFile(ctx, &dfpb.ReadFileRequest{Workspace: wsName, Path: "main.sqlx"})
	if err != nil || !strings.Contains(string(rf.GetFileContents()), "<<<<<<< HEAD") {
		t.Fatalf("the conflicting file reads %q, %v", rf.GetFileContents(), err)
	}

	t.Run("WCAG", func(t *testing.T) {
		auditScreens(t, []a11yPage{
			{"Dataform workspace with a merge conflict", wsPath,
				`[...document.querySelectorAll("#view button")].some((b) => b.textContent.trim() === "Commit")`, ""},
			{"Dataform New commit dialog", wsPath,
				`[...document.querySelectorAll("#view button")].some((b) => b.textContent.trim() === "Commit")`,
				`[...document.querySelectorAll("#view .page-actions button")].find((b) => b.textContent.trim() === "Commit").click()`},
		})
	})

	// Resolve: edit, then select the file by keyboard and commit it.
	act("save", []string{repo, "workspaces", "w", "files", "main.sqlx"}, map[string]string{"contents": "select 1 as resolved\n"})
	p.navigate(wsPath)
	p.clickText(p.findAction("Commit"), "Commit")
	p.waitFor(`document.querySelector(".modal.is-open #f-message") !== null`)
	var idx int
	p.eval(`[...document.querySelectorAll('.modal.is-open input[type="checkbox"][name^="file"]')].findIndex((b) =>
		document.querySelector('.modal.is-open label[for="' + b.id + '"]').textContent === "main.sqlx")`, &idx)
	if idx < 0 {
		t.Fatalf("New commit during the merge lists %v", read().Files)
	}
	p.setField(".modal.is-open #f-message", "resolve")
	box := fmt.Sprintf("f-file%d", idx)
	p.run(chromedp.Focus(chromedp.CSS(".modal.is-open #"+box)), chromedp.KeyEvent(" "))
	p.waitFor(`document.querySelector(".modal.is-open button[type=submit]").textContent.trim() === "Commit 1 change"`)
	p.run(chromedp.KeyEvent(kb.Enter))
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	p.navigate(wsPath)
	p.clickText(p.findAction("Push to main"), "Push to main")
	p.waitFor(`document.querySelector(".modal") === null`)
	for deadline := time.Now().Add(20 * time.Second); git(bare, "show", "main:main.sqlx") != "select 1 as resolved\n"; time.Sleep(500 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("after the merge and Push to main, the remote's main.sqlx = %q", git(bare, "show", "main:main.sqlx"))
		}
	}
	p.navigate(wsPath)
	p.waitFor(`document.querySelector("#view").textContent.includes("Workspace is up to date")`)
}

// TestDataformDeveloperConnectThroughThePage2299 (#2299): Connect with
// Git's Developer Connect choice, as Google's console has it
// (docs.cloud.google.com/dataform/docs/connect-repository, read
// 2026-12-02), on this instance's Secure Source Manager: under Remote Git
// repository protocol, Developer Connect hides the URL and offers the
// repository menu, whose Link new repository with Create new connection
// asks for a connection name, an instance and the repository to link; the
// empty repository's default branch is Another branch, main; Link makes
// the connection and the link and saves the repository on it. A commit
// pushed to main through the link, and dev pushed by name, Edit Git
// connection then shows Developer Connect, the link, and the link's
// branches (dev, main, Another branch) with main chosen; dev, chosen by
// keyboard, becomes the default branch. The dialog meets WCAG 2.1 AA.
func TestDataformDeveloperConnectThroughThePage2299(t *testing.T) {
	needService(t, "dataform")
	needService(t, "secure-source-manager")
	df := dataformSDK(t)
	project := servedProject(t)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1e8)
	q := "?project=" + url.QueryEscape(project)
	repoID := "browser-dc-" + suffix
	repo := "projects/" + project + "/locations/us-central1/repositories/" + repoID
	instID, ssmRepo, connID := "dfdc-"+suffix, "dfapp-"+suffix, "dfconn-"+suffix
	instName := "projects/" + project + "/locations/us-central1/instances/" + instID
	connName := "projects/" + project + "/locations/us-central1/connections/" + connID
	link := connName + "/gitRepositoryLinks/" + ssmRepo
	act := func(provider, action string, path []string, values map[string]string) (int, string) {
		b, _ := json.Marshal(map[string]any{"Path": path, "Action": action, "Values": values})
		return consoleDo(t, http.MethodPost, "/api/actions/"+provider+q, string(b))
	}
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/secure-source-manager"+q, `{"name":"`+instID+`","region":"us-central1"}`); code != http.StatusOK {
		t.Fatalf("create instance = %d: %s", code, body)
	}
	t.Cleanup(func() {
		act("dataform", "delete", []string{repo}, map[string]string{})
		act("secure-source-manager", "delete-link", []string{instID, ssmRepo}, map[string]string{"link": link})
		act("secure-source-manager", "delete-connection", []string{instID}, map[string]string{"connection": connID})
		consoleDo(t, http.MethodDelete, "/api/resources/secure-source-manager"+q+"&name="+url.QueryEscape(instID), "")
	})
	if code, body := act("secure-source-manager", "create-repo", []string{instID}, map[string]string{"id": ssmRepo}); code != http.StatusOK {
		t.Fatalf("create repository = %d: %s", code, body)
	}
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/dataform"+q, `{"repositoryId":"`+repoID+`","region":"us-central1"}`); code != http.StatusOK {
		t.Fatalf("create Dataform repository = %d: %s", code, body)
	}
	detail := func() string {
		t.Helper()
		v := url.Values{"project": {project}, "name": {repo}}
		code, body := consoleDo(t, http.MethodGet, "/api/detail/dataform?"+v.Encode(), "")
		if code != http.StatusOK {
			t.Fatalf("read the repository = %d: %s", code, body)
		}
		return body
	}

	p := open(t)
	p.navigate("/bigquery-dataform" + q)
	p.follow(repo)
	var repoPath string
	p.eval(`location.pathname + location.search`, &repoPath)
	p.clickText(`#view [role="tab"]`, "Git connection")
	p.clickText(p.findAction("Connect with Git"), "Connect with Git")
	p.waitFor(`document.querySelector(".modal.is-open #f-auth-3") !== null`)
	var legend string
	p.eval(`document.querySelector(".modal.is-open #f-auth").closest("fieldset").querySelector("legend").textContent`, &legend)
	if legend != "Remote Git repository protocol" {
		t.Errorf("the protocol is headed %q; want Google's Remote Git repository protocol", legend)
	}
	p.eval(`(() => { const r = document.querySelector(".modal.is-open #f-auth-3"); r.click(); return true; })()`, nil)
	p.waitFor(`document.querySelector(".modal.is-open #f-auth").value === "developerconnect"`)
	visible := func(id string) bool {
		var v bool
		p.eval(fmt.Sprintf(`(() => { const f = document.querySelector(".modal.is-open #f-%s"); return !!f && f.closest(".form-row, fieldset").offsetParent !== null && !f.closest("[hidden]"); })()`, id), &v)
		return v
	}
	p.waitFor(`document.querySelector(".modal.is-open #f-gitLink") !== null`)
	if visible("url") || !visible("gitLink") || !visible("dcBranch") {
		t.Fatalf("Developer Connect shows url %v, repository %v, branch %v; want the repository menu and branch, no URL", visible("url"), visible("gitLink"), visible("dcBranch"))
	}
	var menu string
	p.eval(`[...document.querySelector(".modal.is-open #f-gitLink").options].map((o) => o.value + "=" + o.textContent).join("|")`, &menu)
	if !strings.HasSuffix(menu, "=Link new repository") {
		t.Errorf("the repository menu = %q; want it to end in Link new repository", menu)
	}
	p.setField(".modal.is-open #f-gitLink", "")
	p.setField(".modal.is-open #f-linkConnection", "")
	p.waitFor(`document.querySelector(".modal.is-open #f-connectionId").closest(".form-row").offsetParent !== null`)
	p.setField(".modal.is-open #f-connectionId", connID)
	p.setField(".modal.is-open #f-linkInstance", instName)
	var repoOpts string
	p.eval(`[...document.querySelector(".modal.is-open #f-linkRepo").options].map((o) => o.value).join("|")`, &repoOpts)
	if !strings.Contains(repoOpts, "/"+ssmRepo+".git") {
		t.Fatalf("the repositories to link = %q; want %s", repoOpts, ssmRepo)
	}
	for _, o := range strings.Split(repoOpts, "|") {
		if strings.HasSuffix(o, "/"+ssmRepo+".git") {
			p.setField(".modal.is-open #f-linkRepo", o)
		}
	}
	// The empty repository has no branch: Another branch, main.
	p.waitFor(`document.querySelector(".modal.is-open #f-dcBranch").value === "" && document.querySelector(".modal.is-open #f-dcOtherBranch").closest(".form-row").offsetParent !== null`)
	p.setField(".modal.is-open #f-dcOtherBranch", "main")
	p.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
	p.waitForWithin(`document.querySelector(".modal.is-open") === null || [...document.querySelectorAll(".modal.is-open .form-error")].some((e) => !e.hidden && e.textContent)`, 60*time.Second)
	var refused string
	p.eval(`[...document.querySelectorAll(".modal.is-open .form-error")].filter((e) => !e.hidden).map((e) => e.textContent).join(" ")`, &refused)
	if refused != "" {
		t.Fatalf("Link through Developer Connect was refused: %s", refused)
	}
	if got := detail(); !strings.Contains(got, link) || !strings.Contains(got, `"Developer Connect"`) {
		t.Fatalf("after Link the Git connection reads %s", got)
	}

	// main through the link from the console, dev by name.
	if code, body := act("dataform", "createworkspace", []string{repo}, map[string]string{"workspaceId": "w"}); code != http.StatusOK {
		t.Fatalf("createworkspace = %d: %s", code, body)
	}
	ws := []string{repo, "workspaces", "w"}
	act("dataform", "createfile", ws, map[string]string{"path": "definitions/x.sqlx", "contents": "select 1 as x\n"})
	if code, body := act("dataform", "commit", ws, map[string]string{"message": "first", "authorName": "T", "authorEmail": "t@example.com"}); code != http.StatusOK {
		t.Fatalf("commit = %d: %s", code, body)
	}
	if code, body := act("dataform", "push", ws, nil); code != http.StatusOK {
		t.Fatalf("Push to main through the link = %d: %s", code, body)
	}
	if _, err := df.PushGitCommits(context.Background(), &dfpb.PushGitCommitsRequest{Name: repo + "/workspaces/w", RemoteBranch: "dev"}); err != nil {
		t.Fatalf("PushGitCommits dev through the link: %v", err)
	}

	openEdit := func() {
		p.navigate(repoPath)
		p.clickText(`#view [role="tab"]`, "Git connection")
		p.clickText(p.findAction("Edit Git connection"), "Edit Git connection")
		p.waitFor(`document.querySelector(".modal.is-open #f-dcBranch") !== null`)
	}
	openEdit()
	var state struct{ Auth, Link, Branches string }
	p.eval(`(() => { const m = document.querySelector(".modal.is-open");
		return { Auth: m.querySelector("#f-auth").value, Link: m.querySelector("#f-gitLink").value,
		         Branches: [...m.querySelector("#f-dcBranch").options].map((o) => o.value + "=" + o.textContent).join("|") + "@" + m.querySelector("#f-dcBranch").value }; })()`, &state)
	if state.Auth != "developerconnect" || state.Link != link || state.Branches != "dev=dev|main=main|=Another branch…@main" {
		t.Errorf("Edit Git connection = %+v; want Developer Connect, %s, dev and main with main chosen", state, link)
	}

	t.Run("WCAG", func(t *testing.T) {
		auditScreens(t, []a11yPage{
			{"Dataform Edit Git connection through Developer Connect", repoPath,
				`[...document.querySelectorAll("#view [role=tab]")].some((b) => b.textContent.trim() === "Git connection")`,
				`(() => { [...document.querySelectorAll("#view [role=tab]")].find((b) => b.textContent.trim() === "Git connection").click();
				const go = () => { const b = [...document.querySelectorAll("#view button")].find((b) => b.textContent.trim() === "Edit Git connection" && b.getClientRects().length);
					if (b) b.click(); else setTimeout(go, 100); }; go(); })()`},
		})
	})

	// dev, by keyboard.
	openEdit()
	p.run(chromedp.Focus(chromedp.CSS(`.modal.is-open #f-dcBranch`)), chromedp.KeyEvent("d"))
	p.waitFor(`document.querySelector(".modal.is-open #f-dcBranch").value === "dev"`)
	p.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	r, err := df.GetRepository(context.Background(), &dfpb.GetRepositoryRequest{Name: repo})
	if err != nil || r.GetGitRemoteSettings().GetDefaultBranch() != "dev" || r.GetGitRemoteSettings().GetGitRepositoryLink() != link {
		t.Errorf("after choosing dev: %+v, %v", r.GetGitRemoteSettings(), err)
	}
}
