package images

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An image published for one platform only (MySQL 5.6's server, linux/amd64)
// is imported into an arm64 node for that platform, which ctr otherwise
// leaves out; without a Platform the import names none (#2768).
func TestImportArchiveIntoForItsOwnPlatform2768(t *testing.T) {
	t.Parallel()
	archive := filepath.Join(t.TempDir(), "img.tar")
	if err := os.WriteFile(archive, []byte("archive"), 0o644); err != nil {
		t.Fatal(err)
	}
	for platform, want := range map[string]string{
		"linux/amd64": "ctr --namespace=k8s.io images import --snapshotter=overlayfs --platform linux/amd64 /var/cloudburrow-import-",
		"":            "ctr --namespace=k8s.io images import --snapshotter=overlayfs /var/cloudburrow-import-",
	} {
		r := &nodeRunner{}
		l := &Loader{Runner: r, Platform: platform}
		if err := l.ImportArchiveInto(context.Background(), "node-1", archive, "gcr.io/x/img@sha256:1"); err != nil {
			t.Fatalf("platform %q: %v", platform, err)
		}
		found := false
		for _, c := range r.calls {
			found = found || strings.Contains(c, want)
		}
		if !found {
			t.Errorf("platform %q: no %q in:\n%s", platform, want, strings.Join(r.calls, "\n"))
		}
	}
}
