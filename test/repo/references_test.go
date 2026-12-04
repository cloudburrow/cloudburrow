// Package repo holds checks over the repository's own files.
package repo

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// retired names an upstream component that no longer backs anything:
// fake-gcs-server, replaced by CloudBurrow's own Cloud Storage server
// (#485, #519).
var retired = regexp.MustCompile(`(?i)fake-?gcs|fsouza`)

// TestNoFakeGCSServerReferences (#519): no tracked file outside docs/ names
// fake-gcs-server. The docs keep its history (ADRs, the upstream evaluation,
// measurements); code, configuration, manifests and tests do not.
func TestNoFakeGCSServerReferences(t *testing.T) {
	root, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Skipf("not a git checkout: %v", err)
	}
	dir := strings.TrimSpace(string(root))
	out, err := exec.Command("git", "-C", dir, "ls-files", "-z").Output()
	if err != nil {
		t.Fatal(err)
	}
	self := "test/repo/references_test.go"
	// The BigQuery emulator CloudBurrow builds (#1061) depends on
	// fake-gcs-server itself; its go.sum records the module's sums, and
	// nothing of CloudBurrow's uses it.
	// Apache Beam's GCS filesystem tests import it too, so the Dataflow Go
	// pipeline module's go.sum (#2215) records its sums; no package that
	// module builds imports it.
	upstream := map[string]bool{"third_party/bigquery-emulator/go.sum": true, "testdata/dataflowgo/go.sum": true}
	// An upgrade from a release that ran fake-gcs-server (v0.1.0) has to
	// find that server's container and volume layout by name to copy its
	// buckets out (#1606); nothing else of CloudBurrow's names it.
	migration := map[string]bool{"cmd/cloudburrow/earlierstorage.go": true}
	for _, f := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		if f == "" || f == self || upstream[f] || migration[f] || strings.HasPrefix(f, "docs/") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			continue // deleted in the working tree
		}
		if bytes.IndexByte(b, 0) >= 0 {
			continue // binary
		}
		for i, line := range strings.Split(string(b), "\n") {
			// This test's own name is no reference: scripts/race-shards.sh
			// weighs it to split test/repo's tests.
			if retired.MatchString(strings.ReplaceAll(line, "TestNoFakeGCSServerReferences", "")) {
				t.Errorf("%s:%d names fake-gcs-server: %s", f, i+1, strings.TrimSpace(line))
			}
		}
	}
}
