//go:build compat

package compat

import (
	"context"
	"strings"
	"testing"
	"time"

	developerconnect "cloud.google.com/go/developerconnect/apiv1"
	dcpb "cloud.google.com/go/developerconnect/apiv1/developerconnectpb"
	ssmpb "cloud.google.com/go/securesourcemanager/apiv1/securesourcemanagerpb"
	"github.com/google/uuid"
	dcrest "google.golang.org/api/developerconnect/v1"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// covers: google.cloud.developerconnect.v1.DeveloperConnect/OpenGitRepositoryLinkPullRequest, google.cloud.developerconnect.v1.DeveloperConnect/FetchGitRepositoryLinkPullRequest, google.cloud.developerconnect.v1.DeveloperConnect/FetchGitRepositoryLinkPullRequestList, google.cloud.developerconnect.v1.DeveloperConnect/ModifyGitRepositoryLinkPullRequest, google.cloud.developerconnect.v1.DeveloperConnect/AddGitRepositoryLinkPullRequestComment, google.cloud.developerconnect.v1.DeveloperConnect/AddGitRepositoryLinkPullRequestReviewComment, google.cloud.developerconnect.v1.DeveloperConnect/FetchGitRepositoryLinkCommit, google.cloud.developerconnect.v1.DeveloperConnect/FetchGitRepositoryLinkCommitList, google.cloud.developerconnect.v1.DeveloperConnect/DiffGitRepositoryLinkCommit, google.cloud.developerconnect.v1.DeveloperConnect/FetchGitRepositoryLinkFileBlame
//
// TestDeveloperConnectLinkSCM2771 (#2771): developerconnect v1.4.0's pull
// request, commit and blame methods, with the official Developer Connect
// client over gRPC on the Run port and the JSON API through
// google.golang.org/api/developerconnect/v1, on a link to a pushed Secure
// Source Manager repository: a pull request opened through the link is
// the repository's own (read back with the Secure Source Manager client),
// is fetched, listed by state (DECLINED and other filters refused),
// commented on, given a review comment on a changed line, renamed and
// closed, and reopened; a commit is read with its files and a filtered
// patch, commits are listed and paged, two refs are diffed, and a file is
// blamed; the documented refusals hold.
func TestDeveloperConnectLinkSCM2771(t *testing.T) {
	h := New(t)
	_ = runClient(t, h) // skips without CLOUDBURROW_TEST_RUN
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	repo, git := ssmPushed(t, h, suffix) // main: README.md, src/a.go; feature adds src/b.go
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	dc, err := developerconnect.NewClient(ctx, runClientOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dc.Close() })
	ssm := ssmClient(t, h)
	parent := runParent(h)

	cop, err := dc.CreateConnection(ctx, &dcpb.CreateConnectionRequest{Parent: parent, ConnectionId: "scm-" + suffix,
		Connection: &dcpb.Connection{ConnectionConfig: &dcpb.Connection_SecureSourceManagerInstanceConfig{
			SecureSourceManagerInstanceConfig: &dcpb.SecureSourceManagerInstanceConfig{Instance: repo.GetInstance()}}}})
	if err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}
	conn, err := cop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateConnection: %v", err)
	}
	lop, err := dc.CreateGitRepositoryLink(ctx, &dcpb.CreateGitRepositoryLinkRequest{Parent: conn.GetName(), GitRepositoryLinkId: "l-" + suffix,
		GitRepositoryLink: &dcpb.GitRepositoryLink{CloneUri: repo.GetUris().GetGitHttps()}})
	if err != nil {
		t.Fatalf("CreateGitRepositoryLink: %v", err)
	}
	link, err := lop.Wait(ctx)
	if err != nil {
		t.Fatalf("CreateGitRepositoryLink: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		if op, err := dc.DeleteGitRepositoryLink(ctx, &dcpb.DeleteGitRepositoryLinkRequest{Name: link.GetName()}); err == nil {
			_ = op.Wait(ctx)
		}
		if op, err := dc.DeleteConnection(ctx, &dcpb.DeleteConnectionRequest{Name: conn.GetName()}); err == nil {
			_ = op.Wait(ctx)
		}
	})
	name := link.GetName()
	first, err := git("rev-parse", "main")
	if err != nil {
		t.Fatal(err)
	}
	second, err := git("rev-parse", "feature")
	if err != nil {
		t.Fatal(err)
	}

	// Pull requests.
	if _, err := dc.OpenGitRepositoryLinkPullRequest(ctx, &dcpb.OpenGitRepositoryLinkPullRequestRequest{Name: name,
		PullRequest: &dcpb.PullRequest{Title: "b", HeadRef: "feature"}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("OpenGitRepositoryLinkPullRequest without base_ref: %v; want InvalidArgument", err)
	}
	pr, err := dc.OpenGitRepositoryLinkPullRequest(ctx, &dcpb.OpenGitRepositoryLinkPullRequestRequest{Name: name,
		PullRequest: &dcpb.PullRequest{Title: "Add b", Body: "adds src/b.go", HeadRef: "feature", BaseRef: "main"}})
	if err != nil {
		t.Fatalf("OpenGitRepositoryLinkPullRequest: %v", err)
	}
	if pr.GetId() == "" || pr.GetState() != dcpb.PullRequest_OPEN || pr.GetMergeability() != dcpb.PullRequest_MERGEABLE ||
		pr.GetHeadRef() != "feature" || pr.GetBaseRef() != "main" || pr.GetAuthor() == "" || pr.GetCreateTime() == nil {
		t.Errorf("OpenGitRepositoryLinkPullRequest = %v", pr)
	}
	if got, err := ssm.GetPullRequest(ctx, &ssmpb.GetPullRequestRequest{Name: repo.GetName() + "/pullRequests/" + pr.GetId()}); err != nil ||
		got.GetTitle() != "Add b" || got.GetHead().GetRef() != "feature" {
		t.Errorf("the repository's pull request = %v, %v", got, err)
	}
	if got, err := dc.FetchGitRepositoryLinkPullRequest(ctx, &dcpb.FetchGitRepositoryLinkPullRequestRequest{Name: name, PullRequestId: pr.GetId()}); err != nil ||
		got.GetBody() != "adds src/b.go" {
		t.Errorf("FetchGitRepositoryLinkPullRequest = %v, %v", got, err)
	}
	if _, err := dc.FetchGitRepositoryLinkPullRequest(ctx, &dcpb.FetchGitRepositoryLinkPullRequestRequest{Name: name, PullRequestId: "999"}); status.Code(err) != codes.NotFound {
		t.Errorf("FetchGitRepositoryLinkPullRequest of a missing one: %v; want NotFound", err)
	}
	listed := func(filter string) []*dcpb.PullRequest {
		t.Helper()
		var out []*dcpb.PullRequest
		for it := dc.FetchGitRepositoryLinkPullRequestList(ctx, &dcpb.FetchGitRepositoryLinkPullRequestListRequest{Name: name, Filter: filter}); ; {
			p, err := it.Next()
			if err == iterator.Done {
				return out
			}
			if err != nil {
				t.Fatalf("FetchGitRepositoryLinkPullRequestList %q: %v", filter, err)
			}
			out = append(out, p)
		}
	}
	if got := listed(""); len(got) != 1 || got[0].GetId() != pr.GetId() {
		t.Errorf("open pull requests = %v", got)
	}
	for _, f := range []string{`state = "DECLINED"`, `title = "Add b"`} {
		_, err := dc.FetchGitRepositoryLinkPullRequestList(ctx, &dcpb.FetchGitRepositoryLinkPullRequestListRequest{Name: name, Filter: f}).Next()
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("FetchGitRepositoryLinkPullRequestList filter %q: %v; want InvalidArgument", f, err)
		}
	}
	c, err := dc.AddGitRepositoryLinkPullRequestComment(ctx, &dcpb.AddGitRepositoryLinkPullRequestCommentRequest{Name: name, PullRequestId: pr.GetId(),
		Comment: &dcpb.PullRequestComment{Body: "Looks good"}})
	if err != nil || c.GetId() == "" || c.GetBody() != "Looks good" || c.GetCreateTime() == nil {
		t.Errorf("AddGitRepositoryLinkPullRequestComment = %v, %v", c, err)
	}
	rc, err := dc.AddGitRepositoryLinkPullRequestReviewComment(ctx, &dcpb.AddGitRepositoryLinkPullRequestReviewCommentRequest{Name: name, PullRequestId: pr.GetId(),
		Comment: &dcpb.PullRequestReviewComment{Body: "doc comment?", Path: "src/b.go", LastLine: 1}})
	if err != nil || rc.GetSide() != dcpb.PullRequestReviewComment_HEAD || rc.GetCommitId() != second || rc.GetPath() != "src/b.go" {
		t.Errorf("AddGitRepositoryLinkPullRequestReviewComment = %v, %v", rc, err)
	}
	if _, err := dc.AddGitRepositoryLinkPullRequestReviewComment(ctx, &dcpb.AddGitRepositoryLinkPullRequestReviewCommentRequest{Name: name, PullRequestId: pr.GetId(),
		Comment: &dcpb.PullRequestReviewComment{Body: "x", Path: "README.md", LastLine: 1}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a review comment on a file the pull request does not change: %v; want InvalidArgument", err)
	}
	mod, err := dc.ModifyGitRepositoryLinkPullRequest(ctx, &dcpb.ModifyGitRepositoryLinkPullRequestRequest{Name: name, PullRequestId: pr.GetId(),
		Title: "Add src/b.go", State: dcpb.ModifyGitRepositoryLinkPullRequestRequest_CLOSED})
	if err != nil || mod.GetTitle() != "Add src/b.go" || mod.GetState() != dcpb.PullRequest_CLOSED || mod.GetCloseTime() == nil {
		t.Errorf("ModifyGitRepositoryLinkPullRequest = %v, %v", mod, err)
	}
	if got := listed(`state = "CLOSED"`); len(got) != 1 {
		t.Errorf("closed pull requests = %v", got)
	}
	if got, err := ssm.GetPullRequest(ctx, &ssmpb.GetPullRequestRequest{Name: repo.GetName() + "/pullRequests/" + pr.GetId()}); err != nil ||
		got.GetState() != ssmpb.PullRequest_CLOSED || got.GetTitle() != "Add src/b.go" {
		t.Errorf("the repository's pull request after modify = %v, %v", got, err)
	}
	if mod, err = dc.ModifyGitRepositoryLinkPullRequest(ctx, &dcpb.ModifyGitRepositoryLinkPullRequestRequest{Name: name, PullRequestId: pr.GetId(),
		State: dcpb.ModifyGitRepositoryLinkPullRequestRequest_OPEN}); err != nil || mod.GetState() != dcpb.PullRequest_OPEN {
		t.Errorf("ModifyGitRepositoryLinkPullRequest OPEN = %v, %v", mod, err)
	}

	// Commits.
	fc, err := dc.FetchGitRepositoryLinkCommit(ctx, &dcpb.FetchGitRepositoryLinkCommitRequest{Name: name, CommitSha: "feature", PathFilters: []string{"src/**"}})
	if err != nil {
		t.Fatalf("FetchGitRepositoryLinkCommit: %v", err)
	}
	if fc.GetCommit().GetSha() != second || fc.GetCommit().GetMessage() != "b" || fc.GetCommit().GetAuthorEmail() != "t@example.com" ||
		len(fc.GetFiles()) != 1 || fc.GetFiles()[0].GetPath() != "src/b.go" || fc.GetFiles()[0].GetStatus() != "ADDED" ||
		!strings.Contains(fc.GetFiles()[0].GetPatch(), "+package a") {
		t.Errorf("FetchGitRepositoryLinkCommit = %v", fc)
	}
	if b, err := dc.FetchGitRepositoryLinkCommit(ctx, &dcpb.FetchGitRepositoryLinkCommitRequest{Name: name, CommitSha: first, View: dcpb.CommitView_BASIC}); err != nil ||
		b.GetCommit().GetSha() != first || len(b.GetFiles()) != 0 {
		t.Errorf("FetchGitRepositoryLinkCommit BASIC = %v, %v", b, err)
	}
	// A page size of 1 makes the iterator follow next_page_token.
	var shas []string
	for it := dc.FetchGitRepositoryLinkCommitList(ctx, &dcpb.FetchGitRepositoryLinkCommitListRequest{Name: name, Ref: "feature", PageSize: 1}); ; {
		c, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("FetchGitRepositoryLinkCommitList: %v", err)
		}
		shas = append(shas, c.GetSha())
	}
	if strings.Join(shas, ",") != second+","+first {
		t.Errorf("FetchGitRepositoryLinkCommitList = %v; want %s, %s", shas, second, first)
	}
	if _, err := dc.FetchGitRepositoryLinkCommitList(ctx, &dcpb.FetchGitRepositoryLinkCommitListRequest{Name: name, View: dcpb.CommitView_FULL}).Next(); status.Code(err) != codes.InvalidArgument {
		t.Errorf("FetchGitRepositoryLinkCommitList FULL: %v; want InvalidArgument", err)
	}
	diff, err := dc.DiffGitRepositoryLinkCommit(ctx, &dcpb.DiffGitRepositoryLinkCommitRequest{Name: name, BaseSha: "main", HeadSha: "feature"})
	if err != nil || len(diff.GetFiles()) != 1 || diff.GetFiles()[0].GetPath() != "src/b.go" || diff.GetFiles()[0].GetPatch() != "" {
		t.Errorf("DiffGitRepositoryLinkCommit = %v, %v", diff, err)
	}
	if _, err := dc.DiffGitRepositoryLinkCommit(ctx, &dcpb.DiffGitRepositoryLinkCommitRequest{Name: name, BaseSha: "main"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("DiffGitRepositoryLinkCommit without head_sha: %v; want InvalidArgument", err)
	}
	bl, err := dc.FetchGitRepositoryLinkFileBlame(ctx, &dcpb.FetchGitRepositoryLinkFileBlameRequest{Name: name, Ref: "main", Path: "README.md"})
	if err != nil || len(bl.GetRanges()) != 1 || bl.GetRanges()[0].GetFirstLine() != 1 || bl.GetRanges()[0].GetLastLine() != 1 ||
		bl.GetRanges()[0].GetCommit().GetSha() != first {
		t.Errorf("FetchGitRepositoryLinkFileBlame = %v, %v", bl, err)
	}
	if _, err := dc.FetchGitRepositoryLinkFileBlame(ctx, &dcpb.FetchGitRepositoryLinkFileBlameRequest{Name: name, Ref: "main", Path: "nope.md"}); status.Code(err) != codes.NotFound {
		t.Errorf("FetchGitRepositoryLinkFileBlame of a missing file: %v; want NotFound", err)
	}

	// The JSON API, with the official REST client.
	rs, err := dcrest.NewService(ctx, option.WithEndpoint("http://"+h.Endpoint(EnvRun)+"/developerconnect/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	links := rs.Projects.Locations.Connections.GitRepositoryLinks
	if got, err := links.FetchCommit(name).CommitSha(second).PathFilters("**").Context(ctx).Do(); err != nil ||
		got.Commit.Sha != second || len(got.Files) != 1 || got.Files[0].Patch == "" {
		t.Errorf("REST fetchCommit = %+v, %v", got, err)
	}
	if got, err := links.FetchFileBlame(name).Ref(second).Path("src/b.go").Context(ctx).Do(); err != nil || len(got.Ranges) != 1 || got.Ranges[0].Commit.Sha != second {
		t.Errorf("REST fetchFileBlame = %+v, %v", got, err)
	}
	if got, err := links.FetchPullRequest(name).PullRequestId(pr.GetId()).Context(ctx).Do(); err != nil || got.State != "OPEN" || got.Title != "Add src/b.go" {
		t.Errorf("REST fetchPullRequest = %+v, %v", got, err)
	}
	if _, err := links.FetchPullRequestList(name).Filter(`state = "DECLINED"`).Context(ctx).Do(); !isHTTPStatus(err, 400) {
		t.Errorf("REST fetchPullRequestList DECLINED: %v; want 400", err)
	}
}

