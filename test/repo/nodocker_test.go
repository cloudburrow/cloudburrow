package repo

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// execDocker is a test's own run of the docker CLI.
var execDocker = regexp.MustCompile(`exec\.Command(Context)?\([^)]*"docker"`)

// dockerOptIns are the unit-test files that run docker themselves outside a
// guarded package, each only when the variable named is set: the stand-in
// shard (scripts/remote-compute-shard.sh) and the model images' jobs set
// them. Each skips without it.
var dockerOptIns = map[string]string{
	"internal/remotecompute/byocstandin_test.go":          "envStandInContainer",
	"internal/remotecompute/carry_resume_standin_test.go": "envRemoteImage",
	"internal/remotecompute/carry_standin_test.go":        "envRemoteImage",
	"internal/remotecompute/direct_standin_test.go":       "envStandInContainer",
	"internal/remotecompute/movespeed_standin_test.go":    "envMoveSpeedImage",
	"internal/bigqueryfront/modelexport_test.go":          "CLOUDBURROW_TFCONVERT_IMAGE",
	"internal/bigqueryfront/modelexporttransform_test.go": "CLOUDBURROW_TFCONVERT_IMAGE",
}

// TestUnitTestsNeverReachDocker (#2397): a unit test that reads this
// machine's Docker passes or fails by what its image store holds
// (TestOracleFDWAcceptancePlumbedToTheBuild failed once an AlloyDB image
// had been built). cmd/cloudburrow's and internal/hostmount's TestMain run
// their tests under internal/nodocker's guard, which fails the run when one
// reaches docker; elsewhere a unit test runs docker itself only in an
// integration-tagged file or as an opt-in test listed in dockerOptIns.
func TestUnitTestsNeverReachDocker(t *testing.T) {
	root := filepath.Join("..", "..")
	read := func(rel string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	if s := read("cmd/cloudburrow/detach_test.go"); !strings.Contains(s, "os.Exit(hermeticMain(m))") {
		t.Error("cmd/cloudburrow's TestMain does not run its tests through hermeticMain")
	}
	if s := read("cmd/cloudburrow/hermetic_test.go"); !strings.Contains(s, "return nodocker.Main(m") {
		t.Error("cmd/cloudburrow's hermeticMain does not run its tests under nodocker.Main")
	}
	if s := read("internal/hostmount/nodocker_test.go"); !strings.Contains(s, "os.Exit(nodocker.Main(m))") {
		t.Error("internal/hostmount's TestMain does not run its tests under nodocker.Main")
	}

	guarded := map[string]bool{}
	var direct []string
	for _, top := range []string{"cmd", "internal", "tools"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if n := d.Name(); n == "testdata" || n == "node_modules" || strings.HasPrefix(n, ".") {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(p, "_test.go") {
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			src := string(b)
			if strings.HasPrefix(src, "//go:build integration") {
				return nil
			}
			rel, _ := filepath.Rel(root, p)
			rel = filepath.ToSlash(rel)
			if strings.Contains(src, "nodocker.Main(m") {
				guarded[filepath.ToSlash(filepath.Dir(rel))] = true
			}
			if execDocker.MatchString(src) {
				direct = append(direct, rel)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	sort.Strings(direct)
	seen := map[string]bool{}
	for _, rel := range direct {
		seen[rel] = true
		if guarded[filepath.ToSlash(filepath.Dir(rel))] || rel == "internal/nodocker/nodocker_test.go" {
			continue
		}
		gate, ok := dockerOptIns[rel]
		if !ok {
			t.Errorf("%s runs docker in a unit test: give it a fake, or make it an integration test (//go:build integration), "+
				"or an opt-in test gated on a variable and listed in dockerOptIns", rel)
			continue
		}
		if src := read(rel); !strings.Contains(src, gate) || !strings.Contains(src, "t.Skip") {
			t.Errorf("%s is listed as an opt-in on %s, but does not skip without it", rel, gate)
		}
	}
	for rel := range dockerOptIns {
		if !seen[rel] {
			t.Errorf("dockerOptIns lists %s, which no longer runs docker: remove it", rel)
		}
	}
}
