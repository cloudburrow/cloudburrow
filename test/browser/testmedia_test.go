//go:build browser

package browser

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

// prefetchedMedia returns name from $CLOUDBURROW_TEST_MEDIA, where CI
// fetched test/compat/testdata/media.tsv's files before the tests' cage
// (#2389), checked against want, and true; or false when the variable is
// not set (a developer's run, which fetches it). With it set, a missing or
// different file fails the test rather than fetch from inside the cage.
func prefetchedMedia(t *testing.T, name, want string) ([]byte, bool) {
	t.Helper()
	dir := os.Getenv("CLOUDBURROW_TEST_MEDIA")
	if dir == "" {
		return nil, false
	}
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("%s was not fetched into $CLOUDBURROW_TEST_MEDIA before the cage (ci.yml, \"Fetch the tests' pinned media\"): %v", name, err)
	}
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != want {
		t.Fatalf("$CLOUDBURROW_TEST_MEDIA/%s's SHA-256 is %x, want %s", name, sum, want)
	}
	return b, true
}
