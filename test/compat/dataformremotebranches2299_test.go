//go:build compat

package compat

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dfpb "cloud.google.com/go/dataform/apiv1/dataformpb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/test/fixture/sshgit"
)

// seedTwoBranches makes root/remote.git, a bare repository whose main has
// main.sqlx and whose dev has main.sqlx and dev.sqlx.
func seedTwoBranches(t *testing.T, root string) string {
	t.Helper()
	bare := filepath.Join(root, "remote.git")
	seed := t.TempDir()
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
	git(root, "init", "-q", "--bare", "-b", "main", bare)
	git(seed, "init", "-q", "-b", "main")
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(seed, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("main.sqlx", "select 1 as m\n")
	git(seed, "add", "-A")
	git(seed, "commit", "-q", "-m", "main")
	git(seed, "checkout", "-q", "-b", "dev")
	write("dev.sqlx", "select 2 as d\n")
	git(seed, "add", "-A")
	git(seed, "commit", "-q", "-m", "dev")
	git(seed, "push", "-q", bare, "main", "dev")
	return bare
}

// covers: google.cloud.dataform.v1.Dataform/CreateRepository, google.cloud.dataform.v1.Dataform/UpdateRepository, google.cloud.dataform.v1.Dataform/FetchRemoteBranches, google.cloud.dataform.v1.Dataform/PullGitCommits, google.cloud.dataform.v1.Dataform/PushGitCommits, google.cloud.dataform.v1.Dataform/FetchGitAheadBehind
//
// TestDataformRemoteBranches2299 (#2299), with cloud.google.com/go/dataform
// over gRPC and REST, against a local git server (the sshd test fixture)
// whose repository has the branches main and dev: git_remote_settings'
// default_branch is optional ("If not set, `main` will be used") and
// effective_default_branch says which; FetchRemoteBranches lists main and
// dev; PullGitCommits, PushGitCommits and FetchGitAheadBehind without
// remote_branch use the repository's default branch (dev, or main when
// unset), and with remote_branch the branch it names, which a push
// creates when the remote does not have it.
//
// unverified: google.cloud.dataform.v1.Dataform/PullGitCommits INVALID_ARGUMENT: a remote_branch git cannot name (bad..name)
// Docs re-read 2026-11-30, still unanswered: https://docs.cloud.google.com/dataform/reference/rest/v1/projects.locations.repositories.workspaces/pull
// unverified: google.cloud.dataform.v1.Dataform/PushGitCommits INVALID_ARGUMENT: a remote_branch git cannot name (bad..name)
// Docs re-read 2026-11-30, still unanswered: https://docs.cloud.google.com/dataform/reference/rest/v1/projects.locations.repositories.workspaces/push
// unverified: google.cloud.dataform.v1.Dataform/FetchGitAheadBehind INVALID_ARGUMENT: a remote_branch git cannot name (bad..name)
// Docs re-read 2026-11-30, still unanswered: https://docs.cloud.google.com/dataform/reference/rest/v1/projects.locations.repositories.workspaces/fetchGitAheadBehind
// unverified: google.cloud.dataform.v1.Dataform/PullGitCommits FAILED_PRECONDITION: a remote_branch the remote does not have
// Docs re-read 2026-11-30, still unanswered: https://docs.cloud.google.com/dataform/reference/rest/v1/projects.locations.repositories.workspaces/pull
func TestDataformRemoteBranches2299(t *testing.T) {
	h := New(t)
	clients := dataformClients(t, h)
	sm := secretsClient(t, h)
	for _, bin := range []string{"git", "ssh", "git-upload-pack"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s is required", bin)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	t.Cleanup(cancel)
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	for _, transport := range []string{"grpc", "rest"} {
		c := clients[transport]
		t.Run(transport, func(t *testing.T) {
			// Each transport has its own remote, seeded with main and dev.
			root := t.TempDir()
			bare := seedTwoBranches(t, root)
			srv := sshgit.Start(t, root)
			host, port, _ := net.SplitHostPort(srv.Addr)
			url := "ssh://git@" + host + ":" + port + "/remote.git"
			secret, err := sm.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: "projects/" + h.Project(), SecretId: "df-branches-" + transport + suffix,
				Secret: &secretmanagerpb.Secret{Replication: &secretmanagerpb.Replication{Replication: &secretmanagerpb.Replication_Automatic_{Automatic: &secretmanagerpb.Replication_Automatic{}}}}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = sm.DeleteSecret(context.Background(), &secretmanagerpb.DeleteSecretRequest{Name: secret.GetName()})
			})
			version, err := sm.AddSecretVersion(ctx, &secretmanagerpb.AddSecretVersionRequest{Parent: secret.GetName(), Payload: &secretmanagerpb.SecretPayload{Data: srv.UserKey}})
			if err != nil {
				t.Fatal(err)
			}
			sshCfg := &dfpb.Repository_GitRemoteSettings_SshAuthenticationConfig{UserPrivateKeySecretVersion: version.GetName(), HostPublicKey: srv.HostPub}
			remoteHas := func(branch, path string) bool {
				cmd := exec.Command("git", "cat-file", "-e", branch+":"+path)
				cmd.Dir = bare
				cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
				return cmd.Run() == nil
			}
			parent := fmt.Sprintf("projects/%s/locations/us-central1", h.Project())
			create := func(id, def string) *dfpb.Repository {
				t.Helper()
				r, err := c.CreateRepository(ctx, &dfpb.CreateRepositoryRequest{Parent: parent, RepositoryId: id + transport + suffix,
					Repository: &dfpb.Repository{GitRemoteSettings: &dfpb.Repository_GitRemoteSettings{Url: url, DefaultBranch: def, SshAuthenticationConfig: sshCfg}}})
				if err != nil {
					t.Fatalf("CreateRepository (default_branch %q): %v", def, err)
				}
				t.Cleanup(func() {
					_ = c.DeleteRepository(context.Background(), &dfpb.DeleteRepositoryRequest{Name: r.GetName(), Force: true})
				})
				return r
			}
			plain := create("plain", "")
			if gr := plain.GetGitRemoteSettings(); gr.GetDefaultBranch() != "" || gr.GetEffectiveDefaultBranch() != "main" {
				t.Errorf("without default_branch: default_branch %q, effective_default_branch %q; want \"\" and main", gr.GetDefaultBranch(), gr.GetEffectiveDefaultBranch())
			}
			repo := create("dev", "dev")
			if got := repo.GetGitRemoteSettings().GetEffectiveDefaultBranch(); got != "dev" {
				t.Errorf("effective_default_branch = %q, want dev", got)
			}
			br, err := c.FetchRemoteBranches(ctx, &dfpb.FetchRemoteBranchesRequest{Name: repo.GetName()})
			if err != nil || strings.Join(br.GetBranches(), ",") != "dev,main" {
				t.Fatalf("FetchRemoteBranches = %v, %v; want [dev main]", br, err)
			}

			author := &dfpb.CommitAuthor{Name: "Dev", EmailAddress: "dev@example.com"}
			ws, err := c.CreateWorkspace(ctx, &dfpb.CreateWorkspaceRequest{Parent: repo.GetName(), WorkspaceId: "w"})
			if err != nil {
				t.Fatal(err)
			}
			has := func(ws, path string) bool {
				_, err := c.ReadFile(ctx, &dfpb.ReadFileRequest{Workspace: ws, Path: path})
				return err == nil
			}
			// Pull from the default branch, dev.
			if _, err := c.PullGitCommits(ctx, &dfpb.PullGitCommitsRequest{Name: ws.GetName(), Author: author}); err != nil {
				t.Fatalf("PullGitCommits (default branch dev): %v", err)
			}
			if !has(ws.GetName(), "dev.sqlx") || !has(ws.GetName(), "main.sqlx") {
				t.Fatal("a pull of the default branch dev did not bring dev.sqlx and main.sqlx")
			}
			if ab, err := c.FetchGitAheadBehind(ctx, &dfpb.FetchGitAheadBehindRequest{Name: ws.GetName()}); err != nil || ab.GetCommitsAhead() != 0 || ab.GetCommitsBehind() != 0 {
				t.Errorf("FetchGitAheadBehind (dev) = %v, %v; want 0 and 0", ab, err)
			}
			if ab, err := c.FetchGitAheadBehind(ctx, &dfpb.FetchGitAheadBehindRequest{Name: ws.GetName(), RemoteBranch: "main"}); err != nil || ab.GetCommitsAhead() != 1 || ab.GetCommitsBehind() != 0 {
				t.Errorf("FetchGitAheadBehind (main) = %v, %v; want 1 ahead and 0 behind", ab, err)
			}

			// Push to the default branch, then to main and a new branch by name.
			file := "definitions/" + transport + ".sqlx"
			dataformWrite(ctx, t, c, ws.GetName(), file, "select 3 as x\n")
			if _, err := c.CommitWorkspaceChanges(ctx, &dfpb.CommitWorkspaceChangesRequest{Name: ws.GetName(), Author: author, CommitMessage: transport}); err != nil {
				t.Fatal(err)
			}
			if _, err := c.PushGitCommits(ctx, &dfpb.PushGitCommitsRequest{Name: ws.GetName()}); err != nil {
				t.Fatalf("PushGitCommits (default branch dev): %v", err)
			}
			if !remoteHas("dev", file) || remoteHas("main", file) {
				t.Fatalf("a push without remote_branch: dev has the commit %v, main %v; want dev only", remoteHas("dev", file), remoteHas("main", file))
			}
			if _, err := c.PushGitCommits(ctx, &dfpb.PushGitCommitsRequest{Name: ws.GetName(), RemoteBranch: "main"}); err != nil {
				t.Fatalf("PushGitCommits (main): %v", err)
			}
			if !remoteHas("main", file) {
				t.Fatal("PushGitCommits to main did not reach main")
			}
			if _, err := c.PushGitCommits(ctx, &dfpb.PushGitCommitsRequest{Name: ws.GetName(), RemoteBranch: "release"}); err != nil {
				t.Fatalf("PushGitCommits to a branch the remote does not have: %v", err)
			}
			if br, err := c.FetchRemoteBranches(ctx, &dfpb.FetchRemoteBranchesRequest{Name: repo.GetName()}); err != nil || strings.Join(br.GetBranches(), ",") != "dev,main,release" {
				t.Errorf("FetchRemoteBranches after a push to release = %v, %v", br, err)
			}

			// The repository without default_branch pulls main, and dev
			// by name.
			pw, err := c.CreateWorkspace(ctx, &dfpb.CreateWorkspaceRequest{Parent: plain.GetName(), WorkspaceId: "w"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.PullGitCommits(ctx, &dfpb.PullGitCommitsRequest{Name: pw.GetName(), Author: author}); err != nil {
				t.Fatalf("PullGitCommits (main, default_branch unset): %v", err)
			}
			if !has(pw.GetName(), file) {
				t.Error("a pull of main did not bring the commit pushed to main")
			}
			pd, err := c.CreateWorkspace(ctx, &dfpb.CreateWorkspaceRequest{Parent: plain.GetName(), WorkspaceId: "d"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.PullGitCommits(ctx, &dfpb.PullGitCommitsRequest{Name: pd.GetName(), Author: author, RemoteBranch: "dev"}); err != nil {
				t.Fatalf("PullGitCommits (dev by name): %v", err)
			}
			if !has(pd.GetName(), "dev.sqlx") {
				t.Error("a pull of dev by name did not bring dev.sqlx")
			}

			// Refusals.
			if _, err := c.PullGitCommits(ctx, &dfpb.PullGitCommitsRequest{Name: ws.GetName(), Author: author, RemoteBranch: "bad..name"}); quotaCode(err) != codes.InvalidArgument {
				t.Errorf("PullGitCommits remote_branch bad..name: %v, want INVALID_ARGUMENT", err)
			}
			if _, err := c.PushGitCommits(ctx, &dfpb.PushGitCommitsRequest{Name: ws.GetName(), RemoteBranch: "bad..name"}); quotaCode(err) != codes.InvalidArgument {
				t.Errorf("PushGitCommits remote_branch bad..name: %v, want INVALID_ARGUMENT", err)
			}
			if _, err := c.FetchGitAheadBehind(ctx, &dfpb.FetchGitAheadBehindRequest{Name: ws.GetName(), RemoteBranch: "bad..name"}); quotaCode(err) != codes.InvalidArgument {
				t.Errorf("FetchGitAheadBehind remote_branch bad..name: %v, want INVALID_ARGUMENT", err)
			}
			if _, err := c.PullGitCommits(ctx, &dfpb.PullGitCommitsRequest{Name: ws.GetName(), Author: author, RemoteBranch: "nowhere"}); quotaCode(err) != codes.FailedPrecondition {
				t.Errorf("PullGitCommits of a branch the remote does not have: %v, want FAILED_PRECONDITION", err)
			}

			// Clearing default_branch makes main the default again.
			up, err := c.UpdateRepository(ctx, &dfpb.UpdateRepositoryRequest{Repository: &dfpb.Repository{Name: repo.GetName(),
				GitRemoteSettings: &dfpb.Repository_GitRemoteSettings{Url: url, SshAuthenticationConfig: sshCfg}},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"git_remote_settings"}}})
			if err != nil || up.GetGitRemoteSettings().GetEffectiveDefaultBranch() != "main" {
				t.Errorf("UpdateRepository without default_branch = %v, %v; want effective_default_branch main", up.GetGitRemoteSettings(), err)
			}
		})
	}
}
