package dataform

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	dfpb "cloud.google.com/go/dataform/apiv1/dataformpb"
)

// TestGitCmdCancelReleasesLocks: a git command whose context is cancelled
// while it holds a lock (here index.lock, which commit -a holds while the
// pre-commit hook runs) removes the lock as it stops, so the next git command in the
// directory works. Killed outright, git left its .lock files behind, and
// every later command failed with "Unable to create ... index.lock: File
// exists" (or, for a killed remote set-url, "could not lock config file
// .git/config: File exists").
func TestGitCmdCancelReleasesLocks(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	id := []string{"user.name=T", "user.email=t@example.com"}
	run := func(args ...string) {
		t.Helper()
		if _, err := gitCmd(context.Background(), dir, id, args...); err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
	}
	run("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "a"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "a")
	hook := filepath.Join(dir, ".git", "hooks", "pre-commit")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexec sleep 60 >/dev/null 2>&1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	lock := filepath.Join(dir, ".git", "index.lock")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := gitCmd(ctx, dir, id, "commit", "-q", "-a", "-m", "first")
		done <- err
	}()
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(lock); err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("git commit never took index.lock")
		}
	}
	start := time.Now()
	cancel()
	if err := <-done; err == nil {
		t.Fatal("the cancelled commit succeeded")
	}
	if d := time.Since(start); d >= gitWaitDelay {
		t.Errorf("the cancelled commit took %v to stop; want git and its hook interrupted, not waited for", d)
	}
	if _, err := os.Stat(lock); err == nil {
		t.Fatal("the cancelled commit left .git/index.lock behind")
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	run("commit", "-q", "-a", "-m", "first")
}

// TestWorkspaceSurvivesCancelledCalls: the console calls
// FetchGitAheadBehind with its HTTP request's context, which a page
// navigating away cancels at any point of the call; none of those
// cancellations may break the workspace's later git calls (Push to
// default branch failed with "could not lock config file .git/config:
// File exists" in TestDataformThroughThePage).
func TestWorkspaceSurvivesCancelledCalls(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	s, err := NewServer(Options{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	repo, err := s.CreateRepository(ctx, &dfpb.CreateRepositoryRequest{Parent: "projects/p/locations/us-central1", RepositoryId: "r", Repository: &dfpb.Repository{}})
	if err != nil {
		t.Fatal(err)
	}
	ws, err := s.CreateWorkspace(ctx, &dfpb.CreateWorkspaceRequest{Parent: repo.GetName(), WorkspaceId: "w"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteFile(ctx, &dfpb.WriteFileRequest{Workspace: ws.GetName(), Path: "a.sqlx", Contents: []byte("select 1\n")}); err != nil {
		t.Fatal(err)
	}
	author := &dfpb.CommitAuthor{Name: "A", EmailAddress: "a@example.com"}
	if _, err := s.CommitWorkspaceChanges(ctx, &dfpb.CommitWorkspaceChangesRequest{Name: ws.GetName(), Author: author, CommitMessage: "a"}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := s.FetchGitAheadBehind(ctx, &dfpb.FetchGitAheadBehindRequest{Name: ws.GetName()}); err != nil {
		t.Fatal(err)
	}
	full := time.Since(start)
	// Cancel at points spread over a whole call.
	const n = 150
	for i := 0; i < n; i++ {
		c, cancel := context.WithTimeout(ctx, full*time.Duration(i)/n)
		_, _ = s.FetchGitAheadBehind(c, &dfpb.FetchGitAheadBehindRequest{Name: ws.GetName()})
		cancel()
		ab, err := s.FetchGitAheadBehind(ctx, &dfpb.FetchGitAheadBehindRequest{Name: ws.GetName()})
		if err != nil || ab.GetCommitsAhead() != 1 || ab.GetCommitsBehind() != 0 {
			t.Fatalf("after a call cancelled at %v of %v: FetchGitAheadBehind = %v, %v; want 1 ahead, 0 behind", full*time.Duration(i)/n, full, ab, err)
		}
	}
	if _, err := s.PushGitCommits(ctx, &dfpb.PushGitCommitsRequest{Name: ws.GetName()}); err != nil {
		t.Fatalf("PushGitCommits after cancelled calls: %v", err)
	}
	ab, err := s.FetchGitAheadBehind(ctx, &dfpb.FetchGitAheadBehindRequest{Name: ws.GetName()})
	if err != nil || ab.GetCommitsAhead() != 0 || ab.GetCommitsBehind() != 0 {
		t.Errorf("after Push: FetchGitAheadBehind = %v, %v; want 0 ahead, 0 behind", ab, err)
	}
}
