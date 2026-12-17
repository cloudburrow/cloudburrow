package repo

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestCompatInstanceGateCountsBrowserTests: ci.yml's second "setup ran
// long" gate, once the part's instance is up, holds what is left of the
// part's time to every test still to run on it, its browser tests
// included. Main run 49268166348's run 21/29 (Landing 220): a slow
// runner's setup (216 s) and `up` (230 s) left 309 s, the gate counted
// only the 297 s of compat tests, and the part's browser test (53 s
// planned) then had 38 s and timed out in its last subtest. Counting the
// browser test too (350 s), the part refuses before any test and is
// retried on a new runner (#2902).
func TestCompatInstanceGateCountsBrowserTests(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "compat-shards.sh"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	durations := filepath.Join(dir, "durations.tsv")
	items := filepath.Join(dir, "items")
	if err := os.WriteFile(durations, []byte("# test rows\n"+
		"run\tc\tTestCompatA\t200\n"+
		"run\tc\tTestCompatB\t97\n"+
		"run\tb\tTestBrowserWCAG\t53\n"+
		"run\tw\tTestWalkThrough\t40\n"+
		"run\tx\tstandin\t100\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(items, []byte("c\tTestCompatA\nb\tTestBrowserWCAG\nx\tstandin\nc\tTestCompatB\nw\tTestWalkThrough\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	prog := `set -eu; COMPAT_DURATIONS=$2; . "$1"; compat_part_tests "$3" > "$4/tests"; echo "tests:"; cat "$4/tests"; echo "planned=$(compat_part_seconds run "$4/tests")"`
	out, err := exec.Command(bash, "-c", prog, "bash", script, durations, items, dir).CombinedOutput()
	if err != nil {
		t.Fatalf("compat_part_tests: %v\n%s", err, out)
	}
	// 200 + 53 + 97 + 40, and the walk-through phase's own setup and
	// checks beside its test (COMPAT_WALK_PHASE_SECONDS, 190; #3048).
	want := "tests:\nc\tTestCompatA\nb\tTestBrowserWCAG\nc\tTestCompatB\nw\tTestWalkThrough\nplanned=580\n"
	if string(out) != want {
		t.Errorf("compat_part_tests and compat_part_seconds printed\n%s\nwant\n%s(the compat, browser and walk-through tests, not the shard's steps)", out, want)
	}

	// The gate after `up` plans the part's tests, not its compat tests
	// alone.
	ci := readWorkflow(t, "ci.yml")
	gate := strings.Index(ci, `and left this part's compat and browser tests $left_c s`)
	if gate < 0 {
		t.Fatal("ci.yml has no \"setup ran long\" gate after the instance's start naming the part's compat and browser tests")
	}
	before := ci[:gate]
	if i := strings.LastIndex(before, "\n            if [ -s \"$PART_DIR/c\" ]; then"); i >= 0 {
		before = before[i:]
	}
	for _, s := range []string{
		`compat_part_tests "$RUNNER_TEMP/part/items" > part-tests.tsv`,
		`planned_c=$(compat_part_seconds "$SHARD" part-tests.tsv)`,
	} {
		if !strings.Contains(before, s) {
			t.Errorf("the gate after the instance's start does not run %s", s)
		}
	}
	if strings.Contains(ci, `grep "^c$(printf '\t')" "$RUNNER_TEMP/part/items"`) {
		t.Error("ci.yml still plans the gate after the instance's start from the part's compat tests alone")
	}
}
