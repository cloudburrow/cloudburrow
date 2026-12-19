package repo

import (
	"bytes"
	"context"
	"io"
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

// A hung test step must never use up its job's timeout-minutes silently
// (#2620): main run 47796761772's memorystore 5/16 hung in its suite step
// until the job was cancelled, and its log, the egress block's logs and the
// diagnostics were never uploaded, so nothing named what hung.
// .github/scripts/watchdog.sh stops such a step at STEP_DEADLINE, naming
// its running tests, with every goroutine's stack; go test's own -timeout
// ends at JOB_DEADLINE, before it.

// watchdogReserve is what a job keeps after its watchdog's deadline: the
// watchdog's own stop (SIGQUIT, at most 10 s for the stacks, SIGTERM, 5 s,
// SIGKILL: 15 s and the ps calls) and then the failure path's steps, which
// took at most 33 s together in the 29 failed compat jobs of main's last 40
// runs before #2620 (the egress block's check 2 s, three uploads 2 s each,
// diagnose 4 s, the teardown 21 s). 90 s is that 48 s with nearly half
// again to spare, for a slow upload.
const watchdogReserve = 90

// watchdogGoMargin is how long before the watchdog go test's own -timeout
// fires: its panic names the running tests and prints the stacks, and the
// step fails on it, before anything is stopped from outside.
const watchdogGoMargin = 30

type deadlineJob struct{ file, id string }

// The jobs that start an instance and run a suite on it, and ci.yml's race
// unit jobs (#3125: main run 50141835589's macOS rest-6 ran out the job's
// 15 minutes with its go test's 12m timeout not yet due, and uploaded no
// log): each has the deadlines and its test steps the watchdog.
var watchdogJobs = []deadlineJob{
	{"ci.yml", "compat"},
	{"ci.yml", "unit"},
	{"ci.yml", "unit-cli"},
	{"nightly-sql-ephemeral.yml", "sql-ephemeral"},
	{"nightly-sql-ephemeral.yml", "spark"},
	{"nightly-sql-ephemeral.yml", "dataflow"},
	{"functions.yml", "functions"},
	{"offline.yml", "functions"},
	{"arm64.yml", "cluster"},
}

// jobSteps splits a job's text (workflowJobs') into its steps.
func jobSteps(body string) []string {
	_, steps, ok := strings.Cut(body, "\n    steps:")
	if !ok {
		return nil
	}
	var out []string
	for _, line := range strings.Split(steps, "\n") {
		if strings.HasPrefix(line, "      - ") {
			out = append(out, "")
		}
		if len(out) > 0 {
			out[len(out)-1] += line + "\n"
		}
	}
	return out
}

func TestTestStepsEndBeforeTheJobTimeout2620(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "scripts", "watchdog.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "\nWATCHDOG_RESERVE="+strconv.Itoa(watchdogReserve)+"\n") {
		t.Errorf("watchdog.sh's WATCHDOG_RESERVE is not %d", watchdogReserve)
	}
	inScope := map[deadlineJob]bool{}
	for _, j := range watchdogJobs {
		inScope[j] = true
	}
	files, err := filepath.Glob(filepath.Join("..", "..", ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	timeoutLine := regexp.MustCompile(`(?m)^    timeout-minutes: (\d+)$`)
	deadline := func(name string) *regexp.Regexp {
		return regexp.MustCompile(`echo "` + name + `=\$\(\( \$\(date \+%s\) \+ (\d+) \)\)"`)
	}
	stepDeadline, jobDeadline := deadline("STEP_DEADLINE"), deadline("JOB_DEADLINE")
	literalTimeout := regexp.MustCompile(`[ \t]-(test\.)?timeout[ =]["']?[0-9]`)
	starts := regexp.MustCompile(`test_bin "|\./bin/cloudburrow |go test |docker build`)
	for _, f := range files {
		file := filepath.Base(f)
		_, jobs := workflowJobs(t, file)
		for id, body := range jobs {
			job := deadlineJob{file, id}
			uses := strings.Contains(body, "watchdog_start") || strings.Contains(body, `"$(left)"`) ||
				strings.Contains(body, "left() {") || strings.Contains(body, "PART_DEADLINE")
			if strings.Contains(body, "    steps: *compat-steps") {
				// ci.yml's compat-b and compat-c: compat's steps, by alias, so compat's
				// deadlines, which hold only with compat's timeout.
				if file != "ci.yml" || timeoutLine.FindString(body) != timeoutLine.FindString(jobs["compat"]) {
					t.Errorf("%s's %s job runs compat's steps with another timeout-minutes than compat's", file, id)
				}
				continue
			}
			if uses && !inScope[job] {
				t.Errorf("%s's %s job runs tests on the deadlines but is not in watchdogJobs, so nothing checks them", file, id)
				continue
			}
			if !inScope[job] {
				continue
			}
			delete(inScope, job)
			m := timeoutLine.FindStringSubmatch(body)
			if m == nil {
				t.Errorf("%s's %s job has no timeout-minutes", file, id)
				continue
			}
			minutes, _ := strconv.Atoi(m[1])
			steps := jobSteps(body)
			if len(steps) == 0 {
				t.Errorf("%s's %s job has no steps", file, id)
				continue
			}
			// The deadlines come from the job's first step, so they count
			// from (about) the job's start, as timeout-minutes does.
			s, d := stepDeadline.FindStringSubmatch(steps[0]), jobDeadline.FindStringSubmatch(steps[0])
			if s == nil || d == nil {
				t.Errorf("%s's %s job's first step does not write STEP_DEADLINE and JOB_DEADLINE", file, id)
			} else {
				sv, _ := strconv.Atoi(s[1])
				dv, _ := strconv.Atoi(d[1])
				if want := minutes*60 - watchdogReserve; sv != want {
					t.Errorf("%s's %s job: STEP_DEADLINE is %d s after its start, want %d (timeout-minutes %d less the %d s the uploads and teardown need)",
						file, id, sv, want, minutes, watchdogReserve)
				}
				if dv != sv-watchdogGoMargin {
					t.Errorf("%s's %s job: JOB_DEADLINE is %d s after its start, want %d (%d s before STEP_DEADLINE, so go test's own timeout fires first)",
						file, id, dv, sv-watchdogGoMargin, watchdogGoMargin)
				}
			}
			tested := 0
			for _, step := range steps {
				if strings.Contains(step, "left() {") {
					t.Errorf("%s's %s job defines its own left(), not watchdog.sh's, which never runs past STEP_DEADLINE:\n%s", file, id, firstLine(step))
				}
				// A step that runs tests: compat.test or browser.test through
				// test_bin, or a go test on left's timeout.
				if !strings.Contains(step, `test_bin "`) && !strings.Contains(step, `"$(left)"`) {
					continue
				}
				tested++
				w := strings.Index(step, "\n          watchdog_start")
				if !strings.Contains(step, ". .github/scripts/watchdog.sh\n") || w < 0 {
					t.Errorf("%s's %s job: a step that runs tests does not start the watchdog:\n%s", file, id, firstLine(step))
					continue
				}
				if first := starts.FindStringIndex(step); first != nil && first[0] < w {
					t.Errorf("%s's %s job: %s runs %q before it starts the watchdog", file, id, firstLine(step), step[first[0]:first[1]])
				}
				if literalTimeout.MatchString(step) {
					t.Errorf("%s's %s job: %s gives a go test a fixed -timeout, not left's", file, id, firstLine(step))
				}
				// A race part's go test runs its packages' binaries one
				// after another, each -timeout counted from its own start
				// (#3256): RACE_DEADLINE ends them all by JOB_DEADLINE, and
				// RACE_PROGRESS names the running packages to the watchdog,
				// which must see it, so it is exported before the start.
				if strings.Contains(step, "make test-race-part") {
					e := strings.Index(step, "\n          export RACE_DEADLINE=\"$JOB_DEADLINE\" RACE_PROGRESS=\"$RUNNER_TEMP/race-progress.txt\"\n")
					if e < 0 || e > w {
						t.Errorf("%s's %s job: %s does not export RACE_DEADLINE=\"$JOB_DEADLINE\" and RACE_PROGRESS before it starts the watchdog (#3256)", file, id, firstLine(step))
					}
				}
			}
			if tested == 0 {
				t.Errorf("%s's %s job runs no tests: take it out of watchdogJobs", file, id)
			}
		}
	}
	for j := range inScope {
		t.Errorf("%s has no job %s", j.file, j.id)
	}
}

func firstLine(step string) string {
	l, _, _ := strings.Cut(strings.TrimSpace(step), "\n")
	return l
}

// The watchdog itself, against a step whose test hangs and one whose hang
// is outside any test: each is stopped at its deadline, the first naming
// the test with its goroutines' stacks, the second saying no test ran;
// and left never runs past STEP_DEADLINE less 20 s.
func TestWatchdogStopsAHungStep2620(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the workflows' steps run bash on Linux")
	}
	if testing.Short() {
		t.Skip("builds a test binary and waits for two deadlines")
	}
	dir := t.TempDir()
	script, err := filepath.Abs(filepath.Join("..", "..", ".github", "scripts", "watchdog.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"go.mod": "module hang\n\ngo 1.24\n",
		"hang_test.go": `package hang

import "testing"

func TestQuick(t *testing.T) {}

func TestHangs(t *testing.T) { select {} }
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	build := exec.Command("go", "test", "-c", "-o", "hang.test", ".")
	build.Dir = dir
	build.Env = append(os.Environ(), "GOFLAGS=-mod=mod", "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go test -c: %v\n%s", err, out)
	}
	step := func(t *testing.T, body string) (string, time.Duration) {
		t.Helper()
		pre := `set -e
. "` + script + `"
unset PART_DEADLINE RACE_PROGRESS RACE_DEADLINE
now=$(date +%s)
JOB_START=$now STEP_DEADLINE=$(( now + 3 )) JOB_DEADLINE=$(( now + 1 ))
`
		// The step's output is a pipe of the test's own, not
		// CombinedOutput's: Wait returns when bash exits, and the pipe's
		// end is then up to whatever of the step is left. Main run
		// 50162727119's repo-2 (#3140) waited in CombinedOutput until the
		// job's watchdog, a descendant of the step holding its output. A
		// deadline and WaitDelay bound the step itself.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, "bash", "-c", pre+body)
		cmd.Dir = dir
		cmd.Stdout, cmd.Stderr = w, w
		cmd.WaitDelay = 10 * time.Second
		var buf bytes.Buffer
		eof := make(chan struct{})
		go func() {
			defer close(eof)
			_, _ = io.Copy(&buf, r)
		}()
		began := time.Now()
		err = cmd.Start()
		w.Close()
		if err != nil {
			r.Close()
			t.Fatal(err)
		}
		err = cmd.Wait()
		took := time.Since(began)
		if err == nil {
			t.Errorf("the step exited 0 after its watchdog stopped it")
		}
		// Its output, the watchdog's last lines included: the watchdog
		// ends once nothing of the step's is left, within a few seconds.
		select {
		case <-eof:
		case <-time.After(20 * time.Second):
			r.Close()
			<-eof
			t.Errorf("20 s after the step ended, a process of it still held its output open (#3140)")
		}
		r.Close()
		return buf.String(), took
	}
	t.Run("a hung test", func(t *testing.T) {
		out, took := step(t, `
watchdog_start out.log
echo "left=$(left)"
set -o pipefail
./hang.test -test.v -test.timeout 1h | tee out.log
echo reached
`)
		for _, want := range []string{
			"left=1s\n",
			"::error title=step deadline (#2620)::",
			"Running: TestHangs\n",
			"./hang.test -test.v -test.timeout 1h",
			"SIGQUIT",
			"hang.TestHangs(",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("the step's output has no %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "reached") || strings.Contains(out, "Running: TestQuick") {
			t.Errorf("the step went on, or named a test that had passed:\n%s", out)
		}
		if took > 20*time.Second {
			t.Errorf("the step took %s, past its deadline's 3 s and the watchdog's stop", took)
		}
	})
	t.Run("a hung test with no -v log", func(t *testing.T) {
		// ci.yml's unit steps (#3125): go test without -v, so no log
		// names the running test; the error points at the stacks, which
		// do, and never says the hang is outside the tests.
		out, took := step(t, `
watchdog_start
./hang.test -test.timeout 1h
echo reached
`)
		for _, want := range []string{
			"::error title=step deadline (#2620)::",
			"Running: the tests of the test binaries below (no -v log names them)",
			"SIGQUIT",
			"hang.TestHangs(",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("the step's output has no %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "reached") || strings.Contains(out, "the hang is outside the test binaries") {
			t.Errorf("the step went on, or put the hang outside its test binary:\n%s", out)
		}
		if took > 20*time.Second {
			t.Errorf("the step took %s, past its deadline's 3 s and the watchdog's stop", took)
		}
	})
	t.Run("a hung test binary of a named package", func(t *testing.T) {
		// #3256: ci.yml's unit steps run their binaries through
		// race-shards.sh exec, which writes each one's start and end to
		// RACE_PROGRESS; the watchdog names the packages still running.
		out, _ := step(t, `
export RACE_PROGRESS="$PWD/progress.txt"
printf 'start internal/done\nstart internal/hung\nend internal/done 0 3\n' > "$RACE_PROGRESS"
watchdog_start
./hang.test -test.timeout 1h
echo reached
`)
		for _, want := range []string{
			"::error title=step deadline (#2620)::",
			"Running: the tests of internal/hung (no -v log names them)",
			"SIGQUIT",
			"hang.TestHangs(",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("the step's output has no %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "reached") || strings.Contains(out, "internal/done (") {
			t.Errorf("the step went on, or named a package that had ended:\n%s", out)
		}
	})
	t.Run("processes that leave the step's tree", func(t *testing.T) {
		// #3140: a process of the step whose parent ends is reparented
		// to PID 1 and is no longer under the step, but holds its output:
		// one forked before the deadline (a double fork, found by the
		// step's tag), and one forked on the stop's signal (a TERM trap,
		// which the watchdog's SIGSTOP and SIGKILL never let run).
		// A token of this run's in their arguments (go test binaries
		// ignore those after the flags), so only they are looked for.
		token := "watchdog3140-" + strconv.FormatInt(time.Now().UnixNano(), 36)
		out, _ := step(t, `
watchdog_start
( while :; do ( ./hang.test -test.timeout 121s `+token+` & ); sleep 0.3; done ) &
bash -c 'trap "./hang.test -test.timeout 121s `+token+` & exit 0" TERM; while :; do sleep 0.1; done'
echo reached
`)
		for _, want := range []string{"::error title=step deadline (#2620)::", "SIGQUIT"} {
			if !strings.Contains(out, want) {
				t.Errorf("the step's output has no %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "reached") {
			t.Errorf("the step went on past its deadline:\n%s", out)
		}
		ps, err := exec.Command("ps", "-A", "-o", "pid=,args=").Output()
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(ps), "\n") {
			if strings.Contains(line, "hang.test -test.timeout 121s "+token) {
				t.Errorf("a process of the step outlived its watchdog: %s", strings.TrimSpace(line))
				if f := strings.Fields(line); len(f) > 0 {
					_ = exec.Command("kill", "-KILL", f[0]).Run()
				}
			}
		}
	})
	t.Run("a hang outside the tests", func(t *testing.T) {
		out, took := step(t, `
watchdog_start out2.log
set +e
( sleep 120 & sleep 120 ) | cat
echo "the pipe ended: $?"
sleep 120
echo reached
`)
		for _, want := range []string{
			"::error title=step deadline (#2620)::",
			"Running: no test: the hang is outside the test binaries",
			"sleep 120",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("the step's output has no %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "reached") {
			t.Errorf("the step went on past its deadline:\n%s", out)
		}
		if took > 20*time.Second {
			t.Errorf("the step took %s, past its deadline's 3 s and the watchdog's stop", took)
		}
	})
	t.Run("a step that ends in time", func(t *testing.T) {
		cmd := exec.Command("bash", "-c", `. "`+script+`"
now=$(date +%s)
STEP_DEADLINE=$(( now + 200 )) JOB_DEADLINE=$(( now + 170 )) PART_DEADLINE=$(( now + 1000 ))
watchdog_start
echo "left=$(left) watchdog=$WATCHDOG_PID"`)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		// left: PART_DEADLINE capped at JOB_DEADLINE (170 s, or 169 a
		// second later).
		if !regexp.MustCompile(`left=(170|169)s `).Match(out) {
			t.Errorf("left = %s, want JOB_DEADLINE's 170s", out)
		}
		pid := regexp.MustCompile(`watchdog=(\d+)`).FindSubmatch(out)
		if pid == nil {
			t.Fatalf("no watchdog PID: %s", out)
		}
		time.Sleep(2 * time.Second)
		if exec.Command("kill", "-0", string(pid[1])).Run() == nil {
			t.Errorf("the watchdog (pid %s) outlived its step", pid[1])
			_ = exec.Command("kill", string(pid[1])).Run()
		}
	})
}
