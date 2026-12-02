package repo

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestCompatBinariesRunOnlyInTheCage2389 (#2389): the test binaries that
// build Google's official Go clients in process (compat.test, browser.test,
// test/e2e's and test/k8s's) run behind test/tools/gocage's network-layer
// block wherever ci.yml, its sibling workflows, the Makefile and
// verify-local.sh run them:
//
//   - test_bin (.github/scripts/test-bin.sh) runs a binary through $GOCAGE
//     -mode require when GOCAGE is set, and every workflow that sources it
//     sets GOCAGE;
//   - every go test of those packages that runs tests (not -c, not -list)
//     passes -exec through the cage, and no workflow runs a test binary
//     other than through test_bin, but for -test.list;
//   - the Makefile's test-compat, test-e2e and test-browser recipes run
//     through -exec $(GOCAGE);
//   - the test-binaries jobs build gocage, and ci.yml's storage shard, and
//     only it, runs the escape probe (CLOUDBURROW_TEST_GOCAGE_PROBE).
func TestCompatBinariesRunOnlyInTheCage2389(t *testing.T) {
	read := func(p string) string {
		t.Helper()
		b, err := os.ReadFile(filepath.Join("..", "..", p))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	bin := read(".github/scripts/test-bin.sh")
	if !strings.Contains(bin, `"$GOCAGE" -mode require -- "$bin"`) {
		t.Error("test_bin does not run the binary through \"$GOCAGE\" -mode require")
	}

	// A go test that runs the client packages' tests.
	clientTest := regexp.MustCompile(`go test\b[^\n|]*-tags[= ]"?(compat|browser|e2e)\b|go test\b[^\n|]*\./test/k8s\b`)
	compiles := regexp.MustCompile(`go test\b[^\n|]* (-c|-list)\b`)
	caged := regexp.MustCompile(`-exec "?\$\{?GOCAGE|-exec \$\(GOCAGE\)`)
	// A test binary run directly rather than through test_bin.
	direct := regexp.MustCompile(`(^|[\s;(&|])"?\$(COMPAT_TEST|BROWSER_TEST|\{?RUNNER_TEMP\}?/test-binaries/(compat|browser)\.test)"?\s`)
	check := func(name, text string) {
		for i, l := range strings.Split(text, "\n") {
			s := strings.TrimSpace(l)
			if strings.HasPrefix(s, "#") {
				continue
			}
			if clientTest.MatchString(s) && !compiles.MatchString(s) && !caged.MatchString(s) {
				t.Errorf("%s:%d runs a client test package outside the cage (go test -exec \"$GOCAGE\"): %s", name, i+1, s)
			}
			if m := direct.FindString(s); m != "" && !compiles.MatchString(s) && !strings.Contains(s, "-test.list") && !strings.Contains(s, "test_bin ") &&
				!strings.Contains(s, `"$GOCAGE" -mode require --`) && !strings.Contains(s, `${GOCAGE:+"$GOCAGE" -mode require --}`) {
				t.Errorf("%s:%d runs a test binary other than through test_bin or the cage: %s", name, i+1, s)
			}
		}
	}

	files, err := filepath.Glob(filepath.Join(workflowsDir, "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		text := string(b)
		name := filepath.Base(f)
		check(name, text)
		if strings.Contains(text, ".github/scripts/test-bin.sh") && !regexp.MustCompile(`GOCAGE=\S*gocage`).MatchString(text) {
			t.Errorf("%s sources test-bin.sh but never sets GOCAGE: its test binaries would run without the block", name)
		}
		if strings.Contains(text, "test-binaries/sink ./test/compat/testdata/egress/sink") &&
			!strings.Contains(text, `go build -o "$RUNNER_TEMP/test-binaries/gocage" ./test/tools/gocage`) {
			t.Errorf("%s's test-binaries job does not build gocage", name)
		}
		probe := strings.Count(text, "CLOUDBURROW_TEST_GOCAGE_PROBE=1")
		if name == "ci.yml" && (probe != 1 || !strings.Contains(text, `if [ "$SHARD" = storage ]; then export CLOUDBURROW_TEST_GOCAGE_PROBE=1; fi`)) {
			t.Error("ci.yml does not run the escape probe in the storage shard alone")
		}
		if name != "ci.yml" && probe != 0 {
			t.Errorf("%s runs the escape probe; only ci.yml's storage shard does", name)
		}
	}
	for _, p := range []string{"scripts/verify-local.sh", "scripts/remote-compute-shard.sh", "Makefile"} {
		check(p, read(p))
	}

	mk := read("Makefile")
	for _, c := range []struct{ target, tag string }{{"test-compat", "compat"}, {"test-e2e", "e2e"}, {"test-browser", "browser"}} {
		recipe := makeRecipe(mk, c.target)
		if !strings.Contains(recipe, "go test -tags="+c.tag+" -exec $(GOCAGE) ") {
			t.Errorf("make %s does not run through -exec $(GOCAGE):\n%s", c.target, recipe)
		}
	}
	if !regexp.MustCompile(`(?m)^GOCAGE \?= \$\(abspath \$\(BIN_DIR\)/gocage\)$`).MatchString(mk) {
		t.Error("the Makefile's GOCAGE default is not $(abspath $(BIN_DIR)/gocage)")
	}
}
