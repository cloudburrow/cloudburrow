package repo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/tools/clilicences/bundle"
	"github.com/google/licensecheck"
)

// TestSpannerEmulatorLicenceBundle (#2719): the patched Spanner emulator's
// licence bundle holds the licences of what emulator_main and gateway_main
// link (third_party/spanner-emulator/licences/bundle.sh), not every
// LICENSE and COPYING file the Bazel build fetched, and every step that
// makes or ships it checks it for GPL-family texts with
// tools/spannerlicences -check: the build script before it writes an
// archive, spanner-emulator-publish.yml before it publishes, and
// release.yml before it ships LICENSES-spanner-emulator.txt.
func TestSpannerEmulatorLicenceBundle(t *testing.T) {
	root := repoRoot(t)
	read := func(p string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(root, p))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	tail := read("third_party/spanner-emulator/Dockerfile.tail")
	if strings.Contains(tail, "bazel-src/external") {
		t.Error("Dockerfile.tail still collects every licence file under bazel-src/external")
	}
	if !strings.Contains(tail, "bash cloudburrow_licences/bundle.sh /src/cloudburrow_licences -c opt --") {
		t.Error("Dockerfile.tail's compile stage does not write the licence bundle with licences/bundle.sh")
	}
	sh := read("third_party/spanner-emulator/licences/bundle.sh")
	if !strings.Contains(sh, "--notool_deps") || !strings.Contains(sh, "kind('source file', deps(") {
		t.Error("licences/bundle.sh does not take the linked sources from bazel cquery --notool_deps")
	}

	script := read("scripts/spanner-emulator-binaries.sh")
	for _, want := range []string{
		`cp -R "$dir/licences" "$src/cloudburrow_licences"`,
		`go run ./tools/spannerlicences -check "$bin/licenses.txt.gz"`,
		"find licences -type f | LC_ALL=C sort",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("scripts/spanner-emulator-binaries.sh lacks %q", want)
		}
	}
	// The check comes before the archive is written.
	if strings.Index(script, "tools/spannerlicences -check") > strings.Index(script, `tar -czf "$archive"`) {
		t.Error("scripts/spanner-emulator-binaries.sh writes the archive before it checks the licence bundle")
	}

	_, pub := workflowJobs(t, "spanner-emulator-publish.yml")
	for _, job := range []string{"build", "publish"} {
		if !strings.Contains(pub[job], "actions/setup-go@") {
			t.Errorf("spanner-emulator-publish.yml's %s job sets up no Go for tools/spannerlicences", job)
		}
	}
	if !strings.Contains(pub["publish"], "go run ./tools/spannerlicences -check") {
		t.Error("spanner-emulator-publish.yml's publish job does not check the licence bundles it publishes")
	}
	_, rel := workflowJobs(t, "release.yml")
	found := false
	for _, job := range rel {
		if strings.Contains(job, `go run ./tools/spannerlicences -check "dist/${NAME}/LICENSES-spanner-emulator.txt"`) {
			found = true
		}
	}
	if !found {
		t.Error("release.yml does not check LICENSES-spanner-emulator.txt with tools/spannerlicences -check")
	}

	// Each upstream licence licences/ adds is one licensecheck recognises,
	// none of the GPL family.
	dir := filepath.Join(root, "third_party", "spanner-emulator", "licences")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name(), "LICENSE"))
		if err != nil {
			t.Error(err)
			continue
		}
		matches := licensecheck.Scan(b).Match
		if len(matches) == 0 {
			t.Errorf("licences/%s/LICENSE: licensecheck recognises no licence", e.Name())
		}
		for _, m := range matches {
			if bundle.Forbidden(m.ID) {
				t.Errorf("licences/%s/LICENSE is %s", e.Name(), m.ID)
			}
		}
	}
}
