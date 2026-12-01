package dataform

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	dataform "cloud.google.com/go/dataform/apiv1"
	dfpb "cloud.google.com/go/dataform/apiv1/dataformpb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// localGitRemote is a git smart-HTTP server (git http-backend) at a
// Secure Source Manager-shaped path, /sourcemanager/git/p/l/r.git, whose
// bare repository has the branches main (one file) and dev (main plus a
// second file). It returns the server's base URL, the repository's URL
// and its directory.
func localGitRemote(t *testing.T) (base, url, bare string) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	root := t.TempDir()
	bare = filepath.Join(root, "p", "l", "r.git")
	run := func(dir string, args ...string) string {
		t.Helper()
		out, err := gitCmd(context.Background(), dir, []string{"user.name=Seed", "user.email=seed@example.com"}, args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(out)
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

	h := &cgi.Handler{Path: git, Args: []string{"http-backend"}, Env: []string{
		"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null"}}
	mux := http.NewServeMux()
	mux.Handle("/sourcemanager/git/", http.StripPrefix("/sourcemanager/git", h))
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	return hs.URL, hs.URL + "/sourcemanager/git/p/l/r.git", bare
}

// clientCode is the canonical code of a client error: over gRPC its
// status, over REST the error body's status ("FAILED_PRECONDITION"), which
// says what the HTTP code (400 for both it and INVALID_ARGUMENT) does not.
func clientCode(err error) codes.Code {
	var he *googleapi.Error
	if errors.As(err, &he) {
		var body struct {
			Error struct {
				Status string `json:"status"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(he.Body), &body) == nil {
			for c := codes.OK; c <= codes.Unauthenticated; c++ {
				if strings.EqualFold(strings.ReplaceAll(c.String(), "_", ""), strings.ReplaceAll(body.Error.Status, "_", "")) {
					return c
				}
			}
		}
		return codes.Unknown
	}
	return status.Code(err)
}

func v1Clients(t *testing.T, s *Server) map[string]*dataform.Client {
	t.Helper()
	ctx := context.Background()
	lis := bufconn.Listen(1 << 20)
	g := grpc.NewServer()
	s.Register(g)
	go func() { _ = g.Serve(lis) }()
	t.Cleanup(g.Stop)
	gc, err := dataform.NewClient(ctx, option.WithEndpoint("bufnet"), option.WithoutAuthentication(),
		option.WithGRPCDialOption(grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() })),
		option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials())))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gc.Close() })
	hs := httptest.NewServer(NewRESTHandler(s))
	t.Cleanup(hs.Close)
	rc, err := dataform.NewRESTClient(ctx, option.WithEndpoint(hs.URL), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rc.Close() })
	return map[string]*dataform.Client{"grpc": gc, "rest": rc}
}

// TestRemoteBranches (#2299): GitRemoteSettings.default_branch is optional
// ("If not set, `main` will be used") and effective_default_branch says
// which; PullGitCommits, PushGitCommits and FetchGitAheadBehind without
// remote_branch use the repository's default branch, and with it the
// named branch; FetchRemoteBranches lists the remote's branches; a
// remote_branch git cannot name is INVALID_ARGUMENT, one the remote does
// not have FAILED_PRECONDITION on pull.
func TestRemoteBranches(t *testing.T) {
	for _, transport := range []string{"grpc", "rest"} {
		t.Run(transport, func(t *testing.T) {
			// Each transport has its own remote, so each starts from main
			// and dev as seeded.
			base, url, bare := localGitRemote(t)
			s, err := NewServer(Options{DataDir: t.TempDir(), GitBase: func() string { return base }})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			c := v1Clients(t, s)[transport]
			remoteFile := func(branch, path string) string {
				out, err := gitCmd(context.Background(), bare, nil, "show", branch+":"+path)
				if err != nil {
					return ""
				}
				return out
			}
			ctx := context.Background()
			parent := "projects/p" + transport + "/locations/us-central1"
			// No default_branch: main.
			plain, err := c.CreateRepository(ctx, &dfpb.CreateRepositoryRequest{Parent: parent, RepositoryId: "plain",
				Repository: &dfpb.Repository{GitRemoteSettings: &dfpb.Repository_GitRemoteSettings{Url: url}}})
			if err != nil {
				t.Fatalf("CreateRepository without default_branch: %v", err)
			}
			if gr := plain.GetGitRemoteSettings(); gr.GetDefaultBranch() != "" || gr.GetEffectiveDefaultBranch() != "main" {
				t.Errorf("without default_branch: default %q, effective %q; want \"\", main", gr.GetDefaultBranch(), gr.GetEffectiveDefaultBranch())
			}
			repo, err := c.CreateRepository(ctx, &dfpb.CreateRepositoryRequest{Parent: parent, RepositoryId: "dev",
				Repository: &dfpb.Repository{GitRemoteSettings: &dfpb.Repository_GitRemoteSettings{Url: url, DefaultBranch: "dev"}}})
			if err != nil {
				t.Fatal(err)
			}
			if got := repo.GetGitRemoteSettings().GetEffectiveDefaultBranch(); got != "dev" {
				t.Errorf("effective_default_branch = %q, want dev", got)
			}
			br, err := c.FetchRemoteBranches(ctx, &dfpb.FetchRemoteBranchesRequest{Name: repo.GetName()})
			if err != nil || strings.Join(br.GetBranches(), ",") != "dev,main" {
				t.Fatalf("FetchRemoteBranches = %v, %v; want [dev main]", br, err)
			}

			author := &dfpb.CommitAuthor{Name: "A", EmailAddress: "a@example.com"}
			ws, err := c.CreateWorkspace(ctx, &dfpb.CreateWorkspaceRequest{Parent: repo.GetName(), WorkspaceId: "w"})
			if err != nil {
				t.Fatal(err)
			}
			read := func(path string) string {
				r, err := c.ReadFile(ctx, &dfpb.ReadFileRequest{Workspace: ws.GetName(), Path: path})
				if err != nil {
					return ""
				}
				return string(r.GetFileContents())
			}
			// The default branch: dev, with both files.
			if _, err := c.PullGitCommits(ctx, &dfpb.PullGitCommitsRequest{Name: ws.GetName(), Author: author}); err != nil {
				t.Fatalf("PullGitCommits (default branch): %v", err)
			}
			if read("dev.sqlx") == "" || read("main.sqlx") == "" {
				t.Fatalf("after a pull of the default branch dev: dev.sqlx %q, main.sqlx %q", read("dev.sqlx"), read("main.sqlx"))
			}
			ab, err := c.FetchGitAheadBehind(ctx, &dfpb.FetchGitAheadBehindRequest{Name: ws.GetName()})
			if err != nil || ab.GetCommitsAhead() != 0 || ab.GetCommitsBehind() != 0 {
				t.Errorf("FetchGitAheadBehind (dev) = %v, %v; want 0, 0", ab, err)
			}
			ab, err = c.FetchGitAheadBehind(ctx, &dfpb.FetchGitAheadBehindRequest{Name: ws.GetName(), RemoteBranch: "main"})
			if err != nil || ab.GetCommitsAhead() != 1 || ab.GetCommitsBehind() != 0 {
				t.Errorf("FetchGitAheadBehind (main) = %v, %v; want 1 ahead, 0 behind", ab, err)
			}

			// A commit pushed to the default branch, then to main by name.
			file := "definitions/" + transport + ".sqlx"
			if _, err := c.WriteFile(ctx, &dfpb.WriteFileRequest{Workspace: ws.GetName(), Path: file, Contents: []byte("select 3 as x\n")}); err != nil {
				t.Fatal(err)
			}
			if _, err := c.CommitWorkspaceChanges(ctx, &dfpb.CommitWorkspaceChangesRequest{Name: ws.GetName(), Author: author, CommitMessage: transport}); err != nil {
				t.Fatal(err)
			}
			if _, err := c.PushGitCommits(ctx, &dfpb.PushGitCommitsRequest{Name: ws.GetName()}); err != nil {
				t.Fatalf("PushGitCommits (default branch): %v", err)
			}
			if remoteFile("dev", file) == "" || remoteFile("main", file) != "" {
				t.Fatalf("a push without remote_branch reached dev %v and main %v; want dev only", remoteFile("dev", file) != "", remoteFile("main", file) != "")
			}
			if _, err := c.PushGitCommits(ctx, &dfpb.PushGitCommitsRequest{Name: ws.GetName(), RemoteBranch: "main"}); err != nil {
				t.Fatalf("PushGitCommits (main): %v", err)
			}
			if remoteFile("main", file) == "" || remoteFile("main", "dev.sqlx") == "" {
				t.Fatal("a push to main did not reach main")
			}

			// A workspace of the repository without default_branch pulls
			// main, and pulls dev by name.
			pw, err := c.CreateWorkspace(ctx, &dfpb.CreateWorkspaceRequest{Parent: plain.GetName(), WorkspaceId: "w"})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.PullGitCommits(ctx, &dfpb.PullGitCommitsRequest{Name: pw.GetName(), Author: author}); err != nil {
				t.Fatalf("PullGitCommits (main, the unset default): %v", err)
			}
			if _, err := c.ReadFile(ctx, &dfpb.ReadFileRequest{Workspace: pw.GetName(), Path: file}); err != nil {
				t.Errorf("after a pull of main: %v", err)
			}

			// Refusals.
			for _, bad := range []string{"bad..name", "-x", "a b", "x:refs/heads/y"} {
				if _, err := c.PullGitCommits(ctx, &dfpb.PullGitCommitsRequest{Name: ws.GetName(), Author: author, RemoteBranch: bad}); clientCode(err) != codes.InvalidArgument {
					t.Errorf("PullGitCommits remote_branch %q: %v, want INVALID_ARGUMENT", bad, err)
				}
				if _, err := c.PushGitCommits(ctx, &dfpb.PushGitCommitsRequest{Name: ws.GetName(), RemoteBranch: bad}); clientCode(err) != codes.InvalidArgument {
					t.Errorf("PushGitCommits remote_branch %q: %v, want INVALID_ARGUMENT", bad, err)
				}
				if _, err := c.FetchGitAheadBehind(ctx, &dfpb.FetchGitAheadBehindRequest{Name: ws.GetName(), RemoteBranch: bad}); clientCode(err) != codes.InvalidArgument {
					t.Errorf("FetchGitAheadBehind remote_branch %q: %v, want INVALID_ARGUMENT", bad, err)
				}
			}
			if _, err := c.PullGitCommits(ctx, &dfpb.PullGitCommitsRequest{Name: ws.GetName(), Author: author, RemoteBranch: "nowhere"}); clientCode(err) != codes.FailedPrecondition {
				t.Errorf("PullGitCommits of a branch the remote does not have: %v, want FAILED_PRECONDITION", err)
			}

			// Clearing default_branch makes main the default again.
			up, err := c.UpdateRepository(ctx, &dfpb.UpdateRepositoryRequest{Repository: &dfpb.Repository{Name: repo.GetName(),
				GitRemoteSettings: &dfpb.Repository_GitRemoteSettings{Url: url}}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"git_remote_settings"}}})
			if err != nil || up.GetGitRemoteSettings().GetEffectiveDefaultBranch() != "main" {
				t.Errorf("UpdateRepository without default_branch = %v, %v; want effective main", up.GetGitRemoteSettings(), err)
			}
		})
	}
}
