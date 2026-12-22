package dockerload

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDocker is a docker binary over dir: `image inspect` succeeds once the
// image is there (dir/image exists); `load` reads its input, records
// itself in dir/loads, waits a moment (as a real load takes a while), and
// then creates the image, failing as containerd's image store does when a
// concurrent load created it first.
func fakeDocker(t *testing.T, loadExtra string) (bin, dir string) {
	t.Helper()
	dir = t.TempDir()
	bin = filepath.Join(dir, "docker")
	script := `#!/bin/sh
D=` + dir + `
case "$1" in
image) [ -d "$D/image" ] && echo sha256:abc && exit 0; exit 1 ;;
load)
  cat >/dev/null
  echo load >>"$D/loads"
  ` + loadExtra + `
  sleep 0.2
  if ! mkdir "$D/image" 2>/dev/null; then
    echo "AlreadyExists: image \"us-central1-docker.pkg.dev/p/r/trainer:test\": already exists" >&2
    exit 1
  fi
  echo "Loaded image: us-central1-docker.pkg.dev/p/r/trainer:test"
  exit 0 ;;
esac
exit 2
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, dir
}

func tarball(w io.Writer) error {
	_, err := w.Write([]byte("image tarball"))
	return err
}

func loads(t *testing.T, dir string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "loads"))
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "load\n")
}

const ref = "us-central1-docker.pkg.dev/p/r/trainer:test"

// TestConcurrentLoadsOfOneImage3354 (#3354): two hyperparameter tuning
// trials of one Agent Platform job loaded the same Artifact Registry image
// at once, and the second failed with AlreadyExists. Every concurrent load
// of one image now succeeds, and the image is loaded once.
func TestConcurrentLoadsOfOneImage3354(t *testing.T) {
	bin, dir := fakeDocker(t, "")
	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = Load(context.Background(), bin, ref, tarball)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("load %d of %d concurrent loads of one image = %v, want nil", i, n, err)
		}
	}
	if got := loads(t, dir); got != 1 {
		t.Errorf("%d concurrent loads of one image ran docker load %d times, want 1", n, got)
	}
}

// TestLoadRacedByAnotherProcess3354: a load that fails because another
// process (another instance on the same Docker) created the image first
// counts as loaded.
func TestLoadRacedByAnotherProcess3354(t *testing.T) {
	bin, dir := fakeDocker(t, `mkdir "$D/image"`)
	if err := Load(context.Background(), bin, ref, tarball); err != nil {
		t.Errorf("load raced by another process = %v, want nil", err)
	}
	if got := loads(t, dir); got != 1 {
		t.Errorf("docker load ran %d times, want 1", got)
	}
}

// TestLoadPresentImage3354: an image already in Docker is not loaded again.
func TestLoadPresentImage3354(t *testing.T) {
	bin, dir := fakeDocker(t, "")
	if err := os.Mkdir(filepath.Join(dir, "image"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Load(context.Background(), bin, ref, tarball); err != nil {
		t.Fatalf("load of a present image = %v", err)
	}
	if got := loads(t, dir); got != 0 {
		t.Errorf("docker load ran %d times for a present image, want 0", got)
	}
}

// TestLoadFailureReported3354: a load that fails for another reason still
// fails, with what docker load printed.
func TestLoadFailureReported3354(t *testing.T) {
	bin, _ := fakeDocker(t, `echo "open /var/lib/docker/tmp: no space left on device" >&2; exit 1`)
	err := Load(context.Background(), bin, ref, tarball)
	if err == nil || !strings.Contains(err.Error(), "no space left on device") {
		t.Errorf("failed load = %v, want docker load's message", err)
	}
}

// TestLoadWaiterCancelled3354: a caller waiting for another's load of the
// same image gives up when its context is done.
func TestLoadWaiterCancelled3354(t *testing.T) {
	bin, _ := fakeDocker(t, "sleep 2")
	first := make(chan error, 1)
	go func() { first <- Load(context.Background(), bin, ref, tarball) }()
	time.Sleep(300 * time.Millisecond) // the first load holds the image's turn
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := Load(ctx, bin, ref, tarball); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waiting load whose context ended = %v, want context.DeadlineExceeded", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("waiting load whose context ended returned after %v", d)
	}
	if err := <-first; err != nil {
		t.Errorf("first load = %v", err)
	}
}
