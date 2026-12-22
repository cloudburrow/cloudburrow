package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// loadDockerScript is a docker binary that runs script and never reads its
// standard input.
func loadDockerScript(t *testing.T, script string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

// endlessTar writes until its writer fails, as tarball.Write does with an
// image larger than the pipe's buffer.
func endlessTar(w io.Writer) error {
	chunk := make([]byte, 32<<10)
	for {
		if _, err := w.Write(chunk); err != nil {
			return err
		}
	}
}

// loadReturns runs dockerLoad and fails if it does not return within a
// minute.
func loadReturns(t *testing.T, ctx context.Context, bin string) error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		done <- dockerLoad(ctx, bin, "us-central1-docker.pkg.dev/p/r/trainer:test", "us-central1-docker.pkg.dev/p/r/trainer:test", endlessTar)
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(time.Minute):
		t.Fatal("dockerLoad never returned: the image stream blocks on a pipe docker load no longer reads")
		return nil
	}
}

// TestDockerLoadCancelledMidStream3088 (#3088): a training pipeline
// cancelled while its image was being loaded from the instance's Artifact
// Registry stayed CANCELLING for good. Cancelling killed `docker load`;
// the image stream then blocked on a pipe nobody read, so the CustomJob's
// run never ended and the pipeline never became CANCELLED.
func TestDockerLoadCancelledMidStream3088(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	if err := loadReturns(t, ctx, loadDockerScript(t, "exec sleep 60")); err == nil {
		t.Error("dockerLoad of a cancelled load = nil, want an error")
	}
}

// TestDockerLoadExitsEarly3088: docker load failing before it has read
// the whole image ends the load with its error instead of hanging.
func TestDockerLoadExitsEarly3088(t *testing.T) {
	if err := loadReturns(t, context.Background(), loadDockerScript(t, "echo 'invalid tar header' >&2; exit 1")); err == nil {
		t.Error("dockerLoad with a failing docker load = nil, want an error")
	}
}
