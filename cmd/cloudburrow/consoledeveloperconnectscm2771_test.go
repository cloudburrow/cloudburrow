package main

import (
	"context"
	"testing"

	developerconnect "cloud.google.com/go/developerconnect/apiv1"
	dcpb "cloud.google.com/go/developerconnect/apiv1/developerconnectpb"
	"google.golang.org/api/iterator"
)

// testConsoleLinkPullRequests2771 (#2771), from
// TestConsoleSourceManagerInstancesAndRepositories once the repository is
// linked: Open pull request through link opens one from a new branch;
// Comment on pull request through link adds a general comment and a review
// comment on a changed line; Modify pull request through link renames and
// closes it; each through the official Developer Connect client, read
// back with it.
func testConsoleLinkPullRequests2771(t *testing.T, ctx context.Context, p sourceManagerProvider, git func(...string), link string) {
	t.Helper()
	git("checkout", "--quiet", "main")
	git("checkout", "--quiet", "-b", "dc-link")
	git("commit", "--quiet", "--allow-empty", "-m", "through the link")
	git("push", "--quiet", "origin", "dc-link")
	rp := []string{"inst", "app"}
	if err := p.ActAt(ctx, "", rp, "link-open-pr", map[string]string{"link": link, "title": "Through link", "head": "dc-link", "base": "main"}); err != nil {
		t.Fatalf("link-open-pr: %v", err)
	}
	find := func(state string) *dcpb.PullRequest {
		t.Helper()
		var found *dcpb.PullRequest
		if err := p.withDevConnect(ctx, func(c *developerconnect.Client) error {
			for it := c.FetchGitRepositoryLinkPullRequestList(ctx, &dcpb.FetchGitRepositoryLinkPullRequestListRequest{Name: link, Filter: `state = "` + state + `"`}); ; {
				pr, err := it.Next()
				if err == iterator.Done {
					return nil
				}
				if err != nil {
					return err
				}
				if pr.GetHeadRef() == "dc-link" {
					found = pr
				}
			}
		}); err != nil {
			t.Fatal(err)
		}
		return found
	}
	pr := find("OPEN")
	if pr == nil || pr.GetTitle() != "Through link" {
		t.Fatalf("the pull request opened through the link = %v", pr)
	}
	if err := p.ActAt(ctx, "", rp, "link-comment-pr", map[string]string{"link": link, "pr": pr.GetId(), "body": "ok"}); err != nil {
		t.Errorf("link-comment-pr: %v", err)
	}
	if err := p.ActAt(ctx, "", rp, "link-comment-pr", map[string]string{"link": link, "pr": pr.GetId(), "body": "x", "path": "nope.md", "line": "1"}); err == nil {
		t.Error("link-comment-pr took a review comment on a file the pull request does not change")
	}
	if err := p.ActAt(ctx, "", rp, "link-modify-pr", map[string]string{"link": link, "pr": pr.GetId(), "title": "Renamed", "state": "Closed"}); err != nil {
		t.Fatalf("link-modify-pr: %v", err)
	}
	if got := find("CLOSED"); got == nil || got.GetTitle() != "Renamed" {
		t.Errorf("the pull request after Modify = %v", got)
	}
	git("checkout", "--quiet", "main")
}
