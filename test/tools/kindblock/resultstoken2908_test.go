package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The watch reads the job's artifact service token once, when it starts
// during setup, and keeps it in memory: the job deletes the token file
// before its tests (#2908), and each on-demand node-images fetch gets the
// token on a pipe, FETCH_RESULTS_TOKEN_FILE=/dev/fd/3, never the deleted
// file's path, a file of its own, or an argument.
func TestFetcherHandsTheResultsTokenOnAPipe(t *testing.T) {
	bin := t.TempDir()
	got := filepath.Join(bin, "got")
	script := filepath.Join(bin, "fetch-artifact.sh")
	body := "#!/bin/sh\n{ echo \"args=$*\"; echo \"file=$FETCH_RESULTS_TOKEN_FILE\"; echo \"token=$(cat \"$FETCH_RESULTS_TOKEN_FILE\")\"; } >> " + got + "\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("runtime-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GITHUB_RUN_ID", "49198198654")
	t.Setenv("GITHUB_REPOSITORY", "cloudburrow/cloudburrow")
	t.Setenv("KINDBLOCK_FETCH_SCRIPT", script)
	t.Setenv("FETCH_RESULTS_TOKEN_FILE", tokenFile)
	root := t.TempDir()
	f, err := newFetcher(root)
	if err != nil {
		t.Fatal(err)
	}
	// "Drop the artifact service token", before the tests.
	if err := os.Remove(tokenFile); err != nil {
		t.Fatal(err)
	}
	for _, g := range []string{"gke", "workloads"} {
		if err := f.fetch(context.Background(), g); err != nil {
			t.Fatalf("fetch %s: %v", g, err)
		}
	}
	b, _ := os.ReadFile(got)
	want := "args=" + filepath.Join(root, "gke") + " node-images-gke\nfile=/dev/fd/3\ntoken=runtime-token\n" +
		"args=" + filepath.Join(root, "workloads") + " node-images-workloads\nfile=/dev/fd/3\ntoken=runtime-token\n"
	if string(b) != want {
		t.Errorf("the script saw:\n%s\nwant:\n%s", b, want)
	}

	// A token file named but unreadable is an error at the start, during
	// setup, not a fetch that fails later.
	if _, err := newFetcher(root); err == nil || !strings.Contains(err.Error(), "results service token file") {
		t.Errorf("newFetcher with the token file gone: %v", err)
	}
}
