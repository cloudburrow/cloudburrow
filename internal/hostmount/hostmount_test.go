package hostmount

import (
	"context"
	"strings"
	"testing"
)

func TestLocalComputeBindsThePath(t *testing.T) {
	SetRemote(nil)
	dir := t.TempDir()
	m, err := Bind(context.Background(), dir, "/model", ReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(m.Args(), " "); got != "-v "+dir+":/model:ro" {
		t.Fatalf("args %q", got)
	}
	w, _ := Bind(context.Background(), dir, "/out", ReadWrite)
	if got := strings.Join(w.Args(), " "); got != "-v "+dir+":/out" {
		t.Fatalf("args %q", got)
	}
	if err := w.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	w.Release()
}

func TestVolumeNames(t *testing.T) {
	a := volumeName("lab", "/x", false, false)
	if a != volumeName("lab", "/x", false, false) || a == volumeName("lab", "/x", true, false) || a == volumeName("other", "/x", false, false) {
		t.Fatal("a path's volume is not one per instance, path and writability")
	}
	if !strings.HasPrefix(a, "cb-mount-lab-") || volumeName("lab", "/x", false, true) == volumeName("lab", "/x", false, true) {
		t.Fatalf("names %s", a)
	}
}

func TestWithinRefusesEscapes(t *testing.T) {
	for _, n := range []string{"../x", "/../../etc/passwd", "."} {
		if rel, _, ok := within("/root", n); ok && strings.HasPrefix(rel, "..") {
			t.Fatalf("%q escapes as %q", n, rel)
		}
	}
	if rel, dst, ok := within("/root", "a/../b"); !ok || rel != "b" || dst != "/root/b" {
		t.Fatalf("%v %v %v", rel, dst, ok)
	}
}
