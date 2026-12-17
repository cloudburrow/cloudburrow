package repo

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// walkStubs makes a copy of the repository's walk-through script beside
// stand-ins for everything it drives, so a phase runs in seconds with no
// Docker, kind or instance: the stand-in and egress-block scripts,
// compat-env.sh, docker, ssh (which listens on the socket it is asked to
// forward), go, byocfakes, the cloudburrow CLI (whose `up --detach` takes
// STUB_UP_DELAY seconds, or exits 2 at its --detach-timeout first, as
// up does) and the browser test binary (which passes). STUB_STANDIN_DELAY
// delays each stand-in. Each stub records its calls in calls.log.
func walkStubs(t *testing.T) (root, bin, dir string) {
	t.Helper()
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash is not on PATH")
	}
	for _, tool := range []string{"jq", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not on PATH", tool)
		}
	}
	base := t.TempDir()
	root = filepath.Join(base, "repo")
	bin = filepath.Join(base, "bin")
	dir = filepath.Join(base, "work")
	calls := filepath.Join(base, "calls.log")
	real := repoRoot(t)
	copyFile := func(rel string, mode os.FileMode) {
		b, err := os.ReadFile(filepath.Join(real, rel))
		if err != nil {
			t.Fatal(err)
		}
		writeStub(t, filepath.Join(root, rel), string(b), mode)
	}
	copyFile("scripts/remote-compute-shard.sh", 0o755)
	copyFile("dependencies.json", 0o644)
	copyFile("internal/terminal/terminal.go", 0o644)
	if err := os.MkdirAll(filepath.Join(root, "test", "browser"), 0o755); err != nil {
		t.Fatal(err)
	}
	rec := "echo \"$(basename \"$0\") $*\" >> " + strconv.Quote(calls) + "\n"
	writeStub(t, filepath.Join(root, "scripts", "remote-compute-standin.sh"), "#!/usr/bin/env bash\n"+rec+
		"mkdir -p \"$1\"; : > \"$1/bootstrap\"\nsleep \"${STUB_STANDIN_DELAY:-0}\"\n"+
		"echo \"# container c$2, image stand-in\"\n", 0o755)
	writeStub(t, filepath.Join(root, "scripts", "kind-egress-block.sh"), "#!/usr/bin/env bash\n"+rec+"echo \"kindblock $1 ok\"\n", 0o755)
	writeStub(t, filepath.Join(root, "scripts", "compat-env.sh"), "#!/usr/bin/env bash\n"+rec, 0o755)
	writeStub(t, filepath.Join(bin, "docker"), "#!/usr/bin/env bash\n"+rec+`case "$1 $2" in
  "inspect -f") echo walknet ;;
  "network inspect") echo true ;;
esac
exit 0
`, 0o755)
	writeStub(t, filepath.Join(bin, "ssh"), "#!/usr/bin/env bash\n"+rec+`while [ $# -gt 0 ]; do
  if [ "$1" = -L ]; then sock=${2%%:/var/run/docker.sock}; fi
  shift
done
exec python3 -c 'import socket, sys, time
s = socket.socket(socket.AF_UNIX)
s.bind(sys.argv[1])
s.listen(1)
time.sleep(600)' "$sock"
`, 0o755)
	writeStub(t, filepath.Join(bin, "go"), "#!/usr/bin/env bash\n"+rec, 0o755)
	writeStub(t, filepath.Join(bin, "byocfakes"), "#!/usr/bin/env bash\n"+rec+`mkdir -p "$2"; echo '{}' > "$2/fakes.json"
exec sleep 600
`, 0o755)
	writeStub(t, filepath.Join(bin, "cloudburrow"), "#!/usr/bin/env bash\n"+rec+`if [ "$1" = up ]; then
  wait=${4%s}
  case $4 in *m) wait=$(( ${4%m} * 60 )) ;; esac
  d=${STUB_UP_DELAY:-0}
  if [ "$d" -gt "$wait" ]; then sleep "$wait"; echo "instance was not ready after $4"; exit 2; fi
  sleep "$d"; echo "instance is ready"
fi
exit 0
`, 0o755)
	writeStub(t, filepath.Join(bin, "browser.test"), "#!/usr/bin/env bash\n"+rec+`while [ $# -gt 0 ]; do [ "$1" != -test.run ] || { t=${2#^}; t=${t%\$}; }; shift; done
echo "=== RUN   $t"
echo "--- PASS: $t (0.01s)"
`, 0o755)
	return root, bin, dir
}

