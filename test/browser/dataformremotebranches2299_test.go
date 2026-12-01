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

	smpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"

	"github.com/cloudburrow/cloudburrow/test/fixture/sshgit"
)

// TestDataformRemoteBranchesThroughThePage2299 (#2299): against a local
// git server (the sshd test fixture) whose repository has main and dev,
// as Google's docs describe (docs.cloud.google.com/dataform/docs/connect-repository,
// version-control, read 2026-11-30): Connect with Git over SSH takes the
// Default remote branch name dev; Edit Git connection then offers the
// remote's branches (dev, main) and Another branch, whose Branch name
// appears when it is chosen; main is chosen and saved, then dev again;
// a workspace of dev in sync with it reads "Workspace is up to date" and
// offers neither Pull nor Push, as Google's console does; once another
// user pushes to dev it offers Pull from dev (in place of a Dataform
// repository's "default branch"), which brings the commit; a commit
// offers Push to dev and not Pull, drawn disabled while there are
// uncommitted changes; and Push to dev reaches dev and not main. Each screen meets WCAG 2.1 AA, and the branch is chosen by
// keyboard.
func TestDataformRemoteBranchesThroughThePage2299(t *testing.T) {
	needService(t, "dataform")
	sm := secretsSDK(t)
	for _, bin := range []string{"git", "ssh", "git-upload-pack"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s is required", bin)
		}
	}
	project := servedProject(t)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1e9)
	repoID := "browser-branches-" + suffix
	repo := "projects/" + project + "/locations/us-central1/repositories/" + repoID

	// The remote: main with main.sqlx, dev with main.sqlx and dev.sqlx.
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
	for i, f := range []string{"main", "dev"} {
		if i == 1 {
			git(seed, "checkout", "-q", "-b", "dev")
		}
		if err := os.WriteFile(filepath.Join(seed, f+".sqlx"), []byte("select 1 as "+f+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git(seed, "add", "-A")
		git(seed, "commit", "-q", "-m", f)
	}
	git(seed, "push", "-q", bare, "main", "dev")
	srv := sshgit.Start(t, root)
	host, port, _ := net.SplitHostPort(srv.Addr)
	remote := "ssh://git@" + host + ":" + port + "/remote.git"
	remoteFiles := func(branch string) string { return git(bare, "ls-tree", "-r", "--name-only", branch) }

	ctx := context.Background()
	secretName := "projects/" + project + "/secrets/df-branches-" + suffix
	if _, err := sm.CreateSecret(ctx, &smpb.CreateSecretRequest{Parent: "projects/" + project, SecretId: "df-branches-" + suffix,
		Secret: &smpb.Secret{Replication: &smpb.Replication{Replication: &smpb.Replication_Automatic_{Automatic: &smpb.Replication_Automatic{}}}}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sm.DeleteSecret(context.Background(), &smpb.DeleteSecretRequest{Name: secretName}) })
	version, err := sm.AddSecretVersion(ctx, &smpb.AddSecretVersionRequest{Parent: secretName, Payload: &smpb.SecretPayload{Data: srv.UserKey}})
	if err != nil {
		t.Fatal(err)
	}

	detail := func(path ...string) string {
		t.Helper()
		q := url.Values{"project": {project}, "name": path}
		code, body := consoleDo(t, http.MethodGet, "/api/detail/dataform?"+q.Encode(), "")
		if code != http.StatusOK {
			t.Fatalf("read %v through the console API = %d: %s", path, code, body)
		}
		return body
	}
	defaultBranch := func() string {
		t.Helper()
		var d struct {
			Sections []struct {
				Groups []struct {
					Properties []struct{ Label, Value string }
				}
			}
		}
		if err := json.Unmarshal([]byte(detail(repo)), &d); err != nil {
			t.Fatal(err)
		}
		for _, s := range d.Sections {
			for _, g := range s.Groups {
				for _, p := range g.Properties {
					if p.Label == "Default remote branch name" {
						return p.Value
					}
				}
			}
		}
		return ""
	}
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{repo}, "Action": "delete", "Values": map[string]string{}})
		consoleDo(t, http.MethodPost, "/api/actions/dataform?project="+url.QueryEscape(project), string(b))
	})

	p := open(t)
	p.navigate("/bigquery-dataform?project=" + url.QueryEscape(project))
	p.clickText("#view button", "Create repository")
	p.submitForm(map[string]string{"repositoryId": repoID, "region": "us-central1"}, "repositoryId")
	p.waitFor(fmt.Sprintf(`location.pathname === "/bigquery-dataform" &&
		[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes(%q))`, repo))
	p.follow(repo)
	var repoPath string
	p.eval(`location.pathname + location.search`, &repoPath)

	// Connect with Git over SSH, the default branch typed: dev.
	p.clickText(`#view [role="tab"]`, "Git connection")
	p.clickText(p.findAction("Connect with Git"), "Connect with Git")
	p.waitFor(`document.querySelector(".modal.is-open #f-auth-1") !== null`)
	var before string
	p.eval(`document.querySelector(".modal.is-open #f-branch").tagName + ":" + document.querySelector(".modal.is-open #f-branch").value`, &before)
	if before != "INPUT:main" {
		t.Errorf("Default remote branch name before connecting = %s; want a text field holding main", before)
	}
	p.eval(`(() => { const r = document.querySelector(".modal.is-open #f-auth-1"); r.checked = true; r.dispatchEvent(new Event("change", { bubbles: true })); return true; })()`, nil)
	p.waitFor(`document.querySelector(".modal.is-open #f-auth").value === "ssh"`)
	for id, v := range map[string]string{"url": remote, "branch": "dev", "sshSecret": version.GetName(), "hostKey": srv.HostPub} {
		p.setField(".modal.is-open #f-"+id, v)
	}
	p.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	if got := defaultBranch(); got != "dev" {
		t.Fatalf("after Connect with Git the Default remote branch name = %q, want dev", got)
	}

	// Edit Git connection offers the remote's branches; Another branch
	// shows Branch name; main is chosen.
	openEdit := func() {
		p.navigate(repoPath)
		p.clickText(`#view [role="tab"]`, "Git connection")
		p.clickText(p.findAction("Edit Git connection"), "Edit Git connection")
		p.waitFor(`document.querySelector(".modal.is-open #f-branch") !== null`)
	}
	openEdit()
	var offered string
	p.eval(`[...document.querySelector(".modal.is-open #f-branch").options].map((o) => o.value + "=" + o.textContent).join("|") + "@" + document.querySelector(".modal.is-open #f-branch").value`, &offered)
	if offered != "dev=dev|main=main|=Another branch…@dev" {
		t.Errorf("Edit Git connection's Default remote branch name offers %q; want dev, main and Another branch, dev chosen", offered)
	}
	p.waitFor(`document.querySelector(".modal.is-open #f-otherBranch").offsetParent === null`)
	p.setField(".modal.is-open #f-branch", "")
	p.waitFor(`document.querySelector(".modal.is-open #f-otherBranch").offsetParent !== null`)
	p.setField(".modal.is-open #f-branch", "main")
	p.waitFor(`document.querySelector(".modal.is-open #f-otherBranch").offsetParent === null`)
	p.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	if got := defaultBranch(); got != "main" {
		t.Fatalf("after choosing main the Default remote branch name = %q", got)
	}

	// Chosen by keyboard: back to dev.
	t.Run("keyboard", func(t *testing.T) {
		parent := p.t
		p.t = t
		defer func() { p.t = parent }()
		openEdit()
		// Tab from the URL reaches the branch list; typing a branch's
		// first letter chooses it, as a select does.
		p.run(chromedp.Focus(chromedp.CSS(`.modal.is-open #f-url`)), chromedp.KeyEvent(kb.Tab))
		p.waitFor(`document.activeElement === document.querySelector(".modal.is-open #f-branch")`)
		p.run(chromedp.KeyEvent("a"))
		p.waitFor(`document.querySelector(".modal.is-open #f-branch").value === "" && document.querySelector(".modal.is-open #f-otherBranch").offsetParent !== null`)
		// Another branch's Branch name is next in the tab order.
		p.run(chromedp.KeyEvent(kb.Tab))
		p.waitFor(`document.activeElement === document.querySelector(".modal.is-open #f-otherBranch")`)
		p.run(chromedp.KeyEvent(kb.Tab, chromedp.KeyModifiers(chromedp.ModifierShift)))
		p.waitFor(`document.activeElement === document.querySelector(".modal.is-open #f-branch")`)
		p.run(chromedp.KeyEvent("d"))
		p.waitFor(`document.querySelector(".modal.is-open #f-branch").value === "dev" && document.querySelector(".modal.is-open #f-otherBranch").offsetParent === null`)
		p.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
		p.waitFor(`document.querySelector(".modal.is-open") === null`)
		if got := defaultBranch(); got != "dev" {
			t.Errorf("after choosing dev by keyboard the Default remote branch name = %q", got)
		}
	})
	if got := defaultBranch(); got != "dev" {
		// The rest needs dev as the default branch.
		openEdit()
		p.setField(".modal.is-open #f-branch", "dev")
		p.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
		p.waitFor(`document.querySelector(".modal.is-open") === null`)
	}

	// The workspace starts from dev and is in sync with it: Google's
	// console shows "Workspace is up to date" and neither Pull nor Push.
	p.navigate(repoPath)
	p.pageAction("Create development workspace", map[string]string{"workspaceId": "w"}, "")
	p.follow("w")
	var wsPath string
	p.eval(`location.pathname + location.search`, &wsPath)
	gitActions := func() string {
		var labels string
		p.eval(`[...document.querySelectorAll("#view button")].map((b) => b.textContent.trim()).filter((s) => /^(Pull|Push) /.test(s)).sort().join("|")`, &labels)
		return labels
	}
	p.waitFor(`document.querySelector("#view").textContent.includes("Workspace is up to date")`)
	if got := gitActions(); got != "" {
		t.Errorf("an up-to-date workspace offers %q; want neither Pull nor Push", got)
	}
	if got := detail(repo, "workspaces", "w"); !strings.Contains(got, "dev.sqlx") || !strings.Contains(got, "0 ahead, 0 behind dev") {
		t.Fatalf("a new workspace of dev reads %s", got)
	}

	// Another user pushes to dev: the workspace is behind, Pull from dev
	// is shown (and Push is not), and it brings the commit.
	upstream := t.TempDir()
	git(upstream, "clone", "-q", "-b", "dev", bare, ".")
	if err := os.WriteFile(filepath.Join(upstream, "upstream.sqlx"), []byte("select 4 as u\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(upstream, "add", "-A")
	git(upstream, "commit", "-q", "-m", "upstream")
	git(upstream, "push", "-q", "origin", "dev")
	p.navigate(wsPath)
	p.findAction("Pull from dev")
	if got := gitActions(); got != "Pull from dev" {
		t.Errorf("a workspace behind dev offers %q; want Pull from dev", got)
	}
	p.clickText(p.findAction("Pull from dev"), "Pull from dev")
	p.waitFor(`document.querySelector(".modal") === null`)
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Second) {
		got := detail(repo, "workspaces", "w")
		if strings.Contains(got, "upstream.sqlx") && strings.Contains(got, "0 ahead, 0 behind") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after Pull from dev the workspace reads %s", got)
		}
	}

	// A commit: Push to dev is shown and Pull is not.
	p.navigate(wsPath)
	p.pageAction("Create file", map[string]string{"path": "definitions/browser.sqlx", "contents": "select 3 as x\n"}, "")
	p.pageAction("Commit", map[string]string{"message": "From the browser"}, "")
	p.navigate(wsPath)
	p.findAction("Push to dev")
	if got := gitActions(); got != "Push to dev" {
		t.Errorf("a workspace with an unpushed commit offers %q; want Push to dev", got)
	}
	// With uncommitted changes as well, Push is drawn disabled, saying why.
	p.pageAction("Create file", map[string]string{"path": "definitions/more.sqlx", "contents": "select 5 as y\n"}, "")
	p.navigate(wsPath)
	p.waitFor(`[...document.querySelectorAll("#view button")].some((b) => b.textContent.trim() === "Push to dev" && b.disabled && (b.title || "").includes("uncommitted"))`)
	p.pageAction("Commit", map[string]string{"message": "More"}, "")
	p.navigate(wsPath)
	p.waitFor(`[...document.querySelectorAll("#view button")].some((b) => b.textContent.trim() === "Push to dev" && !b.disabled)`)

	t.Run("WCAG", func(t *testing.T) {
		auditScreens(t, []a11yPage{
			{"Dataform Edit Git connection with the remote's branches", repoPath,
				`[...document.querySelectorAll("#view [role=tab]")].some((b) => b.textContent.trim() === "Git connection")`,
				`(() => { [...document.querySelectorAll("#view [role=tab]")].find((b) => b.textContent.trim() === "Git connection").click();
				const go = () => { const b = [...document.querySelectorAll("#view button")].find((b) => b.textContent.trim() === "Edit Git connection" && b.getClientRects().length);
					if (b) b.click(); else setTimeout(go, 100); }; go(); })()`},
			{"Dataform workspace with Pull from and Push to a branch", wsPath,
				`[...document.querySelectorAll("#view button")].some((b) => b.textContent.trim() === "Push to dev")`, ""},
		})
	})

	p.navigate(wsPath)
	p.clickText(p.findAction("Push to dev"), "Push to dev")
	p.waitFor(`document.querySelector(".modal") === null`)
	for deadline := time.Now().Add(30 * time.Second); !strings.Contains(remoteFiles("dev"), "definitions/more.sqlx"); time.Sleep(time.Second) {
		if time.Now().After(deadline) {
			t.Fatalf("Push to dev did not reach the remote's dev: %s", remoteFiles("dev"))
		}
	}
	if !strings.Contains(remoteFiles("dev"), "definitions/browser.sqlx") {
		t.Errorf("Push to dev left out the first commit: %s", remoteFiles("dev"))
	}
	if strings.Contains(remoteFiles("main"), "definitions/browser.sqlx") {
		t.Error("Push to dev reached main")
	}
	// In sync again: up to date, neither shown.
	p.navigate(wsPath)
	p.waitFor(`document.querySelector("#view").textContent.includes("Workspace is up to date")`)
	if got := gitActions(); got != "" {
		t.Errorf("after Push to dev the workspace offers %q", got)
	}
	if got := detail(repo, "workspaces", "w"); !strings.Contains(got, "0 ahead, 0 behind dev") {
		t.Errorf("after Push to dev the workspace reads %s", got)
	}
}
