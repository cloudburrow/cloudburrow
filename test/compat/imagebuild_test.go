//go:build compat

package compat

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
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

// prebuiltTestImage returns testdata/<name>'s image,
// cloudburrow-compat-<name>:<tag>, and the directory, building the image
// when Docker has no such tag. The tag is the hash of the directory's
// regular files, by name, "<name>\x00<size>\x00<bytes>", SHA-256, 12 hex
// digits, so a change to any of them (the Dockerfile, a lockfile) builds a
// new one; .github/scripts/test-image.sh tags it the same way.
//
// CI builds these images once a run (ci.yml's and
// nightly-sql-ephemeral.yml's test-images job, #2806) and the parts that
// run a test of one load it: a build here took 34 s to 3 minutes of a
// part's 480 s, and main run 49089741994's sqlreplicas 2/21 stalled in one
// for 6 minutes. So under CLOUDBURROW_REQUIRE_PREBUILT_TEST_IMAGES, which
// the compat jobs set, a missing image fails the test at once, naming the
// job, and is never built here; developers' runs still build it.
func prebuiltTestImage(ctx context.Context, t *testing.T, name string) (string, string) {
	t.Helper()
	src, err := filepath.Abs(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if e.Type().IsRegular() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	sum := sha256.New()
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(src, n))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(sum, "%s\x00%d\x00", n, len(b))
		sum.Write(b)
	}
	image := fmt.Sprintf("cloudburrow-compat-%s:%x", name, sum.Sum(nil)[:6])
	if exec.CommandContext(ctx, "docker", "image", "inspect", image).Run() != nil {
		if os.Getenv("CLOUDBURROW_REQUIRE_PREBUILT_TEST_IMAGES") != "" {
			t.Fatalf("%s is not in Docker: CI loads it from the test-images job's compat-test-image-%s artifact (.github/scripts/test-image.sh load) and never builds it in a test (CLOUDBURROW_REQUIRE_PREBUILT_TEST_IMAGES); re-run that job, or check that compat_part_test_images (scripts/compat-shards.sh) names this test", image, name)
		}
		buildTestImage(ctx, t, image, src)
	}
	return image, src
}