func writeStub(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

// runWalkStub runs one walk-through phase of the copied script against
// the stubs, with env added, and returns its output, its exit status, its
// log and how long it took.
func runWalkStub(t *testing.T, root, bin, dir string, env ...string) (string, int, string, time.Duration) {
	t.Helper()
	// A short directory for docker_socket's Unix sockets (sun_path).
	tmp, err := os.MkdirTemp("/tmp", "cbw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(tmp) })
	cache := filepath.Join(dir, "cache")
	if err := os.MkdirAll(filepath.Join(cache, "images"), 0o755); err != nil {
		t.Fatal(err)
	}
	logf := filepath.Join(dir, "walk.log")
	cmd := exec.Command("bash", filepath.Join(root, "scripts", "remote-compute-shard.sh"), "walkthrough",
		dir, filepath.Join(bin, "cloudburrow"), logf, "TestByocWalkThroughOnTheAzureVM")
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+tmp,
		"BYOCFAKES="+filepath.Join(bin, "byocfakes"), "BROWSER_TEST="+filepath.Join(bin, "browser.test"),
		"WALK_CACHE="+cache, "SAMPLE_CACHE="+filepath.Join(dir, "sample"), "WALK_AFTER=1", "GOCAGE=")
	cmd.Env = append(cmd.Env, env...)
	start := time.Now()
	out, err := cmd.CombinedOutput()
	took := time.Since(start)
	code := 0
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("walkthrough: %v\n%s", err, out)
		}
		code = ee.ExitCode()
	}
	b, _ := os.ReadFile(logf)
	return string(out), code, string(b), took
}

// TestWalkThroughRefusesAPhaseThatCannotStartItsTestInTime3048: main run
// 49923569636's remotehosts 6/6 (#3048). A slow runner took 300 s of
// setup, then 258 s to start the walk-through's stand-ins and prefetch
// (13 to 21 s on a typical runner) and over 3 minutes in its instance's
// `docker run` of the kind node, and the phase, whose `up` waited up to
// 15 minutes, ran into the step's deadline before its test began, so the
// part failed rather than being retried. With WALK_TEST_SECONDS, the
// phase starts its test only if it can still have its planned seconds:
// `up` waits no longer than that allows (--detach-timeout), and a phase
// past it starts no test, cleans up and exits 3, which ci.yml turns into
// the part's refusal and one retry (#2902). Here `up` and the stand-ins
// are given injected delays.
func TestWalkThroughRefusesAPhaseThatCannotStartItsTestInTime3048(t *testing.T) {
	t.Run("slow up", func(t *testing.T) {
		t.Parallel()
		root, bin, dir := walkStubs(t)
		// The test must start 1 + 5 s before the deadline, 8 s from now;
		// up would take 60 s.
		deadline := time.Now().Unix() + 8 + 1 + 5
		out, code, log, took := runWalkStub(t, root, bin, dir, "STUB_UP_DELAY=60",
			fmt.Sprintf("WALK_DEADLINE=%d", deadline), "WALK_TEST_SECONDS=5")
		if code != 3 {
			t.Fatalf("exit %d, want 3 (refused)\n%s", code, out)
		}
		if took > 20*time.Second {
			t.Errorf("the phase took %s: up was not held to the test's start", took)
		}
		if !strings.Contains(log, "TestByocWalkThroughOnTheAzureVM not started: the walk-through instance was not ready by") {
			t.Errorf("the log does not say why the test did not start:\n%s", log)
		}
		if strings.Contains(log, "=== RUN") || strings.Contains(log, "--- ") {
			t.Errorf("a refused phase's log has a test line, so its part would not be retried:\n%s", log)
		}
		if !strings.Contains(out, "== walk-through TestByocWalkThroughOnTheAzureVM: up in ") {
			t.Errorf("the phase does not say how long up took:\n%s", out)
		}
		calls := readCalls(t, dir)
		if !strings.Contains(calls, "cloudburrow up --detach --detach-timeout ") || strings.Contains(calls, "--detach-timeout 15m") {
			t.Errorf("up was not given the time to the test's start as its --detach-timeout:\n%s", calls)
		}
		if strings.Contains(calls, "browser.test") {
			t.Errorf("the refused phase ran its test:\n%s", calls)
		}
		for _, c := range []string{"cloudburrow stop", "cloudburrow delete", "kind-egress-block.sh check", "kind-egress-block.sh stop", "docker rm -f -v c23025"} {
			if !strings.Contains(calls, c) {
				t.Errorf("the refused phase did not run %q in its cleanup:\n%s", c, calls)
			}
		}
	})
	t.Run("slow stand-ins", func(t *testing.T) {
		t.Parallel()
		root, bin, dir := walkStubs(t)
		// 2 s to start by; the stand-ins take 3 s each.
		deadline := time.Now().Unix() + 2 + 1 + 5
		out, code, log, _ := runWalkStub(t, root, bin, dir, "STUB_STANDIN_DELAY=3",
			fmt.Sprintf("WALK_DEADLINE=%d", deadline), "WALK_TEST_SECONDS=5")
		if code != 3 {
			t.Fatalf("exit %d, want 3 (refused)\n%s", code, out)
		}
		if !strings.Contains(log, "the stand-ins, byocfakes, prefetch and the egress block took it") {
			t.Errorf("the log does not name the step that ran late:\n%s", log)
		}
		if calls := readCalls(t, dir); strings.Contains(calls, "cloudburrow up") {
			t.Errorf("up started though the test could no longer start in time:\n%s", calls)
		}
	})
	t.Run("in time", func(t *testing.T) {
		t.Parallel()
		root, bin, dir := walkStubs(t)
		// walk_timeout wants 60 s for the test; up takes 1 s.
		deadline := time.Now().Unix() + 90
		out, code, log, _ := runWalkStub(t, root, bin, dir, "STUB_UP_DELAY=1",
			fmt.Sprintf("WALK_DEADLINE=%d", deadline), "WALK_TEST_SECONDS=5")
		if code != 0 {
			t.Fatalf("exit %d, want 0\n%s", code, out)
		}
		if !strings.Contains(log, "--- PASS: TestByocWalkThroughOnTheAzureVM (") {
			t.Errorf("the test did not run:\n%s", log)
		}
		calls := readCalls(t, dir)
		i := strings.Index(calls, "--detach-timeout ")
		if i < 0 {
			t.Fatalf("up was given no --detach-timeout:\n%s", calls)
		}
		v, _, _ := strings.Cut(calls[i+len("--detach-timeout "):], " ")
		if s, err := strconv.Atoi(strings.TrimSuffix(v, "s")); err != nil || !strings.HasSuffix(v, "s") || s < 70 || s > 84 {
			t.Errorf("up's --detach-timeout %q, want the about 84 s to the test's start", v)
		}
	})
}

