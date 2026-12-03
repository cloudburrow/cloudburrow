package hostmount

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestTreeLocalComputeIsTheDirectory: with local compute a Tree's entries
// are bind mounts, Push and Sync do nothing, WriteInPlace writes the file.
func TestTreeLocalComputeIsTheDirectory(t *testing.T) {
	SetRemote(nil)
	ctx := context.Background()
	dir := t.TempDir()
	tr, err := Tree(ctx, dir, "hosts")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(tr.Sub("conf", "/cb-conf", true), " "); got != "-v "+filepath.Join(dir, "conf")+":/cb-conf:ro" {
		t.Fatalf("Sub %q", got)
	}
	if got := strings.Join(tr.Sub("", "/cb", false), " "); got != "-v "+dir+":/cb" {
		t.Fatalf("Sub of the root %q", got)
	}
	if err := tr.WriteInPlace(ctx, "hosts", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "hosts")); string(b) != "x" {
		t.Fatalf("hosts %q", b)
	}
	if tr.Push(ctx) != nil || tr.Sync(ctx) != nil || DropUnder(ctx, dir) != nil {
		t.Fatal("a local tree's Push, Sync or DropUnder did something")
	}
	if err := tr.WriteInPlace(ctx, "../escape", nil); err == nil {
		t.Fatal("WriteInPlace wrote outside the tree")
	}
}
