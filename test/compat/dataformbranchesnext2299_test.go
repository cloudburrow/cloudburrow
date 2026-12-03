//go:build compat

package compat

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	dfpb "cloud.google.com/go/dataform/apiv1/dataformpb"
	developerconnect "cloud.google.com/go/developerconnect/apiv1"
	dcpb "cloud.google.com/go/developerconnect/apiv1/developerconnectpb"
	"cloud.google.com/go/secretmanager/apiv1/secretmanagerpb"
	securesourcemanager "cloud.google.com/go/securesourcemanager/apiv1"
	ssmpb "cloud.google.com/go/securesourcemanager/apiv1/securesourcemanagerpb"
	"github.com/google/uuid"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/test/fixture/sshgit"
)

// covers: google.cloud.dataform.v1.Dataform/CommitWorkspaceChanges, google.cloud.dataform.v1.Dataform/ResetWorkspaceChanges, google.cloud.dataform.v1.Dataform/PullGitCommits, google.cloud.dataform.v1.Dataform/FetchFileGitStatuses, google.cloud.dataform.v1.Dataform/PushGitCommits
//
// TestDataformCommitPathsAndMergeConflicts2299 (#2299), with
// cloud.google.com/go/dataform over gRPC and REST against a local git
// server (the sshd test fixture), the API under Google's console version
// control (docs.cloud.google.com/dataform/docs/version-control, read
// 2026-12-02): CommitWorkspaceChanges with paths commits only those files
// (New commit's selected files) and without paths every change ("If you
// don't select any files, Dataform commits all local changes");
// ResetWorkspaceChanges with clean discards the rest (Revert to last
// commit); a pull of another user's change to a file the workspace changed
// too leaves the file with Google's conflict markers ("<<<<<<< HEAD") and
// its state HAS_CONFLICTS; a commit of other files while it is in conflict
// is refused; committing the edited file finishes the merge (with the
// pull's other changes, leaving files not chosen uncommitted), and the
// merge pushes.
//
// unverified: google.cloud.dataform.v1.Dataform/PullGitCommits FAILED_PRECONDITION: a pull that meets a merge conflict (the files keep the conflict markers)
// Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/dataform/reference/rest/v1/projects.locations.repositories.workspaces/pull
// unverified: google.cloud.dataform.v1.Dataform/CommitWorkspaceChanges FAILED_PRECONDITION: a commit during a merge that leaves a conflicting file out
// Docs re-read 2026-12-02, still unanswered: https://docs.cloud.google.com/dataform/reference/rest/v1/projects.locations.repositories.workspaces/commit
func TestDataformCommitPathsAndMergeConflicts2299(t *testing.T) {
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
			root := t.TempDir()
			bare := seedTwoBranches(t, root)
			srv := sshgit.Start(t, root)
			host, port, _ := net.SplitHostPort(srv.Addr)
			url := "ssh://git@" + host + ":" + port + "/remote.git"
			secret, err := sm.CreateSecret(ctx, &secretmanagerpb.CreateSecretRequest{Parent: "projects/" + h.Project(), SecretId: "df-conflicts-" + transport + suffix,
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
			repo, err := c.CreateRepository(ctx, &dfpb.CreateRepositoryRequest{Parent: fmt.Sprintf("projects/%s/locations/us-central1", h.Project()),
				RepositoryId: "conflicts" + transport + suffix,
				Repository: &dfpb.Repository{GitRemoteSettings: &dfpb.Repository_GitRemoteSettings{Url: url, DefaultBranch: "main",
					SshAuthenticationConfig: &dfpb.Repository_GitRemoteSettings_SshAuthenticationConfig{UserPrivateKeySecretVersion: version.GetName(), HostPublicKey: srv.HostPub}}}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = c.DeleteRepository(context.Background(), &dfpb.DeleteRepositoryRequest{Name: repo.GetName(), Force: true})
			})
			author := &dfpb.CommitAuthor{Name: "Dev", EmailAddress: "dev@example.com"}
			workspace := func(id string) string {
				t.Helper()
				ws, err := c.CreateWorkspace(ctx, &dfpb.CreateWorkspaceRequest{Parent: repo.GetName(), WorkspaceId: id})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := c.PullGitCommits(ctx, &dfpb.PullGitCommitsRequest{Name: ws.GetName(), Author: author}); err != nil {
					t.Fatalf("PullGitCommits (%s): %v", id, err)
				}
				return ws.GetName()
			}
			uncommitted := func(ws string) map[string]dfpb.FetchFileGitStatusesResponse_UncommittedFileChange_State {
				t.Helper()
				resp, err := c.FetchFileGitStatuses(ctx, &dfpb.FetchFileGitStatusesRequest{Name: ws})
				if err != nil {
					t.Fatal(err)
				}
				out := map[string]dfpb.FetchFileGitStatusesResponse_UncommittedFileChange_State{}
				for _, ch := range resp.GetUncommittedFileChanges() {
					out[ch.GetPath()] = ch.GetState()
				}
				return out
			}
			commit := func(ws, msg string, paths ...string) error {
				_, err := c.CommitWorkspaceChanges(ctx, &dfpb.CommitWorkspaceChangesRequest{Name: ws, Author: author, CommitMessage: msg, Paths: paths})
				return err
			}
			remoteShow := func(spec string) string {
				cmd := exec.Command("git", "show", spec)
				cmd.Dir = bare
				cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
				out, _ := cmd.CombinedOutput()
				return string(out)
			}

			// Selected files only; then Revert to last commit.
			a := workspace("a")
			dataformWrite(ctx, t, c, a, "one.sqlx", "select 1 as one\n")
			dataformWrite(ctx, t, c, a, "two.sqlx", "select 2 as two\n")
			if err := commit(a, "one only", "one.sqlx"); err != nil {
				t.Fatalf("CommitWorkspaceChanges paths [one.sqlx]: %v", err)
			}
			if got := uncommitted(a); len(got) != 1 || got["two.sqlx"] != dfpb.FetchFileGitStatusesResponse_UncommittedFileChange_ADDED {
				t.Errorf("after committing one.sqlx alone, uncommitted = %v", got)
			}
			if _, err := c.ResetWorkspaceChanges(ctx, &dfpb.ResetWorkspaceChangesRequest{Name: a, Clean: true}); err != nil {
				t.Fatal(err)
			}
			if got := uncommitted(a); len(got) != 0 {
				t.Errorf("after ResetWorkspaceChanges, uncommitted = %v", got)
			}
			if _, err := c.PushGitCommits(ctx, &dfpb.PushGitCommitsRequest{Name: a}); err != nil {
				t.Fatal(err)
			}

			// b and a both change main.sqlx; a pushes first.
			b := workspace("b")
			dataformWrite(ctx, t, c, b, "main.sqlx", "select 1 as theirs\n")
			if err := commit(b, "b's"); err != nil {
				t.Fatal(err)
			}
			dataformWrite(ctx, t, c, a, "main.sqlx", "select 1 as ours\n")
			dataformWrite(ctx, t, c, a, "a.sqlx", "select 3 as a\n")
			if err := commit(a, "a's"); err != nil { // no paths: every change
				t.Fatal(err)
			}
			if got := uncommitted(a); len(got) != 0 {
				t.Errorf("a commit without paths left %v", got)
			}
			if _, err := c.PushGitCommits(ctx, &dfpb.PushGitCommitsRequest{Name: a}); err != nil {
				t.Fatal(err)
			}

			// b's pull meets the conflict.
			if _, err := c.PullGitCommits(ctx, &dfpb.PullGitCommitsRequest{Name: b, Author: author}); quotaCode(err) != codes.FailedPrecondition ||
				!strings.Contains(strings.ToLower(err.Error()), "conflict") {
				t.Fatalf("PullGitCommits meeting a conflict: %v; want FAILED_PRECONDITION naming it", err)
			}
			got := uncommitted(b)
			if got["main.sqlx"] != dfpb.FetchFileGitStatusesResponse_UncommittedFileChange_HAS_CONFLICTS {
				t.Fatalf("after the conflicting pull, uncommitted = %v; want main.sqlx HAS_CONFLICTS", got)
			}
			rf, err := c.ReadFile(ctx, &dfpb.ReadFileRequest{Workspace: b, Path: "main.sqlx"})
			if err != nil || !strings.Contains(string(rf.GetFileContents()), "<<<<<<< HEAD") || !strings.Contains(string(rf.GetFileContents()), "as ours") ||
				!strings.Contains(string(rf.GetFileContents()), "as theirs") {
				t.Fatalf("the conflicting file reads %q, %v", rf.GetFileContents(), err)
			}
			// Another file committed alone while main.sqlx is in conflict
			// is refused.
			dataformWrite(ctx, t, c, b, "later.sqlx", "select 4 as later\n")
			if err := commit(b, "later", "later.sqlx"); quotaCode(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "main.sqlx") {
				t.Errorf("a commit leaving the conflicting file out: %v; want FAILED_PRECONDITION naming main.sqlx", err)
			}
			// Edit the file and commit it: the merge, with a's a.sqlx.
			dataformWrite(ctx, t, c, b, "main.sqlx", "select 1 as resolved\n")
			if err := commit(b, "resolve", "main.sqlx"); err != nil {
				t.Fatalf("committing the resolved file during the merge: %v", err)
			}
			if got := uncommitted(b); len(got) != 1 || got["later.sqlx"] == 0 {
				t.Errorf("after the merge commit, uncommitted = %v; want later.sqlx only", got)
			}
			if _, err := c.PushGitCommits(ctx, &dfpb.PushGitCommitsRequest{Name: b}); err != nil {
				t.Fatalf("PushGitCommits after the merge: %v", err)
			}
			if got := remoteShow("main:main.sqlx"); got != "select 1 as resolved\n" {
				t.Errorf("the remote's main.sqlx = %q", got)
			}
			if got := remoteShow("main:a.sqlx"); got != "select 3 as a\n" {
				t.Errorf("the merge lost a's a.sqlx: %q", got)
			}
			if strings.Contains(remoteShow("main:later.sqlx"), "select 4 as later") {
				t.Error("the merge committed later.sqlx, which was not chosen")
			}
			if ab, err := c.FetchGitAheadBehind(ctx, &dfpb.FetchGitAheadBehindRequest{Name: b}); err != nil || ab.GetCommitsAhead() != 0 || ab.GetCommitsBehind() != 0 {
				t.Errorf("after the push, FetchGitAheadBehind = %v, %v", ab, err)
			}
		})
	}
}