func readCalls(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(filepath.Dir(dir), "calls.log"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestWalkThroughPartsPlanTheirPhase3048: a walk-through part plans its
// test's row and the phase's own setup and checks
// (COMPAT_WALK_PHASE_SECONDS), so "Check the time setup left" refuses a
// part that setup left too little for the whole phase (main run
// 49923569636's remotehosts 6/6 passed it with 480 s for 378 s planned;
// its phase takes 430 to 490 s on a typical runner). Each plan still
// leaves a typical setup room in the part's 12 minutes, and ci.yml gives
// each phase its test's row and refuses the part on the phase's exit 3.
func TestWalkThroughPartsPlanTheirPhase3048(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	script := filepath.Join(repoRoot(t), "scripts", "compat-shards.sh")
	dir := t.TempDir()
	prog := `set -eu; . "$1"
echo "phase $COMPAT_WALK_PHASE_SECONDS"
grep '^remotehosts	w	' "$COMPAT_DURATIONS" | cut -f2,3 | while IFS='	' read -r k n; do
  printf '%s\t%s\n' "$k" "$n" > "$2/items"
  echo "$n $(compat_test_seconds remotehosts w "$n") $(compat_part_seconds remotehosts "$2/items")"
done`
	out, err := exec.Command(bash, "-c", prog, "bash", script, dir).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	phase, err := strconv.Atoi(strings.TrimPrefix(lines[0], "phase "))
	// 144 to 187 s over 19 phases in main runs of 2026-12-15 and -16.
	if err != nil || phase < 187 {
		t.Fatalf("COMPAT_WALK_PHASE_SECONDS %q, want at least the 187 s measured", lines[0])
	}
	if len(lines) < 5 {
		t.Fatalf("want the four walk-through rows:\n%s", out)
	}
	for _, l := range lines[1:] {
		f := strings.Fields(l)
		row, _ := strconv.Atoi(f[1])
		planned, _ := strconv.Atoi(f[2])
		if row <= 0 || planned != row+phase {
			t.Errorf("%s: compat_test_seconds %d, compat_part_seconds %d: want the row and the row plus %d", f[0], row, planned, phase)
		}
		// 12 minutes, less 90 s for a setup past the typical 40 to 80 s.
		if planned > 12*60-90 {
			t.Errorf("%s plans %d s: over the part's 12 minutes less 90 s for its setup", f[0], planned)
		}
	}
	ci := readWorkflow(t, "ci.yml")
	for _, s := range []string{
		`WALK_TEST_SECONDS=$(compat_test_seconds "$SHARD" w "$walk")`,
		`if [ "$wrc" = 3 ]; then`,
		`(the walk-through's step times above). The tests were not started." || exit 1`,
		`scripts/compat-refusal.sh refuse "setup took $(( $(date +%s) - JOB_START )) s with the walk-through phase's own:`,
		`cp "$RUNNER_TEMP/remotecompute/$f.log" walk-logs/`,
	} {
		if !strings.Contains(ci, s) {
			t.Errorf("ci.yml's walk-through loop lacks %s", s)
		}
	}
}
