//go:build browser

package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	smpb "cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	ssmpb "cloud.google.com/go/securesourcemanager/apiv1/securesourcemanagerpb"
	"github.com/chromedp/chromedp"
)

// TestDataformRemoteBranchesThroughThePage2299 (#2299), in the run shard,
// whose instance serves Dataform beside Secure Source Manager and Secret
// Manager. The remote is a real one, a Secure Source Manager repository of
// the instance over HTTPS, with main and release pushed to it by git:
//   - Connect with Git ("Link to remote repository") types the Default
//     remote branch name, main, and Link connects the repository;
//   - Edit Git connection then offers the remote's branches as a list
//     (FetchRemoteBranches), and Update with release makes it the default;
//   - a workspace's Pull from release brings release's files, and after a
//     commit Push to release puts it on the remote's release branch, which
//     git clones back.
//
// Each screen meets WCAG 2.1 AA.
func TestDataformRemoteBranchesThroughThePage2299(t *testing.T) {
	needService(t, "dataform")
	c := ssmClient(t)
	sm := secretsSDK(t)
	ctx := context.Background()
	project := servedProject(t)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	repoID := "branches-2299-" + suffix
	repo := "projects/" + project + "/locations/us-central1/repositories/" + repoID
	detail := func(path ...string) string {
		t.Helper()
		q := url.Values{"project": {project}, "name": path}
		code, body := consoleDo(t, http.MethodGet, "/api/detail/dataform?"+q.Encode(), "")
		if code != http.StatusOK {
			t.Fatalf("read %v through the console API = %d: %s", path, code, body)
		}
		return body
	}
	// gitProperty is the repository's Git connection property labelled
	// label, read back through the console API.
	gitProperty := func(label string) string {
		t.Helper()
		var d struct {
			Sections []struct {
				ID     string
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
				for _, pr := range g.Properties {
					if s.ID == "git" && pr.Label == label {
						return pr.Value
					}
				}
			}
		}
		return ""
	}

	// The remote: a Secure Source Manager repository with two branches.
	parent := "projects/" + project + "/locations/us-central1"
	inst := "df-2299-" + suffix
	op, err := c.CreateInstance(ctx, &ssmpb.CreateInstanceRequest{Parent: parent, InstanceId: inst, Instance: &ssmpb.Instance{}})
	if err == nil {
		_, err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := c.DeleteInstance(context.Background(), &ssmpb.DeleteInstanceRequest{Name: parent + "/instances/" + inst, Force: true}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	rop, err := c.CreateRepository(ctx, &ssmpb.CreateRepositoryRequest{Parent: parent, RepositoryId: "remote",
		Repository: &ssmpb.Repository{Instance: parent + "/instances/" + inst}})
	if err != nil {
		t.Fatal(err)
	}
	remote, err := rop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	gitURL := remote.GetUris().GetGitHttps()
	ssmPush(t, gitURL, "main", map[string]string{"README.md": "# remote\n"})
	ssmPush(t, gitURL, "release", map[string]string{"definitions/release.sqlx": "select 1 as r\n"})

	secret, err := sm.CreateSecret(ctx, &smpb.CreateSecretRequest{Parent: "projects/" + project, SecretId: "df-token-2299-" + suffix,
		Secret: &smpb.Secret{Replication: &smpb.Replication{Replication: &smpb.Replication_Automatic_{Automatic: &smpb.Replication_Automatic{}}}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sm.DeleteSecret(context.Background(), &smpb.DeleteSecretRequest{Name: secret.GetName()}) })
	version, err := sm.AddSecretVersion(ctx, &smpb.AddSecretVersionRequest{Parent: secret.GetName(), Payload: &smpb.SecretPayload{Data: []byte("local-token")}})
	if err != nil {
		t.Fatal(err)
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

	// Connect with Git: Google's dialog, the branch typed.
	p.clickText(`#view [role="tab"]`, "Git connection")
	p.clickText(p.findAction("Connect with Git"), "Connect with Git")
	p.waitFor(`document.querySelector(".modal.is-open #f-branch") !== null`)
	var dialog struct{ Title, Branch, Submit string }
	p.eval(`(() => { const m = document.querySelector(".modal.is-open");
		return { Title: (m.querySelector("h2, h3, .modal-title") || {}).textContent || "", Branch: m.querySelector("#f-branch").tagName,
			Submit: m.querySelector('button[type="submit"]').textContent.trim() }; })()`, &dialog)
	if !strings.Contains(dialog.Title, "Link to remote repository") || dialog.Branch != "INPUT" || dialog.Submit != "Link" {
		t.Errorf("Connect with Git's dialog = %+v", dialog)
	}
	for id, v := range map[string]string{"url": gitURL, "branch": "main", "secret": version.GetName()} {
		p.setField(".modal.is-open #f-"+id, v)
	}
	p.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	if u, b := gitProperty("Remote Git repository URL"), gitProperty("Default remote branch name"); u != gitURL || b != "main" {
		t.Fatalf("after Link the Git connection reads %q, %q: %s", u, b, detail(repo))
	}

	// Edit Git connection: the remote's branches, chosen from a list.
	p.navigate(repoPath)
	p.clickText(`#view [role="tab"]`, "Git connection")
	p.clickText(p.findAction("Edit Git connection"), "Edit Git connection")
	p.waitFor(`document.querySelector(".modal.is-open #f-branch") !== null`)
	var edit struct {
		Branch, Value, Submit string
		Options               []string
	}
	p.eval(`(() => { const m = document.querySelector(".modal.is-open"); const b = m.querySelector("#f-branch");
		return { Branch: b.tagName, Value: b.value, Options: b.options ? [...b.options].map((o) => o.value).filter(Boolean) : [],
			Submit: m.querySelector('button[type="submit"]').textContent.trim() }; })()`, &edit)
	if edit.Branch != "SELECT" || edit.Value != "main" || strings.Join(edit.Options, ",") != "main,release" || edit.Submit != "Update" {
		t.Fatalf("Edit Git connection's branch = %+v", edit)
	}
	p.setField(".modal.is-open #f-branch", "release")
	p.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	if b := gitProperty("Default remote branch name"); b != "release" {
		t.Fatalf("after Update the default branch is %q: %s", b, detail(repo))
	}

	// The workspace pulls from release and pushes to it.
	p.navigate(repoPath)
	p.pageAction("Create development workspace", map[string]string{"workspaceId": "dev"}, "")
	p.follow("dev")
	var wsPath string
	p.eval(`location.pathname + location.search`, &wsPath)
	ws := []string{repo, "workspaces", "dev"}
	if p.findAction("Push to default branch") != "" {
		t.Error("a connected repository's workspace offers Push to default branch")
	}
	p.clickText(p.findAction("Pull from release"), "Pull from release")
	p.waitFor(`document.querySelector(".modal") === null`)
	p.navigate(wsPath)
	p.clickText(`#view [role="tab"]`, "Files")
	p.waitForWithin(`document.querySelector("#view").textContent.includes("definitions/release.sqlx")`, 30*time.Second)
	if got := detail(ws...); !strings.Contains(got, "definitions/release.sqlx") {
		t.Fatalf("after Pull from release the workspace reads %s", got)
	}
	p.navigate(wsPath)
	p.pageAction("Create file", map[string]string{"path": "definitions/from_console.sqlx", "contents": "select 2 as c\n"}, "")
	p.pageAction("Commit", map[string]string{"message": "From the console"}, "")
	p.clickText(p.findAction("Push to release"), "Push to release")
	p.waitFor(`document.querySelector(".modal") === null`)
	// The page reloads after the push: its Git summary then reads it.
	p.waitForWithin(`document.querySelector("#view").textContent.includes("0 ahead, 0 behind")`, 30*time.Second)
	if got := detail(ws...); !strings.Contains(got, "0 ahead, 0 behind release") {
		t.Errorf("after Push to release the workspace reads %s", got)
	}

	// The remote's release branch has the commit.
	work := t.TempDir()
	if out, err := exec.Command("git", "clone", "--quiet", "--branch", "release", gitURL, work).CombinedOutput(); err != nil {
		t.Fatalf("git clone the release branch: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(work, "definitions", "from_console.sqlx")); err != nil {
		t.Errorf("Push to release did not reach the remote's release branch: %v", err)
	}

	auditScreens(t, []a11yPage{
		{"Dataform Edit Git connection with the remote's branches", repoPath,
			`[...document.querySelectorAll("#view [role=tab]")].some((b) => b.textContent.trim() === "Git connection")`,
			`(() => { [...document.querySelectorAll("#view [role=tab]")].find((b) => b.textContent.trim() === "Git connection").click();
				const go = () => { const b = [...document.querySelectorAll("#view button")].find((b) => b.textContent.trim() === "Edit Git connection" && b.getClientRects().length);
					if (b) b.click(); else setTimeout(go, 100); }; go(); })()`},
		{"Dataform workspace of a connected repository", wsPath, settled, ""},
	})
}
