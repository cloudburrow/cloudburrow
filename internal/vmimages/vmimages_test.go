package vmimages

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// TestLoadWithoutASavedImage: with CLOUDBURROW_VM_IMAGES unset, or naming
// a directory without the family's tar, Load loads nothing and says so,
// so the CLI builds the image as before.
func TestLoadWithoutASavedImage(t *testing.T) {
	img := compute.PublicImages[0]
	t.Setenv(DirEnv, "")
	if path, ok, err := Load(context.Background(), img); path != "" || ok || err != nil {
		t.Fatalf("unset: %q %v %v", path, ok, err)
	}
	dir := t.TempDir()
	t.Setenv(DirEnv, dir)
	path, ok, err := Load(context.Background(), img)
	if want := filepath.Join(dir, img.Family+".tar"); path != want || ok || err != nil {
		t.Fatalf("empty directory: %q %v %v, want %q false nil", path, ok, err, want)
	}
}
