//go:build browser

package browser

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

// prebuiltTestImage returns test/compat/testdata/<name>'s image,
// cloudburrow-compat-<name>:<tag>, and the directory, building the image
// when Docker has no such tag: test/compat's prebuiltTestImage, for the
// browser tests that run the same images (#3207). The tag is the hash of
// the directory's regular files, by name, "<name>\x00<size>\x00<bytes>",
// SHA-256, 12 hex digits, as .github/scripts/test-image.sh tags it, so the
// image the compat part loaded (compat_part_test_images, whose lists name
// these browser tests too) is the one found here.
//
// The tests ran these images by their registry references, which the
// runner's Docker lacked, so each docker run or create pulled one inside
// the test, behind gocage's block. Under
// CLOUDBURROW_REQUIRE_PREBUILT_TEST_IMAGES, which the compat jobs set, a
// missing image fails the test at once, naming the job, and is never built
// here; developers' runs still build it. Every docker run or create of one
// passes --pull=never.
func prebuiltTestImage(ctx context.Context, t *testing.T, name string) (string, string) {
	t.Helper()
	src, err := filepath.Abs(filepath.Join("..", "compat", "testdata", name))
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
		bctx, cancel := context.WithTimeout(ctx, 6*time.Minute)
		defer cancel()
		if out, err := exec.CommandContext(bctx, "docker", "build", "--progress=plain", "-t", image, src).CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", image, err, out)
		}
	}
	return image, src
}

// dmsPostgresImage is Cloud SQL's PostgreSQL 15 server image
// (components.CloudSQLPostgres15Image), the prebuilt test image
// testdata/dmspostgres (#3203): the Database Migration Service pages'
// PostgreSQL source and the SSH bastion's base.
func dmsPostgresImage(ctx context.Context, t *testing.T) string {
	t.Helper()
	image, _ := prebuiltTestImage(ctx, t, "dmspostgres")
	return image
}

// dmsMySQLImage is Cloud SQL's MySQL 8.0 server image
// (components.CloudSQLMySQL80Image), the prebuilt test image
// testdata/dmsmysql (#3203): the physical migration page's source.
func dmsMySQLImage(ctx context.Context, t *testing.T) string {
	t.Helper()
	image, _ := prebuiltTestImage(ctx, t, "dmsmysql")
	return image
}

// xtraBackup80Image is Percona XtraBackup 8.0
// (components.XtraBackup80Image), the prebuilt test image
// testdata/xtrabackup80.
func xtraBackup80Image(ctx context.Context, t *testing.T) string {
	t.Helper()
	image, _ := prebuiltTestImage(ctx, t, "xtrabackup80")
	return image
}
