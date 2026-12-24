package run

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dcpb "cloud.google.com/go/developerconnect/apiv1/developerconnectpb"
	ssmpb "cloud.google.com/go/securesourcemanager/apiv1/securesourcemanagerpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestDeveloperConnectLinkSCM2771 (#2771): a link's pull request, commit,
// diff and blame methods act on its Secure Source Manager repository: a
// pull request opened through the link is the repository's, is read,
// listed by state, modified, commented on and closed; commits are read
// with their files and filtered patches, listed and diffed; a file is
// blamed by line range; and the documented refusals hold.
func TestDeveloperConnectLinkSCM2771(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	if err := UseSourceManagerRoot(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	s := NewServer(&Knative{}, "t", time.Minute)
	var srv *httptest.Server
	m := s.SecureSourceManager(func() string { return srv.URL })
	srv = httptest.NewServer(SourceManagerHandlerOr(m, nil, func(g grpc.ServiceRegistrar) { m.Register(g) }, nil))
	defer srv.Close()
	d := s.DeveloperConnect()
	ctx := context.Background()
	parent := "projects/dc-scm/locations/us-central1"
	if _, err := m.CreateInstance(ctx, &ssmpb.CreateInstanceRequest{Parent: parent, InstanceId: "i"}); err != nil {
		t.Fatal(err)
	}
	op, err := m.CreateRepository(ctx, &ssmpb.CreateRepositoryRequest{Parent: parent, RepositoryId: "r",
		Repository: &ssmpb.Repository{Instance: parent + "/instances/i"}})
	repo := opResult(t, op, err, &ssmpb.Repository{})

	work := t.TempDir()
	must := func(args ...string) string {
		t.Helper()
		out, err := withGitCredential(exec.Command("git", append([]string{"-C", work, "-c", "user.name=Ada", "-c", "user.email=ada@example.com"}, args...)...)).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(name, body string) {
		t.Helper()
		_ = os.MkdirAll(filepath.Dir(filepath.Join(work, name)), 0o755)
		if err := os.WriteFile(filepath.Join(work, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	must("clone", "--quiet", repo.GetUris().GetGitHttps(), ".")
	must("checkout", "--quiet", "-b", "main")
	write("README.md", "one\ntwo\n")
	write("src/a.go", "package a\n")
	must("add", ".")
	must("commit", "--quiet", "-m", "first")
	first := must("rev-parse", "HEAD")
	must("push", "--quiet", "origin", "main")
	must("checkout", "--quiet", "-b", "feature")
	write("README.md", "one\ntwo\nthree\n")
	write("docs/b.md", "b\n")
	must("rm", "--quiet", "src/a.go")
	must("add", ".")
	must("commit", "--quiet", "-m", "second\n\nbody")
	second := must("rev-parse", "HEAD")
	must("push", "--quiet", "origin", "feature")

	cop, err := d.CreateConnection(ctx, &dcpb.CreateConnectionRequest{Parent: parent, ConnectionId: "c", Connection: &dcpb.Connection{
		ConnectionConfig: &dcpb.Connection_SecureSourceManagerInstanceConfig{SecureSourceManagerInstanceConfig: &dcpb.SecureSourceManagerInstanceConfig{Instance: parent + "/instances/i"}}}})
	if err != nil || cop.GetError() != nil {
		t.Fatal(err, cop.GetError())
	}
	lop, err := d.CreateGitRepositoryLink(ctx, &dcpb.CreateGitRepositoryLinkRequest{Parent: parent + "/connections/c", GitRepositoryLinkId: "l",
		GitRepositoryLink: &dcpb.GitRepositoryLink{CloneUri: repo.GetUris().GetGitHttps()}})
	if err != nil || lop.GetError() != nil {
		t.Fatal(err, lop.GetError())
	}
	link := parent + "/connections/c/gitRepositoryLinks/l"
	// The package's state is shared: leave no pull request or comment for
	// the Secure Source Manager tests that count them.
	t.Cleanup(func() {
		_, _ = d.DeleteGitRepositoryLink(ctx, &dcpb.DeleteGitRepositoryLinkRequest{Name: link})
		_, _ = d.DeleteConnection(ctx, &dcpb.DeleteConnectionRequest{Name: parent + "/connections/c"})
		_, _ = m.DeleteRepository(ctx, &ssmpb.DeleteRepositoryRequest{Name: repo.GetName()})
	})

	// Pull requests.
	if _, err := d.OpenGitRepositoryLinkPullRequest(ctx, &dcpb.OpenGitRepositoryLinkPullRequestRequest{Name: link,
		PullRequest: &dcpb.PullRequest{Title: "t", HeadRef: "feature"}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("open without base_ref: %v", err)
	}
	if _, err := d.OpenGitRepositoryLinkPullRequest(ctx, &dcpb.OpenGitRepositoryLinkPullRequestRequest{Name: link + "x",
		PullRequest: &dcpb.PullRequest{Title: "t", HeadRef: "feature", BaseRef: "main"}}); status.Code(err) != codes.NotFound {
		t.Errorf("open on a missing link: %v", err)
	}
	pr, err := d.OpenGitRepositoryLinkPullRequest(ctx, &dcpb.OpenGitRepositoryLinkPullRequestRequest{Name: link,
		PullRequest: &dcpb.PullRequest{Title: "Add three", Body: "b", HeadRef: "feature", BaseRef: "main"}})
	if err != nil {
		t.Fatal(err)
	}
	if pr.GetId() != "1" || pr.GetState() != dcpb.PullRequest_OPEN || pr.GetMergeability() != dcpb.PullRequest_MERGEABLE ||
		pr.GetHeadRef() != "feature" || pr.GetBaseRef() != "main" || pr.GetAuthor() == "" || pr.GetCreateTime() == nil {
		t.Errorf("opened: %v", pr)
	}
	if got, err := m.GetPullRequest(ctx, &ssmpb.GetPullRequestRequest{Name: repo.GetName() + "/pullRequests/1"}); err != nil || got.GetTitle() != "Add three" {
		t.Errorf("the repository's pull request: %v %v", got, err)
	}
	if got, err := d.FetchGitRepositoryLinkPullRequest(ctx, &dcpb.FetchGitRepositoryLinkPullRequestRequest{Name: link, PullRequestId: "1"}); err != nil || got.GetTitle() != "Add three" {
		t.Errorf("fetch: %v %v", got, err)
	}
	if _, err := d.FetchGitRepositoryLinkPullRequest(ctx, &dcpb.FetchGitRepositoryLinkPullRequestRequest{Name: link, PullRequestId: "9"}); status.Code(err) != codes.NotFound {
		t.Errorf("fetch a missing pull request: %v", err)
	}
	list := func(filter string) []*dcpb.PullRequest {
		t.Helper()
		r, err := d.FetchGitRepositoryLinkPullRequestList(ctx, &dcpb.FetchGitRepositoryLinkPullRequestListRequest{Name: link, Filter: filter})
		if err != nil {
			t.Fatalf("list %q: %v", filter, err)
		}
		return r.GetPullRequests()
	}
	if got := list(""); len(got) != 1 || got[0].GetId() != "1" {
		t.Errorf("open pull requests: %v", got)
	}
	for _, f := range []string{`state = "DECLINED"`, `title = "x"`, `state = "OPEN" AND state = "CLOSED"`} {
		if _, err := d.FetchGitRepositoryLinkPullRequestList(ctx, &dcpb.FetchGitRepositoryLinkPullRequestListRequest{Name: link, Filter: f}); status.Code(err) != codes.InvalidArgument {
			t.Errorf("filter %q: %v", f, err)
		}
	}
	c, err := d.AddGitRepositoryLinkPullRequestComment(ctx, &dcpb.AddGitRepositoryLinkPullRequestCommentRequest{Name: link, PullRequestId: "1",
		Comment: &dcpb.PullRequestComment{Body: "LGTM"}})
	if err != nil || c.GetId() == "" || c.GetBody() != "LGTM" || c.GetAuthor() == "" {
		t.Errorf("comment: %v %v", c, err)
	}
	if _, err := d.AddGitRepositoryLinkPullRequestComment(ctx, &dcpb.AddGitRepositoryLinkPullRequestCommentRequest{Name: link, PullRequestId: "1",
		Comment: &dcpb.PullRequestComment{}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("an empty comment: %v", err)
	}
	rc, err := d.AddGitRepositoryLinkPullRequestReviewComment(ctx, &dcpb.AddGitRepositoryLinkPullRequestReviewCommentRequest{Name: link, PullRequestId: "1",
		Comment: &dcpb.PullRequestReviewComment{Body: "why?", Path: "README.md", LastLine: 3}})
	if err != nil || rc.GetSide() != dcpb.PullRequestReviewComment_HEAD || rc.GetCommitId() != second || rc.GetLastLine() != 3 {
		t.Errorf("review comment: %v %v", rc, err)
	}
	if _, err := d.AddGitRepositoryLinkPullRequestReviewComment(ctx, &dcpb.AddGitRepositoryLinkPullRequestReviewCommentRequest{Name: link, PullRequestId: "1",
		Comment: &dcpb.PullRequestReviewComment{Body: "x", Path: "nope.md", LastLine: 1}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a review comment on an unchanged file: %v", err)
	}
	if _, err := d.AddGitRepositoryLinkPullRequestReviewComment(ctx, &dcpb.AddGitRepositoryLinkPullRequestReviewCommentRequest{Name: link, PullRequestId: "1",
		Comment: &dcpb.PullRequestReviewComment{Body: "x", Path: "README.md"}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a review comment without last_line: %v", err)
	}
	mod, err := d.ModifyGitRepositoryLinkPullRequest(ctx, &dcpb.ModifyGitRepositoryLinkPullRequestRequest{Name: link, PullRequestId: "1",
		Title: "Add line three", State: dcpb.ModifyGitRepositoryLinkPullRequestRequest_CLOSED})
	if err != nil || mod.GetTitle() != "Add line three" || mod.GetState() != dcpb.PullRequest_CLOSED || mod.GetCloseTime() == nil {
		t.Errorf("modify: %v %v", mod, err)
	}
	if got := list(`state = "CLOSED"`); len(got) != 1 {
		t.Errorf("closed pull requests: %v", got)
	}
	if got := list(""); len(got) != 0 {
		t.Errorf("open pull requests after closing: %v", got)
	}
	if mod, err = d.ModifyGitRepositoryLinkPullRequest(ctx, &dcpb.ModifyGitRepositoryLinkPullRequestRequest{Name: link, PullRequestId: "1",
		State: dcpb.ModifyGitRepositoryLinkPullRequestRequest_OPEN}); err != nil || mod.GetState() != dcpb.PullRequest_OPEN || mod.GetCloseTime() != nil {
		t.Errorf("reopen: %v %v", mod, err)
	}

	// Commits.
	fc, err := d.FetchGitRepositoryLinkCommit(ctx, &dcpb.FetchGitRepositoryLinkCommitRequest{Name: link, CommitSha: "feature", PathFilters: []string{"docs/**"}})
	if err != nil {
		t.Fatal(err)
	}
	if fc.GetCommit().GetSha() != second || fc.GetCommit().GetAuthor() != "Ada" || fc.GetCommit().GetAuthorEmail() != "ada@example.com" ||
		fc.GetCommit().GetMessage() != "second\n\nbody" || fc.GetCommit().GetCommitTime() == nil {
		t.Errorf("commit: %v", fc.GetCommit())
	}
	st := map[string]string{}
	for _, f := range fc.GetFiles() {
		st[f.GetPath()] = f.GetStatus()
		if (f.GetPatch() != "") != (f.GetPath() == "docs/b.md") {
			t.Errorf("%s's patch: %q", f.GetPath(), f.GetPatch())
		}
	}
	if st["README.md"] != "MODIFIED" || st["docs/b.md"] != "ADDED" || st["src/a.go"] != "REMOVED" {
		t.Errorf("files: %v", st)
	}
	if b, err := d.FetchGitRepositoryLinkCommit(ctx, &dcpb.FetchGitRepositoryLinkCommitRequest{Name: link, CommitSha: first, View: dcpb.CommitView_BASIC}); err != nil || len(b.GetFiles()) != 0 {
		t.Errorf("BASIC view: %v %v", b, err)
	}
	if root, err := d.FetchGitRepositoryLinkCommit(ctx, &dcpb.FetchGitRepositoryLinkCommitRequest{Name: link, CommitSha: first, PathFilters: []string{"**"}}); err != nil ||
		len(root.GetFiles()) != 2 || !strings.HasPrefix(root.GetFiles()[0].GetPatch(), "@@") {
		t.Errorf("the root commit: %v %v", root, err)
	}
	if _, err := d.FetchGitRepositoryLinkCommit(ctx, &dcpb.FetchGitRepositoryLinkCommitRequest{Name: link, CommitSha: "nope"}); err == nil {
		t.Error("a missing commit was read")
	}
	cl, err := d.FetchGitRepositoryLinkCommitList(ctx, &dcpb.FetchGitRepositoryLinkCommitListRequest{Name: link, Ref: "feature", PageSize: 1})
	if err != nil || len(cl.GetCommits()) != 1 || cl.GetCommits()[0].GetSha() != second || cl.GetNextPageToken() == "" {
		t.Fatalf("commit list: %v %v", cl, err)
	}
	if cl, err = d.FetchGitRepositoryLinkCommitList(ctx, &dcpb.FetchGitRepositoryLinkCommitListRequest{Name: link, Ref: "feature", PageSize: 1,
		PageToken: cl.GetNextPageToken()}); err != nil || len(cl.GetCommits()) != 1 || cl.GetCommits()[0].GetSha() != first || cl.GetNextPageToken() != "" {
		t.Errorf("commit list page 2: %v %v", cl, err)
	}
	if _, err := d.FetchGitRepositoryLinkCommitList(ctx, &dcpb.FetchGitRepositoryLinkCommitListRequest{Name: link, View: dcpb.CommitView_FULL}); codesOf(err) != codes.InvalidArgument {
		t.Errorf("a FULL commit list: %v", err)
	}
	diff, err := d.DiffGitRepositoryLinkCommit(ctx, &dcpb.DiffGitRepositoryLinkCommitRequest{Name: link, BaseSha: "main", HeadSha: "feature"})
	if err != nil || len(diff.GetFiles()) != 3 || diff.GetFiles()[0].GetPatch() != "" {
		t.Errorf("diff: %v %v", diff, err)
	}

	// Blame.
	bl, err := d.FetchGitRepositoryLinkFileBlame(ctx, &dcpb.FetchGitRepositoryLinkFileBlameRequest{Name: link, Ref: "feature", Path: "README.md"})
	if err != nil || len(bl.GetRanges()) != 2 {
		t.Fatalf("blame: %v %v", bl, err)
	}
	if r := bl.GetRanges()[0]; r.GetFirstLine() != 1 || r.GetLastLine() != 2 || r.GetCommit().GetSha() != first {
		t.Errorf("blame range 1: %v", r)
	}
	if r := bl.GetRanges()[1]; r.GetFirstLine() != 3 || r.GetLastLine() != 3 || r.GetCommit().GetSha() != second {
		t.Errorf("blame range 2: %v", r)
	}
	if bl, err := d.FetchGitRepositoryLinkFileBlame(ctx, &dcpb.FetchGitRepositoryLinkFileBlameRequest{Name: link, Ref: "feature", Path: "README.md", FirstLine: 3}); err != nil ||
		len(bl.GetRanges()) != 1 || bl.GetRanges()[0].GetFirstLine() != 3 {
		t.Errorf("blame from line 3: %v %v", bl, err)
	}
	if _, err := d.FetchGitRepositoryLinkFileBlame(ctx, &dcpb.FetchGitRepositoryLinkFileBlameRequest{Name: link, Ref: "feature", Path: "nope"}); codesOf(err) != codes.NotFound {
		t.Errorf("blame a missing file: %v", err)
	}
	if _, err := d.FetchGitRepositoryLinkFileBlame(ctx, &dcpb.FetchGitRepositoryLinkFileBlameRequest{Name: link, Ref: "feature", Path: "README.md", FirstLine: 9}); codesOf(err) != codes.InvalidArgument {
		t.Errorf("blame past the end: %v", err)
	}
}

func codesOf(err error) codes.Code { return status.Code(err) }

func TestDCGlob2771(t *testing.T) {
	for _, c := range []struct {
		p, path string
		want    bool
	}{{"**", "a/b/c.go", true}, {"docs/**", "docs/x/y.md", true}, {"docs/**", "src/a.go", false}, {"*.go", "a.go", true},
		{"*.go", "a/b.go", false}, {"**/*.go", "a/b.go", true}, {"**/*.go", "b.go", true}, {"src/a.go", "src/a.go", true}} {
		if got := matchesAny([]string{c.p}, c.path); got != c.want {
			t.Errorf("%q ~ %q = %v", c.p, c.path, got)
		}
	}
}
