package repo

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// One go test runs a race part's packages, its test binaries one after
// another, and go test's -timeout counts from each binary's own start
// (#3256): main run 50464044560's macOS rest-2 was cancelled at the job's
// 15 minutes, its go test -timeout of what was left at the step's start due
// only for the first binaries. With RACE_DEADLINE, scripts/race-shards.sh
// runs each binary through its exec, on -test.timeout of what is left to
// the deadline when it starts, so Go's timeout panic names a hung test by
// the deadline whichever binary hangs; and writes each binary's start and
// end to RACE_PROGRESS.
func TestRaceDeadlineEndsEveryTestBinary3256(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the workflows' steps run sh on Linux and macOS")
	}
	if testing.Short() {
		t.Skip("builds two test binaries and waits for a deadline")
	}
	// Physical, as race-shards.sh's run gives RACE_ROOT (pwd -P).
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "race-shards.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"go.mod": "module deadline\n\ngo 1.24\n",
		// a passes after 5 s; b hangs. go test's own -timeout is an hour.
		"a/a_test.go": "package a\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nfunc TestSlow(t *testing.T) { time.Sleep(5 * time.Second) }\n",
		"b/b_test.go": "package b\n\nimport \"testing\"\n\nfunc TestHangs(t *testing.T) { select {} }\n",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env := append(os.Environ(), "GOFLAGS=-mod=mod", "GOWORK=off")
	// The packages compiled first, so the deadline counts from the runs.
	warm := exec.Command("go", "test", "-count=1", "-run", "^$", "./...")
	warm.Dir, warm.Env = dir, env
	if out, err := warm.CombinedOutput(); err != nil {
		t.Fatalf("go test -run '^$': %v\n%s", err, out)
	}
	progress := filepath.Join(dir, "progress.txt")
	const deadlineIn = 12
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	began := time.Now()
	cmd := exec.CommandContext(ctx, "go", "test", "-count=1", "-p", "1", "-timeout", "1h",
		"-exec=sh '"+script+"' exec", "./a", "./b")
	cmd.Dir = dir
	cmd.Env = append(env,
		"RACE_DEADLINE="+strconv.FormatInt(began.Unix()+deadlineIn, 10),
		"RACE_ROOT="+dir,
		"RACE_PROGRESS="+progress)
	cmd.WaitDelay = 10 * time.Second
	out, err := cmd.CombinedOutput()
	took := time.Since(began)
	if err == nil {
		t.Fatalf("go test passed with a hung test:\n%s", out)
	}
	if !regexp.MustCompile(`panic: test timed out after \d+s\s+running tests:\s+TestHangs `).Match(out) {
		t.Errorf("go test's output has no timeout panic naming TestHangs:\n%s", out)
	}
	if !strings.Contains(string(out), "b.TestHangs(") {
		t.Errorf("go test's output has no goroutine stack of TestHangs:\n%s", out)
	}
	// The deadline, a second for its rounding and a few for go test.
	if took > (deadlineIn+8)*time.Second {
		t.Errorf("go test took %s, past RACE_DEADLINE's %d s", took, deadlineIn)
	}
	p, err := os.ReadFile(progress)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`(?m)^start a$`, `(?m)^start b$`, `(?m)^end a 0 \d+$`, `(?m)^end b [1-9]\d* \d+$`} {
		if !regexp.MustCompile(want).Match(p) {
			t.Errorf("RACE_PROGRESS has no line matching %s:\n%s", want, p)
		}
	}
}
