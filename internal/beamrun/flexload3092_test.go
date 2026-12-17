package beamrun

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/random"
)

// fakeDocker puts a docker first on PATH that runs script and never reads
// its standard input.
func fakeDocker3092(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// loadReturns runs load with an image larger than a pipe's buffer and
// fails if it does not return within a minute.
func loadReturns3092(t *testing.T, ctx context.Context) error {
	t.Helper()
	img, err := random.Image(1<<20, 2)
	if err != nil {
		t.Fatal(err)
	}
	tag, err := name.NewTag("cloudburrow-flex/test:3092")
	if err != nil {
		t.Fatal(err)
	}
	d := &Docker{Instance: "test3092"}
	done := make(chan error, 1)
	go func() { done <- d.load(ctx, tag, img) }()
	select {
	case err := <-done:
		return err
	case <-time.After(time.Minute):
		t.Fatal("load never returned: the image stream blocks on a pipe docker load no longer reads")
		return nil
	}
}

// TestFlexTemplateLoadCancelled3092 (#3092): a Flex Template job
// cancelled while its template's image was being loaded killed `docker
// load`, and the image's write then blocked for good on a pipe nothing
// read.
func TestFlexTemplateLoadCancelled3092(t *testing.T) {
	fakeDocker3092(t, "exec sleep 60")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(200*time.Millisecond, cancel)
	if err := loadReturns3092(t, ctx); err == nil {
		t.Error("load of a cancelled docker load = nil, want an error")
	}
}

// TestFlexTemplateLoadExitsEarly3092: docker load failing before it has
// read the whole image ends the load with its error.
func TestFlexTemplateLoadExitsEarly3092(t *testing.T) {
	fakeDocker3092(t, "echo 'invalid tar header' >&2; exit 1")
	if err := loadReturns3092(t, context.Background()); err == nil {
		t.Error("load with a failing docker load = nil, want an error")
	}
}
