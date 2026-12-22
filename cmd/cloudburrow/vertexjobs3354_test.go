package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestParallelTrialsLoadOneImage3354 (#3354): two hyperparameter tuning
// trials of one Agent Platform job loaded the same Artifact Registry image
// into Docker at once, and the second failed with "AlreadyExists: image
// ...: already exists". The docker here fails a load of an image that
// already exists the way containerd's image store does; every trial's load
// now succeeds and docker load runs once.
func TestParallelTrialsLoadOneImage3354(t *testing.T) {
	dir := t.TempDir()
	const ref = "us-central1-docker.pkg.dev/p/r/trainer:test"
	bin := loadDockerScript(t, `D=`+dir+`
case "$1" in
image) [ -d "$D/image" ] && exit 0; exit 1 ;;
load)
  cat >/dev/null
  echo load >>"$D/loads"
  sleep 0.2
  mkdir "$D/image" 2>/dev/null && exit 0
  echo 'AlreadyExists: image "`+ref+`": already exists' >&2
  exit 1 ;;
esac
exit 2`)
	const trials = 4
	var wg sync.WaitGroup
	errs := make([]error, trials)
	for i := range trials {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = dockerLoad(context.Background(), bin, ref, ref, func(w io.Writer) error {
				_, err := w.Write([]byte("image tarball"))
				return err
			})
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("trial %d's image load = %v, want nil", i, err)
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, "loads"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), "load\n"); n != 1 {
		t.Errorf("%d trials ran docker load %d times, want 1", trials, n)
	}
}
