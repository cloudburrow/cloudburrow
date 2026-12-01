//go:build integration

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// integrationCLI returns the CLI binary the integration tests that run it as
// a separate process use (TestStopLeavesNoInstanceImages,
// TestTwoInstancesRunSideBySideWithAPortBase,
// TestPrefetchThenUpOfflineWithNoEgress). CLOUDBURROW_TEST_CLI names a
// CLI already built from this checkout, as cli-integration.yml's shard jobs
// and offline.yml's offline job pass the one their cli job built (#2334):
// those jobs run a test binary
// compiled elsewhere and have no Go build cache, so a go build there would
// take as long as the job's every test. Without it the CLI is built here,
// from this package, with its embedded binaries as they are.
func integrationCLI(t *testing.T) string {
	t.Helper()
	if bin := os.Getenv("CLOUDBURROW_TEST_CLI"); bin != "" {
		if _, err := os.Stat(bin); err != nil {
			t.Fatalf("CLOUDBURROW_TEST_CLI: %v", err)
		}
		return bin
	}
	bin := filepath.Join(t.TempDir(), "cloudburrow")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}
