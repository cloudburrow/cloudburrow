//go:build compat

package compat

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// testImageBuildBudget bounds one build of a test image from its own
// Dockerfile (apt from snapshot.debian.org, pip, npm, Maven). Such a
// build takes one to three minutes on a CI runner; each of its network
// steps gives up on a stalled connection and retries by itself (apt's
// Acquire::http::Timeout, Maven 3.8's Wagon read timeout maven.wagon.rto,
// 30 minutes by default and not reached by aether.connector.requestTimeout,
// npm's fetch timeout, 5 minutes by default, curl's --speed-time), so a
// build still running after this is stuck.
const testImageBuildBudget = 6 * time.Minute

// buildTestImage runs docker build with args (the last one the context)
// for image, bounded by testImageBuildBudget, with BuildKit's plain
// progress written to a log of t's. A failed or stuck build fails the
// test with the log's last lines, which name the step that failed or
// stalled. Main run 47565211487: the envdns and sqlpscconnectors builds
// hung, with CombinedOutput's buffer, until the part's 10-minute test
// timeout, which printed nothing of the build.
func buildTestImage(ctx context.Context, t *testing.T, image string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, testImageBuildBudget)
	defer cancel()
	logPath := filepath.Join(t.TempDir(), "docker-build.log")
	f, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "docker", append([]string{"build", "--progress=plain", "-t", image}, args...)...)
	cmd.Stdout, cmd.Stderr = f, f
	cmd.WaitDelay = 10 * time.Second
	start := time.Now()
	err = cmd.Run()
	f.Close()
	if err != nil {
		why := err.Error()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			why = fmt.Sprintf("still building after %s, stopped", testImageBuildBudget)
		}
		b, _ := os.ReadFile(logPath)
		t.Fatalf("build %s: %s; the build's last lines:\n%s", image, why, lastLines(string(b), 60))
	}
	t.Logf("built %s in %s", image, time.Since(start).Round(time.Second))
}
