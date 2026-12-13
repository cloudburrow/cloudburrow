package run

import (
	"context"
	"errors"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	dcpb "cloud.google.com/go/developerconnect/apiv1/developerconnectpb"
	"cloud.google.com/go/longrunning/autogen/longrunningpb"
	ssmpb "cloud.google.com/go/securesourcemanager/apiv1/securesourcemanagerpb"
	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// A git repository link's source control methods (#2771), added by
// developerconnect v1.4.0: open, read, list, modify and comment on pull
// requests, read a commit, list commits, diff two commits and blame a
// file, "in the remote SCM repository associated with a
// GitRepositoryLink". A link here names a Secure Source Manager
// repository on this instance (developerconnect.go), so each method is
// served by that repository: its pull requests and comments are Secure
// Source Manager's own (securesourcemanagerpulls.go,
// securesourcemanagerreviews.go), and what one method makes the other API
// reads, with the same hooks and triggers; commits, diffs and blame are
// read from its git directory.
//
// The proto's comments are the documentation (developer_connect.proto,
// googleapis at developerconnect v1.4.0, re-read 2026-12-13:
// https://github.com/googleapis/googleapis/blob/master/google/cloud/developerconnect/v1/developer_connect.proto): a pull request
// list's filter is one equality on state, OPEN by default, and DECLINED
// is refused for providers that cannot decline (Secure Source Manager
// cannot: a pull request closed without merging is CLOSED); its page size
// is 20 by default and 100 at most; a commit list's is 50 and 100, and it
// takes the BASIC view only; a commit's view is FULL by default; and a
// file's patch is returned only for files that match path_filters ("**"
// for all). Choices the proto leaves open are UNVERIFIED (docs/gaps.md):
// a page size over the maximum is coerced to it; a pull request's
// head_ref and base_ref are branch names, in and out (the proto calls
// them commit SHAs, while open takes the branches to merge); pull
// requests are listed newest first and commits in git log order; a
// diff is from base to head directly, not from their merge base; a
// patch is the file's hunks, from its first "@@" line; a pull request's
// and a commit's html URL is the repository's URL with /pulls/{id} or
// /commit/{sha}; a review comment's commit_id must be a commit of the
// repository that is an ancestor of the pull request's head; and a
// missing pull request, ref or path is NOT_FOUND.

// ssmServerRef is the Secure Source Manager service, whose pull requests
// a link's methods act on, with its hooks and triggers.
var ssmServerRef atomic.Pointer[SecureSourceManagerServer]

// ssmFor is the Secure Source Manager service the links' methods use.
func (d *DeveloperConnectServer) ssmFor() *SecureSourceManagerServer {
	if m := ssmServerRef.Load(); m != nil {
		return m
	}
	return &SecureSourceManagerServer{s: d.s}
}

// linkRepo is a link's Secure Source Manager repository and its git
// directory.
func linkRepo(name string) (string, string, error) {
	parent, err := parseLinkName(name)
	if err != nil {
		return "", "", err
	}
	ssmState.mu.Lock()
	loadDCLocked()
	l, ok := dcState.links[name]
	c := dcState.connections[parent]
	ssmState.mu.Unlock()
	if !ok {
		return "", "", apierror.NotFound("git repository link %q not found", name)
	}
	if c.GetDisabled() {
		return "", "", apierror.FailedPrecondition("the connection of git repository link %q is disabled", name)
	}
	repo := ssmRepoOfURI(l.GetCloneUri())
	_, dir, err := ssmRepoDir(repo)
	if repo == "" || err != nil {
		return "", "", apierror.FailedPrecondition("the repository of git repository link %q was deleted", name)
	}
	return repo, dir, nil
}

// dcOpResult unpacks a done operation's response.
func dcOpResult[T proto.Message](op *longrunningpb.Operation, out T) (T, error) {
	if e := op.GetError(); e != nil {
		return out, apierror.Internal(errors.New(e.GetMessage()), "the operation failed")
	}
	if err := op.GetResponse().UnmarshalTo(out); err != nil {
		return out, apierror.Internal(err, "the operation's response")
	}
	return out, nil
}

// prID is a pull request's name from its link request's id.
func prID(repo, id string) (string, error) {
	if id == "" {
		return "", apierror.InvalidArgument("pull_request_id is required")
	}
	if n, err := strconv.Atoi(id); err != nil || n <= 0 {
		return "", apierror.NotFound("pull request %q not found", id)
	}
	return repo + "/pullRequests/" + id, nil
}

// repoHTML is a repository's web URL, without .git.
func repoHTML(repo string) string {
	ssmState.mu.Lock()
	defer ssmState.mu.Unlock()
	return strings.TrimSuffix(ssmState.repos[repo].GetUris().GetHtml(), ".git")
}

// dcPull is a Secure Source Manager pull request as Developer Connect's.
func dcPull(ctx context.Context, dir string, pr *ssmpb.PullRequest) *dcpb.PullRequest {
	author := commentAuthor(pr.GetName())
	id := lastSegment(pr.GetName())
	out := &dcpb.PullRequest{Id: id, Title: pr.GetTitle(), Body: pr.GetBody(), HeadRef: pr.GetHead().GetRef(),
		BaseRef: pr.GetBase().GetRef(), Author: author, CreateTime: pr.GetCreateTime(), UpdateTime: pr.GetUpdateTime(),
		HtmlUrl: repoHTML(ssmRepoOf(pr.GetName())) + "/pulls/" + id}
	switch pr.GetState() {
	case ssmpb.PullRequest_OPEN:
		out.State = dcpb.PullRequest_OPEN
		out.Mergeability = mergeability(ctx, dir, pr)
	case ssmpb.PullRequest_CLOSED:
		out.State, out.CloseTime = dcpb.PullRequest_CLOSED, pr.GetCloseTime()
	case ssmpb.PullRequest_MERGED:
		out.State, out.MergeTime, out.CloseTime = dcpb.PullRequest_MERGED, pr.GetCloseTime(), pr.GetCloseTime()
	}
	return out
}

// mergeability reports whether an open pull request's head merges into
// its base cleanly.
func mergeability(ctx context.Context, dir string, pr *ssmpb.PullRequest) dcpb.PullRequest_Mergeability {
	base, head := branchSHA(ctx, dir, pr.GetBase().GetRef()), branchSHA(ctx, dir, pr.GetHead().GetRef())
	if base == "" || head == "" {
		return dcpb.PullRequest_CONFLICTING
	}
	if _, err := ssmGit(ctx, dir, "merge-tree", "--write-tree", "--no-messages", base, head); err != nil {
		var ge *gitError
		var xe *exec.ExitError
		if errors.As(err, &ge) && errors.As(ge.err, &xe) && xe.ExitCode() == 1 {
			return dcpb.PullRequest_CONFLICTING
		}
		return dcpb.PullRequest_MERGEABILITY_UNSPECIFIED
	}
	return dcpb.PullRequest_MERGEABLE
}

// OpenGitRepositoryLinkPullRequest opens a pull request of head_ref into
// base_ref in the link's repository.
func (d *DeveloperConnectServer) OpenGitRepositoryLinkPullRequest(ctx context.Context, req *dcpb.OpenGitRepositoryLinkPullRequestRequest) (*dcpb.PullRequest, error) {
	in := req.GetPullRequest()
	switch {
	case in == nil:
		return nil, apierror.InvalidArgument("pull_request is required")
	case strings.TrimSpace(in.GetTitle()) == "":
		return nil, apierror.InvalidArgument("pull_request.title is required")
	case in.GetHeadRef() == "":
		return nil, apierror.InvalidArgument("pull_request.head_ref is required")
	case in.GetBaseRef() == "":
		return nil, apierror.InvalidArgument("pull_request.base_ref is required")
	}
	repo, dir, err := linkRepo(req.GetName())
	if err != nil {
		return nil, err
	}
	op, err := d.ssmFor().CreatePullRequest(ctx, &ssmpb.CreatePullRequestRequest{Parent: repo, PullRequest: &ssmpb.PullRequest{
		Title: in.GetTitle(), Body: in.GetBody(), Head: &ssmpb.PullRequest_Branch{Ref: in.GetHeadRef()}, Base: &ssmpb.PullRequest_Branch{Ref: in.GetBaseRef()}}})
	if err != nil {
		return nil, err
	}
	pr, err := dcOpResult(op, &ssmpb.PullRequest{})
	if err != nil {
		return nil, err
	}
	return dcPull(ctx, dir, pr), nil
}

// FetchGitRepositoryLinkPullRequest reads a pull request.
func (d *DeveloperConnectServer) FetchGitRepositoryLinkPullRequest(ctx context.Context, req *dcpb.FetchGitRepositoryLinkPullRequestRequest) (*dcpb.PullRequest, error) {
	repo, dir, err := linkRepo(req.GetName())
	if err != nil {
		return nil, err
	}
	name, err := prID(repo, req.GetPullRequestId())
	if err != nil {
		return nil, err
	}
	pr, err := d.ssmFor().GetPullRequest(ctx, &ssmpb.GetPullRequestRequest{Name: name})
	if err != nil {
		return nil, err
	}
	return dcPull(ctx, dir, pr), nil
}

var dcStateFilterRE = regexp.MustCompile(`^\s*state\s*=\s*("?)([A-Za-z_]+)("?)\s*$`)

// FetchGitRepositoryLinkPullRequestList lists the repository's pull
// requests in one state, newest first.
func (d *DeveloperConnectServer) FetchGitRepositoryLinkPullRequestList(ctx context.Context, req *dcpb.FetchGitRepositoryLinkPullRequestListRequest) (*dcpb.FetchGitRepositoryLinkPullRequestListResponse, error) {
	want := ssmpb.PullRequest_OPEN
	if f := strings.TrimSpace(req.GetFilter()); f != "" {
		m := dcStateFilterRE.FindStringSubmatch(f)
		if m == nil || m[1] != m[3] {
			return nil, apierror.InvalidArgument("invalid filter %q: only state = \"OPEN\", \"CLOSED\" or \"MERGED\" is supported", f)
		}
		switch strings.ToUpper(m[2]) {
		case "OPEN":
		case "CLOSED":
			want = ssmpb.PullRequest_CLOSED
		case "MERGED":
			want = ssmpb.PullRequest_MERGED
		case "DECLINED":
			return nil, apierror.InvalidArgument("invalid filter %q: Secure Source Manager does not decline pull requests", f)
		default:
			return nil, apierror.InvalidArgument("invalid filter %q: only state = \"OPEN\", \"CLOSED\" or \"MERGED\" is supported", f)
		}
	}
	size, err := dcPageSize(req.GetPageSize(), 20)
	if err != nil {
		return nil, err
	}
	repo, dir, err := linkRepo(req.GetName())
	if err != nil {
		return nil, err
	}
	ssmState.mu.Lock()
	keys := sortedByNumber(ssmState.pulls, repo, "pullRequests")
	var all []*ssmpb.PullRequest
	for i := len(keys) - 1; i >= 0; i-- {
		if pr := ssmState.pulls[keys[i]]; pr.GetState() == want {
			all = append(all, proto.Clone(pr).(*ssmpb.PullRequest))
		}
	}
	ssmState.mu.Unlock()
	items, next, err := page(all, size, req.GetPageToken(), req.GetName()+":fetchPullRequestList|"+want.String())
	if err != nil {
		return nil, err
	}
	resp := &dcpb.FetchGitRepositoryLinkPullRequestListResponse{NextPageToken: next}
	for _, pr := range items {
		resp.PullRequests = append(resp.PullRequests, dcPull(ctx, dir, withTips(ctx, dir, pr)))
	}
	return resp, nil
}

// dcPageSize is a page size: def when unset, at most 100.
func dcPageSize(size, def int32) (int32, error) {
	switch {
	case size < 0:
		return 0, apierror.InvalidArgument("page_size must not be negative")
	case size == 0:
		return def, nil
	case size > 100:
		return 100, nil
	}
	return size, nil
}

// ModifyGitRepositoryLinkPullRequest changes a pull request's title, body
// or base branch, and opens or closes it.
func (d *DeveloperConnectServer) ModifyGitRepositoryLinkPullRequest(ctx context.Context, req *dcpb.ModifyGitRepositoryLinkPullRequestRequest) (*dcpb.PullRequest, error) {
	repo, dir, err := linkRepo(req.GetName())
	if err != nil {
		return nil, err
	}
	name, err := prID(repo, req.GetPullRequestId())
	if err != nil {
		return nil, err
	}
	m := d.ssmFor()
	pr, err := m.GetPullRequest(ctx, &ssmpb.GetPullRequestRequest{Name: name})
	if err != nil {
		return nil, err
	}
	var paths []string
	in := &ssmpb.PullRequest{Name: name}
	if req.GetTitle() != "" {
		paths, in.Title = append(paths, "title"), req.GetTitle()
	}
	if req.GetBody() != "" {
		paths, in.Body = append(paths, "body"), req.GetBody()
	}
	if req.GetBaseRef() != "" && req.GetBaseRef() != pr.GetBase().GetRef() {
		paths, in.Base = append(paths, "base"), &ssmpb.PullRequest_Branch{Ref: req.GetBaseRef()}
	}
	// Reopen before a base change, close after one, so the change is made
	// while the pull request is open.
	if req.GetState() == dcpb.ModifyGitRepositoryLinkPullRequestRequest_OPEN {
		if _, err := m.OpenPullRequest(ctx, &ssmpb.OpenPullRequestRequest{Name: name}); err != nil {
			return nil, err
		}
	}
	if len(paths) > 0 {
		if _, err := m.UpdatePullRequest(ctx, &ssmpb.UpdatePullRequestRequest{PullRequest: in, UpdateMask: &fieldmaskpb.FieldMask{Paths: paths}}); err != nil {
			return nil, err
		}
	}
	if req.GetState() == dcpb.ModifyGitRepositoryLinkPullRequestRequest_CLOSED {
		if _, err := m.ClosePullRequest(ctx, &ssmpb.ClosePullRequestRequest{Name: name}); err != nil {
			return nil, err
		}
	}
	if pr, err = m.GetPullRequest(ctx, &ssmpb.GetPullRequestRequest{Name: name}); err != nil {
		return nil, err
	}
	return dcPull(ctx, dir, pr), nil
}

// AddGitRepositoryLinkPullRequestComment adds a general comment to a pull
// request.
func (d *DeveloperConnectServer) AddGitRepositoryLinkPullRequestComment(ctx context.Context, req *dcpb.AddGitRepositoryLinkPullRequestCommentRequest) (*dcpb.PullRequestComment, error) {
	if strings.TrimSpace(req.GetComment().GetBody()) == "" {
		return nil, apierror.InvalidArgument("comment.body is required")
	}
	repo, _, err := linkRepo(req.GetName())
	if err != nil {
		return nil, err
	}
	name, err := prID(repo, req.GetPullRequestId())
	if err != nil {
		return nil, err
	}
	op, err := d.ssmFor().CreatePullRequestComment(ctx, &ssmpb.CreatePullRequestCommentRequest{Parent: name, PullRequestComment: &ssmpb.PullRequestComment{
		CommentDetail: &ssmpb.PullRequestComment_Comment_{Comment: &ssmpb.PullRequestComment_Comment{Body: req.GetComment().GetBody()}}}})
	if err != nil {
		return nil, err
	}
	c, err := dcOpResult(op, &ssmpb.PullRequestComment{})
	if err != nil {
		return nil, err
	}
	return &dcpb.PullRequestComment{Id: lastSegment(c.GetName()), Body: c.GetComment().GetBody(), Author: commentAuthor(c.GetName()),
		CreateTime: c.GetCreateTime(), UpdateTime: c.GetUpdateTime()}, nil
}

// commentAuthor is the email of the account that made a pull request or
// a comment.
func commentAuthor(name string) string {
	ssmState.mu.Lock()
	a := ssmState.authors[name]
	ssmState.mu.Unlock()
	if a == "" {
		a = ssmOwnerAccount
	}
	return ssmCallerEmail(a)
}

// AddGitRepositoryLinkPullRequestReviewComment adds a comment on lines of
// a file the pull request changes, on the head side of its diff or the
// base side.
func (d *DeveloperConnectServer) AddGitRepositoryLinkPullRequestReviewComment(ctx context.Context, req *dcpb.AddGitRepositoryLinkPullRequestReviewCommentRequest) (*dcpb.PullRequestReviewComment, error) {
	in := req.GetComment()
	switch {
	case in == nil:
		return nil, apierror.InvalidArgument("comment is required")
	case strings.TrimSpace(in.GetBody()) == "":
		return nil, apierror.InvalidArgument("comment.body is required")
	case in.GetPath() == "":
		return nil, apierror.InvalidArgument("comment.path is required")
	case in.GetLastLine() <= 0:
		return nil, apierror.InvalidArgument("comment.last_line is required: a line number from 1")
	case in.GetFirstLine() < 0 || in.GetFirstLine() > in.GetLastLine():
		return nil, apierror.InvalidArgument("comment.first_line %d must be between 1 and last_line %d", in.GetFirstLine(), in.GetLastLine())
	}
	repo, dir, err := linkRepo(req.GetName())
	if err != nil {
		return nil, err
	}
	name, err := prID(repo, req.GetPullRequestId())
	if err != nil {
		return nil, err
	}
	m := d.ssmFor()
	pr, err := m.GetPullRequest(ctx, &ssmpb.GetPullRequestRequest{Name: name})
	if err != nil {
		return nil, err
	}
	commit := pr.GetHead().GetSha()
	if req.GetCommitId() != "" {
		c, err := resolveSSMCommit(ctx, dir, req.GetCommitId())
		if err != nil {
			return nil, err
		}
		if commit != "" && !isAncestor(ctx, dir, c, commit) {
			return nil, apierror.InvalidArgument("commit_id %q is not a commit of pull request %s", req.GetCommitId(), req.GetPullRequestId())
		}
		commit = c
	}
	side, line := in.GetSide(), int64(in.GetLastLine())
	if side == dcpb.PullRequestReviewComment_DIFF_SIDE_UNSPECIFIED {
		side = dcpb.PullRequestReviewComment_HEAD
	}
	if side == dcpb.PullRequestReviewComment_BASE {
		line = -line // Secure Source Manager's old side of the diff
	}
	op, err := m.CreatePullRequestComment(ctx, &ssmpb.CreatePullRequestCommentRequest{Parent: name, PullRequestComment: &ssmpb.PullRequestComment{
		CommentDetail: &ssmpb.PullRequestComment_Code_{Code: &ssmpb.PullRequestComment_Code{Body: in.GetBody(),
			Position: &ssmpb.PullRequestComment_Position{Path: in.GetPath(), Line: line}}}}})
	if err != nil {
		return nil, err
	}
	c, err := dcOpResult(op, &ssmpb.PullRequestComment{})
	if err != nil {
		return nil, err
	}
	if commit != c.GetCode().GetEffectiveCommitSha() {
		ssmState.mu.Lock()
		if s, ok := ssmState.prComments[c.GetName()]; ok && s.GetCode() != nil {
			s.GetCode().EffectiveCommitSha = commit
			saveSSMLocked()
		}
		ssmState.mu.Unlock()
	}
	return &dcpb.PullRequestReviewComment{Id: lastSegment(c.GetName()), Body: in.GetBody(), Path: in.GetPath(), FirstLine: in.GetFirstLine(),
		LastLine: in.GetLastLine(), Side: side, Author: commentAuthor(c.GetName()), CreateTime: c.GetCreateTime(), UpdateTime: c.GetUpdateTime(),
		CommitId: commit}, nil
}

// scmCommit reads a commit's metadata.
func scmCommit(ctx context.Context, dir, html, sha string) (*dcpb.SCMCommit, error) {
	out, err := ssmGit(ctx, dir, "show", "-s", "--format=%H%x00%an%x00%ae%x00%aI%x00%B", sha, "--")
	if err != nil {
		return nil, apierror.Internal(err, "git show")
	}
	f := strings.SplitN(string(out), "\x00", 5)
	if len(f) != 5 {
		return nil, apierror.Internal(errors.New("unexpected git show output"), "git show")
	}
	c := &dcpb.SCMCommit{Sha: f[0], Author: f[1], AuthorEmail: f[2], Message: strings.TrimRight(f[4], "\n"), Url: html + "/commit/" + f[0]}
	if t, err := time.Parse(time.RFC3339, f[3]); err == nil {
		c.CommitTime = timestamppb.New(t)
	}
	return c, nil
}

// emptyTree is the repository's empty tree, a root commit's parent.
func emptyTree(ctx context.Context, dir string) (string, error) {
	out, err := ssmGit(ctx, dir, "hash-object", "-t", "tree", "/dev/null")
	if err != nil {
		return "", apierror.Internal(err, "git hash-object")
	}
	return strings.TrimSpace(string(out)), nil
}

// fileDiffs is the change from one tree-ish to another: each file's path
// and status, and its patch when it matches a path filter.
func fileDiffs(ctx context.Context, dir, from, to string, filters []string) ([]*dcpb.FileDiff, error) {
	raw, err := ssmGit(ctx, dir, "diff", "--name-status", "-z", "-M", from, to, "--")
	if err != nil {
		return nil, apierror.Internal(err, "git diff")
	}
	var out []*dcpb.FileDiff
	f := strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
	for i := 0; i < len(f); i++ {
		st := f[i]
		if st == "" || i+1 >= len(f) {
			continue
		}
		d := &dcpb.FileDiff{Path: f[i+1]}
		paths := []string{f[i+1]}
		i++
		switch st[0] {
		case 'A', 'C':
			d.Status = "ADDED"
			if st[0] == 'C' && i+1 < len(f) {
				i++
				d.Path, paths = f[i], []string{f[i]}
			}
		case 'D':
			d.Status = "REMOVED"
		case 'R':
			d.Status = "RENAMED"
			if i+1 < len(f) {
				i++
				d.Path, paths = f[i], append(paths, f[i])
			}
		default:
			d.Status = "MODIFIED"
		}
		if matchesAny(filters, d.Path) {
			patch, err := ssmGit(ctx, dir, append([]string{"diff", "-M", from, to, "--"}, paths...)...)
			if err != nil {
				return nil, apierror.Internal(err, "git diff")
			}
			if i := strings.Index(string(patch), "\n@@"); i >= 0 {
				d.Patch = string(patch[i+1:])
			} else if strings.HasPrefix(string(patch), "@@") {
				d.Patch = string(patch)
			}
		}
		out = append(out, d)
	}
	return out, nil
}

// matchesAny reports whether a path matches one of the patterns: an exact
// path, or a glob where * and ? stay within a path segment and ** spans
// segments.
func matchesAny(patterns []string, path string) bool {
	for _, p := range patterns {
		if p == path || dcGlobRE(p).MatchString(path) {
			return true
		}
	}
	return false
}

func dcGlobRE(p string) *regexp.Regexp {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(p); i++ {
		switch {
		case strings.HasPrefix(p[i:], "**/"):
			b.WriteString("(?:.*/)?")
			i += 2
		case strings.HasPrefix(p[i:], "**"):
			b.WriteString(".*")
			i++
		case p[i] == '*':
			b.WriteString("[^/]*")
		case p[i] == '?':
			b.WriteString("[^/]")
		default:
			b.WriteString(regexp.QuoteMeta(p[i : i+1]))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile(b.String())
	if err != nil {
		return regexp.MustCompile(`^\b$`)
	}
	return re
}

// FetchGitRepositoryLinkCommit reads a commit, and in the FULL view the
// files it changes from its first parent.
func (d *DeveloperConnectServer) FetchGitRepositoryLinkCommit(ctx context.Context, req *dcpb.FetchGitRepositoryLinkCommitRequest) (*dcpb.FetchGitRepositoryLinkCommitResponse, error) {
	if req.GetCommitSha() == "" {
		return nil, apierror.InvalidArgument("commit_sha is required")
	}
	repo, dir, err := linkRepo(req.GetName())
	if err != nil {
		return nil, err
	}
	sha, err := resolveSSMCommit(ctx, dir, req.GetCommitSha())
	if err != nil {
		return nil, err
	}
	c, err := scmCommit(ctx, dir, repoHTML(repo), sha)
	if err != nil {
		return nil, err
	}
	resp := &dcpb.FetchGitRepositoryLinkCommitResponse{Commit: c}
	if req.GetView() == dcpb.CommitView_BASIC {
		return resp, nil
	}
	from := sha + "^1"
	if _, err := ssmGit(ctx, dir, "rev-parse", "--verify", "--quiet", from); err != nil {
		if from, err = emptyTree(ctx, dir); err != nil {
			return nil, err
		}
	}
	if resp.Files, err = fileDiffs(ctx, dir, from, sha, req.GetPathFilters()); err != nil {
		return nil, err
	}
	return resp, nil
}

// DiffGitRepositoryLinkCommit lists the files that differ from base_sha to
// head_sha.
func (d *DeveloperConnectServer) DiffGitRepositoryLinkCommit(ctx context.Context, req *dcpb.DiffGitRepositoryLinkCommitRequest) (*dcpb.DiffGitRepositoryLinkCommitResponse, error) {
	if req.GetBaseSha() == "" || req.GetHeadSha() == "" {
		return nil, apierror.InvalidArgument("base_sha and head_sha are required")
	}
	_, dir, err := linkRepo(req.GetName())
	if err != nil {
		return nil, err
	}
	base, err := resolveSSMCommit(ctx, dir, req.GetBaseSha())
	if err != nil {
		return nil, err
	}
	head, err := resolveSSMCommit(ctx, dir, req.GetHeadSha())
	if err != nil {
		return nil, err
	}
	files, err := fileDiffs(ctx, dir, base, head, req.GetPathFilters())
	if err != nil {
		return nil, err
	}
	return &dcpb.DiffGitRepositoryLinkCommitResponse{Files: files}, nil
}

// FetchGitRepositoryLinkCommitList lists the commits reachable from a ref,
// newest first.
func (d *DeveloperConnectServer) FetchGitRepositoryLinkCommitList(ctx context.Context, req *dcpb.FetchGitRepositoryLinkCommitListRequest) (*dcpb.FetchGitRepositoryLinkCommitListResponse, error) {
	if req.GetView() == dcpb.CommitView_FULL {
		return nil, apierror.InvalidArgument("view FULL is not supported: a commit list takes the BASIC view; use FetchGitRepositoryLinkCommit for a commit's files")
	}
	size, err := dcPageSize(req.GetPageSize(), 50)
	if err != nil {
		return nil, err
	}
	repo, dir, err := linkRepo(req.GetName())
	if err != nil {
		return nil, err
	}
	start, err := resolveSSMCommit(ctx, dir, req.GetRef())
	if err != nil {
		return nil, err
	}
	out, err := ssmGit(ctx, dir, "rev-list", start, "--")
	if err != nil {
		return nil, apierror.Internal(err, "git rev-list")
	}
	shas := strings.Fields(string(out))
	items, next, err := page(shas, size, req.GetPageToken(), req.GetName()+":fetchCommitList|"+req.GetRef())
	if err != nil {
		return nil, err
	}
	html := repoHTML(repo)
	resp := &dcpb.FetchGitRepositoryLinkCommitListResponse{NextPageToken: next}
	for _, sha := range items {
		c, err := scmCommit(ctx, dir, html, sha)
		if err != nil {
			return nil, err
		}
		resp.Commits = append(resp.Commits, c)
	}
	return resp, nil
}

// FetchGitRepositoryLinkFileBlame blames a file's lines at a ref: each run
// of lines last changed by one commit is a range.
func (d *DeveloperConnectServer) FetchGitRepositoryLinkFileBlame(ctx context.Context, req *dcpb.FetchGitRepositoryLinkFileBlameRequest) (*dcpb.FetchGitRepositoryLinkFileBlameResponse, error) {
	switch {
	case req.GetRef() == "":
		return nil, apierror.InvalidArgument("ref is required")
	case req.GetPath() == "":
		return nil, apierror.InvalidArgument("path is required")
	case req.GetFirstLine() < 0 || req.GetLastLine() < 0:
		return nil, apierror.InvalidArgument("first_line and last_line are 1-indexed")
	case req.GetLastLine() > 0 && req.GetFirstLine() > req.GetLastLine():
		return nil, apierror.InvalidArgument("first_line %d is after last_line %d", req.GetFirstLine(), req.GetLastLine())
	}
	repo, dir, err := linkRepo(req.GetName())
	if err != nil {
		return nil, err
	}
	commit, err := resolveSSMCommit(ctx, dir, req.GetRef())
	if err != nil {
		return nil, err
	}
	if _, err := ssmGit(ctx, dir, "cat-file", "-e", commit+":"+req.GetPath()); err != nil {
		return nil, apierror.NotFound("path %q not found at %q", req.GetPath(), req.GetRef())
	}
	args := []string{"blame", "--porcelain"}
	if req.GetFirstLine() > 0 || req.GetLastLine() > 0 {
		first := max(req.GetFirstLine(), 1)
		r := strconv.Itoa(int(first)) + ","
		if req.GetLastLine() > 0 {
			r += strconv.Itoa(int(req.GetLastLine()))
		}
		args = append(args, "-L", r)
	}
	out, err := ssmGit(ctx, dir, append(args, commit, "--", req.GetPath())...)
	if err != nil {
		var ge *gitError
		if errors.As(err, &ge) && strings.Contains(ge.stderr, "lines") {
			return nil, apierror.InvalidArgument("the line range is outside %q: %s", req.GetPath(), ge.stderr)
		}
		return nil, apierror.Internal(err, "git blame")
	}
	html := repoHTML(repo)
	commits := map[string]*dcpb.SCMCommit{}
	resp := &dcpb.FetchGitRepositoryLinkFileBlameResponse{}
	var cur *dcpb.BlameRange
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || !ssmSHARE.MatchString(f[0]) {
			continue
		}
		n, err := strconv.Atoi(f[2])
		if err != nil {
			continue
		}
		if cur != nil && cur.GetCommit().GetSha() == f[0] && int(cur.GetLastLine())+1 == n {
			cur.LastLine = int32(n)
			continue
		}
		c, ok := commits[f[0]]
		if !ok {
			if c, err = scmCommit(ctx, dir, html, f[0]); err != nil {
				return nil, err
			}
			commits[f[0]] = c
		}
		cur = &dcpb.BlameRange{FirstLine: int32(n), LastLine: int32(n), Commit: c}
		resp.Ranges = append(resp.Ranges, cur)
	}
	return resp, nil
}
