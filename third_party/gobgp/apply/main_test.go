package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const orig = "package p\n\nfunc a() {\n\tx := 1\n\t_ = x\n}\n\nfunc b() {\n\ty := 2\n\t_ = y\n}\n"

const patch = `A description, ignored.

--- a/p/p.go
+++ b/p/p.go
@@ -3,4 +3,5 @@
 func a() {
-	x := 1
+	x := 10
+	x++
 	_ = x
 }
@@ -9,2 +10,2 @@
-	y := 2
+	y := 20
 	_ = y
`

// TestApply: the hunks are applied where they say; a tree that does not
// match is refused and left as it was.
func TestApply(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "p", "p.go")
	if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := applyPatch(dir, patch); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(f)
	want := strings.NewReplacer("x := 1\n", "x := 10\n\tx++\n", "y := 2\n", "y := 20\n").Replace(orig)
	if string(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	// Applied twice, the context no longer matches.
	if err := applyPatch(dir, patch); err == nil || !strings.Contains(err.Error(), "does not apply") {
		t.Fatalf("a second application: %v", err)
	}
	if again, _ := os.ReadFile(f); string(again) != want {
		t.Fatal("a refused patch changed the file")
	}
	for _, bad := range []string{"no diff here\n", "--- a/p/p.go\n+++ b/p/p.go\n@@ -3,4 +3,5 @@\n func a() {\n", "--- a/x\n+++ b/../x\n@@ -1 +1 @@\n-a\n+b\n"} {
		if err := applyPatch(dir, bad); err == nil {
			t.Fatalf("%q applied", bad)
		}
	}
}
