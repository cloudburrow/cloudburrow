//go:build compat

package compat

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

// EnvTestMedia is the directory CI fetched testdata/media.tsv's files into
// before the tests' cage (#2389).
const EnvTestMedia = "CLOUDBURROW_TEST_MEDIA"

// prefetchedMedia returns name from $CLOUDBURROW_TEST_MEDIA, checked
// against want (its SHA-256), and true; or false when the variable is not
// set (a developer's run, which fetches it). With the variable set a
// missing or different file fails the test: inside the cage a fetch would
// only be refused and counted.
func prefetchedMedia(t *testing.T, name, want string) ([]byte, bool) {
	t.Helper()
	dir := os.Getenv(EnvTestMedia)
	if dir == "" {
		return nil, false
	}
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("%s was not fetched into $%s before the cage (ci.yml, \"Fetch the tests' pinned media\"; test/compat/testdata/media.tsv): %v; this test fetches nothing from inside the cage", name, EnvTestMedia, err)
	}
	if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != want {
		t.Fatalf("$%s/%s's SHA-256 is %x, want %s", EnvTestMedia, name, sum, want)
	}
	return b, true
}