// covers: google.cloud.developerconnect.v1.DeveloperConnect/FetchGitRefs, google.cloud.developerconnect.v1.DeveloperConnect/FetchLinkableGitRepositories, google.cloud.dataform.v1.Dataform/FetchRemoteBranches, google.cloud.dataform.v1.Dataform/UpdateRepository
//
// TestDataformDeveloperConnectBranchChoice2299 (#2299): the calls behind
// the console's Developer Connect choice (docs.cloud.google.com/dataform/docs/connect-repository:
// "select your remote repository and the default branch"), with the
// official Dataform, Developer Connect and Secure Source Manager clients:
// FetchLinkableGitRepositories offers the instance's repository; a
// Dataform repository on its git repository link pushes main and dev; the
// link's FetchGitRefs (BRANCH) lists them as Dataform's FetchRemoteBranches
// does; choosing dev as the default branch (UpdateRepository, the link
// kept) makes a new workspace's pull, push and ahead/behind use dev
// through the link's token.
func TestDataformDeveloperConnectBranchChoice2299(t *testing.T) {
	h := New(t)
	clients := dataformClients(t, h)
	_ = runClient(t, h) // skips without CLOUDBURROW_TEST_RUN
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	t.Cleanup(cancel)
	ssm, err := securesourcemanager.NewClient(ctx, runClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ssm.Close() })
	dc, err := developerconnect.NewClient(ctx, runClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dc.Close() })
	parent := runParent(h)
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	iop, err := ssm.CreateInstance(ctx, &ssmpb.CreateInstanceRequest{Parent: parent, InstanceId: "dcb-" + suffix})
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	inst, err := iop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := ssm.DeleteInstance(context.Background(), &ssmpb.DeleteInstanceRequest{Name: inst.GetName(), Force: true}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	rop, err := ssm.CreateRepository(ctx, &ssmpb.CreateRepositoryRequest{Parent: parent, RepositoryId: "dcbr-" + suffix,
		Repository: &ssmpb.Repository{Instance: inst.GetName()}})
	if err != nil {
		t.Fatalf("CreateRepository (Secure Source Manager): %v", err)
	}
	remote, err := rop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	cop, err := dc.CreateConnection(ctx, &dcpb.CreateConnectionRequest{Parent: parent, ConnectionId: "dfb-" + suffix,
		Connection: &dcpb.Connection{ConnectionConfig: &dcpb.Connection_SecureSourceManagerInstanceConfig{
			SecureSourceManagerInstanceConfig: &dcpb.SecureSourceManagerInstanceConfig{Instance: inst.GetName()}}}})
	if err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}
	conn, err := cop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := dc.DeleteConnection(context.Background(), &dcpb.DeleteConnectionRequest{Name: conn.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	// Link new repository's list: the instance's repository.
	var linkable []string
	it := dc.FetchLinkableGitRepositories(ctx, &dcpb.FetchLinkableGitRepositoriesRequest{Connection: conn.GetName()})
	for {
		r, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("FetchLinkableGitRepositories: %v", err)
		}
		linkable = append(linkable, r.GetCloneUri())
	}
	if !slices.Contains(linkable, remote.GetUris().GetGitHttps()) {
		t.Fatalf("FetchLinkableGitRepositories = %v; want %s", linkable, remote.GetUris().GetGitHttps())
	}
	lop, err := dc.CreateGitRepositoryLink(ctx, &dcpb.CreateGitRepositoryLinkRequest{Parent: conn.GetName(), GitRepositoryLinkId: "branches",
		GitRepositoryLink: &dcpb.GitRepositoryLink{CloneUri: remote.GetUris().GetGitHttps()}})
	if err != nil {
		t.Fatalf("CreateGitRepositoryLink: %v", err)
	}
	link, err := lop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := dc.DeleteGitRepositoryLink(context.Background(), &dcpb.DeleteGitRepositoryLinkRequest{Name: link.GetName()}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	refs := func() []string {
		t.Helper()
		var out []string
		it := dc.FetchGitRefs(ctx, &dcpb.FetchGitRefsRequest{GitRepositoryLink: link.GetName(), RefType: dcpb.FetchGitRefsRequest_BRANCH})
		for {
			r, err := it.Next()
			if err == iterator.Done {
				return out
			}
			if err != nil {
				t.Fatalf("FetchGitRefs: %v", err)
			}
			out = append(out, r)
		}
	}
	if got := refs(); len(got) != 0 {
		t.Fatalf("an empty repository's branches = %v", got)
	}
	dfParent := fmt.Sprintf("projects/%s/locations/us-central1", h.Project())
	name := link.GetName()
	author := &dfpb.CommitAuthor{Name: "Dev", EmailAddress: "dev@example.com"}
	for i, transport := range []string{"grpc", "rest"} {
		c := clients[transport]
		t.Run(transport, func(t *testing.T) {
			repo, err := c.CreateRepository(ctx, &dfpb.CreateRepositoryRequest{Parent: dfParent, RepositoryId: "dcbranch" + transport + suffix,
				Repository: &dfpb.Repository{GitRemoteSettings: &dfpb.Repository_GitRemoteSettings{Url: remote.GetUris().GetGitHttps(), DefaultBranch: "main",
					GitRepositoryLink: &name}}})
			if err != nil {
				t.Fatalf("CreateRepository on the link: %v", err)
			}
			t.Cleanup(func() {
				_ = c.DeleteRepository(context.Background(), &dfpb.DeleteRepositoryRequest{Name: repo.GetName(), Force: true})
			})
			ws, err := c.CreateWorkspace(ctx, &dfpb.CreateWorkspaceRequest{Parent: repo.GetName(), WorkspaceId: "w"})
			if err != nil {
				t.Fatal(err)
			}
			if i == 0 {
				// The first transport seeds main and dev.
				dataformWrite(ctx, t, c, ws.GetName(), "main.sqlx", "select 1 as m\n")
				if _, err := c.CommitWorkspaceChanges(ctx, &dfpb.CommitWorkspaceChangesRequest{Name: ws.GetName(), Author: author, CommitMessage: "main"}); err != nil {
					t.Fatal(err)
				}
				if _, err := c.PushGitCommits(ctx, &dfpb.PushGitCommitsRequest{Name: ws.GetName()}); err != nil {
					t.Fatalf("PushGitCommits (main) through the link: %v", err)
				}
				dataformWrite(ctx, t, c, ws.GetName(), "dev.sqlx", "select 2 as d\n")
				if _, err := c.CommitWorkspaceChanges(ctx, &dfpb.CommitWorkspaceChangesRequest{Name: ws.GetName(), Author: author, CommitMessage: "dev"}); err != nil {
					t.Fatal(err)
				}
				if _, err := c.PushGitCommits(ctx, &dfpb.PushGitCommitsRequest{Name: ws.GetName(), RemoteBranch: "dev"}); err != nil {
					t.Fatalf("PushGitCommits (dev) through the link: %v", err)
				}
			}
			// The branches to choose from, by Developer Connect and by
			// Dataform.
			if got := refs(); !slices.Equal(got, []string{"dev", "main"}) {
				t.Errorf("FetchGitRefs BRANCH = %v; want [dev main]", got)
			}
			br, err := c.FetchRemoteBranches(ctx, &dfpb.FetchRemoteBranchesRequest{Name: repo.GetName()})
			if err != nil || !slices.Equal(br.GetBranches(), []string{"dev", "main"}) {
				t.Errorf("FetchRemoteBranches = %v, %v; want [dev main]", br, err)
			}
			// dev chosen, the link kept.
			up, err := c.UpdateRepository(ctx, &dfpb.UpdateRepositoryRequest{Repository: &dfpb.Repository{Name: repo.GetName(),
				GitRemoteSettings: &dfpb.Repository_GitRemoteSettings{Url: remote.GetUris().GetGitHttps(), DefaultBranch: "dev", GitRepositoryLink: &name}},
				UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"git_remote_settings"}}})
			if err != nil || up.GetGitRemoteSettings().GetEffectiveDefaultBranch() != "dev" || up.GetGitRemoteSettings().GetGitRepositoryLink() != name {
				t.Fatalf("UpdateRepository default_branch dev = %v, %v", up.GetGitRemoteSettings(), err)
			}
			nw, err := c.CreateWorkspace(ctx, &dfpb.CreateWorkspaceRequest{Parent: repo.GetName(), WorkspaceId: "d"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.PullGitCommits(ctx, &dfpb.PullGitCommitsRequest{Name: nw.GetName(), Author: author}); err != nil {
				t.Fatalf("PullGitCommits (dev) through the link: %v", err)
			}
			if _, err := c.ReadFile(ctx, &dfpb.ReadFileRequest{Workspace: nw.GetName(), Path: "dev.sqlx"}); err != nil {
				t.Errorf("a pull of the default branch dev lacks dev.sqlx: %v", err)
			}
			if ab, err := c.FetchGitAheadBehind(ctx, &dfpb.FetchGitAheadBehindRequest{Name: nw.GetName()}); err != nil || ab.GetCommitsAhead() != 0 || ab.GetCommitsBehind() != 0 {
				t.Errorf("FetchGitAheadBehind (dev) = %v, %v", ab, err)
			}
			file := transport + ".sqlx"
			dataformWrite(ctx, t, c, nw.GetName(), file, "select 5 as t\n")
			if _, err := c.CommitWorkspaceChanges(ctx, &dfpb.CommitWorkspaceChangesRequest{Name: nw.GetName(), Author: author, CommitMessage: transport}); err != nil {
				t.Fatal(err)
			}
			if _, err := c.PushGitCommits(ctx, &dfpb.PushGitCommitsRequest{Name: nw.GetName()}); err != nil {
				t.Fatalf("PushGitCommits (default branch dev) through the link: %v", err)
			}
			if ab, err := c.FetchGitAheadBehind(ctx, &dfpb.FetchGitAheadBehindRequest{Name: nw.GetName(), RemoteBranch: "main"}); err != nil || ab.GetCommitsAhead() < 2 {
				t.Errorf("FetchGitAheadBehind against main = %v, %v; want dev's commits ahead of main", ab, err)
			}
		})
	}
}
