package repo

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// No job of ci.yml may run longer than 15 minutes, its setup included
// (docs/ci.md, "No job over 15 minutes"). These tests keep the parts that
// make that hold: every job's timeout, the unit job's parts of make
// test-race, and the guard ci-green runs on its own run's jobs.

// Every ci.yml job has a timeout-minutes of its own, a number no more
// than 15: a job without one runs for GitHub's default, six hours.
func TestCIJobsTimeOutWithin15Minutes(t *testing.T) {
	_, ci := workflowJobs(t, "ci.yml")
	if len(ci) == 0 {
		t.Fatal("ci.yml has no jobs")
	}
	line := regexp.MustCompile(`(?m)^    timeout-minutes: (.*)$`)
	for id, body := range ci {
		m := line.FindAllStringSubmatch(body, -1)
		if len(m) != 1 {
			t.Errorf("ci.yml's %s job has %d timeout-minutes lines, want one", id, len(m))
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(m[0][1]))
		if err != nil {
			t.Errorf("ci.yml's %s job's timeout-minutes is %q, not a number of minutes", id, m[0][1])
			continue
		}
		if n < 1 || n > 15 {
			t.Errorf("ci.yml's %s job's timeout-minutes is %d, want 1 to 15", id, n)
		}
	}
	// And ci-green fails a run in which a job took longer.
	if !strings.Contains(ci["ci-green"], `sh scripts/ci-job-durations.sh "$GITHUB_REPOSITORY" "$GITHUB_RUN_ID" "$GITHUB_RUN_ATTEMPT" 15`) {
		t.Error("ci.yml's ci-green does not run scripts/ci-job-durations.sh on its own run with a limit of 15")
	}
	if !strings.Contains(ci["ci-green"], "actions: read") {
		t.Error("ci.yml's ci-green cannot read its run's jobs without actions: read")
	}
}

// ci-green needs every other job of ci.yml, so none can fail, or run long,
// without failing it.
func TestCIGreenNeedsEveryJob(t *testing.T) {
	_, ci := workflowJobs(t, "ci.yml")
	m := regexp.MustCompile(`(?m)^    needs: \[([^\]]*)\]`).FindStringSubmatch(ci["ci-green"])
	if m == nil {
		t.Fatal("ci.yml's ci-green has no needs list")
	}
	needs := map[string]bool{}
	for _, n := range strings.Split(m[1], ",") {
		needs[strings.TrimSpace(n)] = true
	}
	// The WebAssembly rebuild checks and the main-only reports are left
	// out on purpose, as before: the reports run after ci-green's needs,
	// and the rebuilds are advisory (docs/ci.md).
	for id := range ci {
		if id == "ci-green" || strings.HasPrefix(id, "report-main-") || strings.HasSuffix(id, "-wasm") {
			continue
		}
		if !needs[id] {
			t.Errorf("ci-green does not need ci.yml's %s job", id)
		}
	}
}

// race-shards.sh's parts are the unit and unit-cli jobs' matrices: the
// cli parts unit-cli's, from the race-binaries job's binary, the rest the
// unit job's.
func TestRaceShardsMatchTheUnitMatrix(t *testing.T) {
	_, ci := workflowJobs(t, "ci.yml")
	parts := func(job string) []string {
		m := regexp.MustCompile(`(?m)^\s+part: \[([^\]]*)\]`).FindStringSubmatch(ci[job])
		if m == nil {
			t.Fatalf("ci.yml's %s job has no part matrix", job)
		}
		var matrix []string
		for _, p := range strings.Split(m[1], ",") {
			matrix = append(matrix, strings.TrimSpace(p))
		}
		return matrix
	}
	unit, cli := parts("unit"), parts("unit-cli")
	var wantUnit, wantCLI []string
	for _, p := range raceShards(t, "list") {
		if strings.HasPrefix(p, "cli-") {
			wantCLI = append(wantCLI, p)
		} else {
			wantUnit = append(wantUnit, p)
		}
	}
	if !slices.Equal(unit, wantUnit) || !slices.Equal(cli, wantCLI) {
		t.Errorf("race-shards.sh list = %q and %q; the unit job's parts = %q, unit-cli's %q", wantUnit, wantCLI, unit, cli)
	}
	for _, job := range []string{"unit", "unit-cli"} {
		if !strings.Contains(ci[job], "make test-race-part RACE_PART=${{ matrix.part }}") {
			t.Errorf("ci.yml's %s job does not run make test-race-part RACE_PART=${{ matrix.part }}", job)
		}
	}
	if !strings.Contains(ci["unit-cli"], `CLI_RACE_TEST="$RUNNER_TEMP/race/cloudburrow.test"`) || !strings.Contains(ci["unit-cli"], "needs: race-binaries") ||
		!strings.Contains(ci["race-binaries"], "go test -c -race -o \"$RUNNER_TEMP/race/cloudburrow.test\" ./cmd/cloudburrow/") {
		t.Error("ci.yml's unit-cli job does not run the race-binaries job's cmd/cloudburrow race test binary")
	}
}

// The cli parts split cmd/cloudburrow's tests: each test in exactly one,
// neither empty.
func TestRaceShardsSplitTheCLITestsOnce(t *testing.T) {
	var names []string
	for i := 0; i < 400; i++ {
		names = append(names, "TestCLI"+strconv.Itoa(i*7919))
	}
	list := filepath.Join(t.TempDir(), "cli.list")
	if err := os.WriteFile(list, []byte(strings.Join(names, "\n")+"\nBenchmarkX\nok  \tpkg\t0.1s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	for _, part := range raceShards(t, "list") {
		if !strings.HasPrefix(part, "cli-") {
			continue
		}
		got := raceShards(t, "cli-tests", strings.TrimPrefix(part, "cli-"), list)
		if len(got) == 0 {
			t.Errorf("%s runs none of 400 tests", part)
		}
		for _, n := range got {
			if q, ok := seen[n]; ok {
				t.Errorf("%s is in %s and %s", n, q, part)
			}
			seen[n] = part
		}
	}
	for _, n := range names {
		if _, ok := seen[n]; !ok {
			t.Errorf("%s is in no cli part", n)
		}
	}
	if len(seen) != len(names) {
		t.Errorf("the cli parts run %d names, want the %d tests", len(seen), len(names))
	}
}

// Every package make test-race runs is in exactly one of race-shards.sh's
// parts: the rest parts hold every package but the WebAssembly ones, each
// once, and each WebAssembly package is a part's (internal/service/vertexai
// two parts', split by test name, -run and -skip of one pattern), and so is
// cmd/cloudburrow (cli-1 and cli-2, split by a hash of its tests' names).
func TestRaceShardsRunEveryPackageOnce(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not on PATH")
	}
	mk, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	wm := regexp.MustCompile(`(?m)^WASM_PKGS\s+:?= (.*)$`).FindSubmatch(mk)
	if wm == nil {
		t.Fatal("the Makefile has no WASM_PKGS")
	}
	wasm := strings.Fields(string(wm[1]))
	cmd := exec.Command("go", "list", "./...")
	cmd.Dir = filepath.Join("..", "..")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list ./...: %v", err)
	}
	all := map[string]bool{}
	for _, p := range strings.Fields(string(out)) {
		all["."+strings.TrimPrefix(p, "github.com/cloudburrow/cloudburrow")] = true
	}
	wasmSet := map[string]bool{}
	for _, p := range wasm {
		wasmSet[strings.TrimSuffix(p, "/")] = true
	}
	seen := map[string]string{}
	for _, part := range raceShards(t, "list") {
		pkgs := raceShards(t, append([]string{"pkgs", part}, wasm...)...)
		if len(pkgs) == 0 {
			t.Errorf("part %s has no packages", part)
		}
		for _, p := range pkgs {
			p = strings.TrimSuffix(p, "/")
			if !all[p] {
				t.Errorf("part %s runs %s, which go list ./... does not list", part, p)
			}
			if strings.HasPrefix(part, "rest-") && (wasmSet[p] || p == "./cmd/cloudburrow") {
				t.Errorf("part %s runs the WebAssembly package %s", part, p)
			}
			// vertexai's and cmd/cloudburrow's parts split their tests.
			if q, ok := seen[p]; ok && !((p == "./internal/service/vertexai" || p == "./cmd/cloudburrow") && q != part) {
				t.Errorf("%s is in parts %s and %s", p, q, part)
			}
			seen[p] = part
		}
	}
	for p := range all {
		if _, ok := seen[p]; !ok {
			t.Errorf("%s is in no part of race-shards.sh", p)
		}
	}
	// vertexai's two parts are one pattern, run and skipped.
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "race-shards.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`-run "$VERTEXAI_WASM_TESTS"`, `-skip "$VERTEXAI_WASM_TESTS"`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("race-shards.sh does not split internal/service/vertexai with %s", want)
		}
	}
}

func raceShards(t *testing.T, args ...string) []string {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh is not on PATH")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "race-shards.sh"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(sh, append([]string{script}, args...)...)
	cmd.Dir = filepath.Join("..", "..")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("race-shards.sh %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.Fields(string(out))
}

// ci-job-durations.sh, against a fake gh: it passes when every completed
// job took 15 minutes or less, fails naming each that took longer, writes
// those to the step summary, leaves out jobs not yet completed, and counts
// only a job's time on a runner, not its wait for one.
func TestCIJobDurationsFailsAJobOverTheLimit(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh is not on PATH")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not on PATH")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "ci-job-durations.sh"))
	if err != nil {
		t.Fatal(err)
	}
	const fake = `#!/bin/sh
echo "$*" >>"$FAKE_GH/calls"
cat "$FAKE_GH/jobs.json"
`
	job := func(name, status, started, completed string) string {
		s := `{"name":"` + name + `","status":"` + status + `","conclusion":"success","started_at":"` + started + `"`
		if completed == "" {
			return s + `,"completed_at":null}`
		}
		return s + `,"completed_at":"` + completed + `"}`
	}
	run := func(t *testing.T, jobs ...string) (int, string, string) {
		t.Helper()
		bin, data := t.TempDir(), t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(fake), 0o755); err != nil {
			t.Fatal(err)
		}
		// Two pages, as gh api --paginate prints them.
		body := `{"total_count":2,"jobs":[` + jobs[0] + `]}` + "\n" + `{"total_count":2,"jobs":[` + strings.Join(jobs[1:], ",") + `]}`
		if err := os.WriteFile(filepath.Join(data, "jobs.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		summary := filepath.Join(data, "summary.md")
		cmd := exec.Command(sh, script, "cloudburrow/cloudburrow", "123", "2", "15")
		cmd.Env = append(os.Environ(),
			"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
			"FAKE_GH="+data,
			"GITHUB_STEP_SUMMARY="+summary)
		out, err := cmd.CombinedOutput()
		code := 0
		if err != nil {
			ee, ok := err.(*exec.ExitError)
			if !ok {
				t.Fatal(err)
			}
			code = ee.ExitCode()
		}
		calls, _ := os.ReadFile(filepath.Join(data, "calls"))
		if !strings.Contains(string(calls), "repos/cloudburrow/cloudburrow/actions/runs/123/attempts/2/jobs") {
			t.Errorf("gh was called with %q, want the run attempt's jobs", calls)
		}
		sum, _ := os.ReadFile(summary)
		return code, string(out), string(sum)
	}

	t.Run("within the limit", func(t *testing.T) {
		code, out, sum := run(t,
			job("check (ubuntu-latest, go 1.27)", "completed", "2026-11-28T10:00:00Z", "2026-11-28T10:09:30Z"),
			job("official SDK compatibility (storage 1/10)", "completed", "2026-11-28T10:00:00Z", "2026-11-28T10:15:00Z"),
			job("ci-green", "in_progress", "2026-11-28T09:00:00Z", ""))
		if code != 0 {
			t.Fatalf("exit %d, want 0:\n%s", code, out)
		}
		if !strings.Contains(out, "15.0  success   official SDK compatibility (storage 1/10)") || strings.Contains(out, "ci-green") {
			t.Errorf("output lists the wrong jobs:\n%s", out)
		}
		if sum != "" {
			t.Errorf("a summary was written: %q", sum)
		}
	})
	// A job's started_at is when it was queued: only its steps' times are
	// a runner's (run 46285930834).
	queued := func(name, queuedAt, first, last string) string {
		return `{"name":"` + name + `","status":"completed","conclusion":"success","started_at":"` + queuedAt +
			`","completed_at":"` + last + `","steps":[` +
			`{"name":"Set up job","started_at":"` + first + `","completed_at":"` + first + `"},` +
			`{"name":"skipped","started_at":null,"completed_at":null},` +
			`{"name":"Complete job","started_at":"` + last + `","completed_at":"` + last + `"}]}`
	}
	t.Run("queued 20 minutes, ran 5", func(t *testing.T) {
		code, out, _ := run(t,
			queued("unit tests (ubuntu-latest, go 1.27, rest-4)", "2026-11-28T10:00:00Z", "2026-11-28T10:20:00Z", "2026-11-28T10:25:00Z"),
			job("cross (linux/amd64)", "completed", "2026-11-28T10:00:00Z", "2026-11-28T10:06:00Z"))
		if code != 0 {
			t.Fatalf("exit %d, want 0: the wait for a runner was counted:\n%s", code, out)
		}
		if !strings.Contains(out, "5.0  success   unit tests (ubuntu-latest, go 1.27, rest-4)") {
			t.Errorf("output does not give the job its 5 minutes on a runner:\n%s", out)
		}
	})
	t.Run("queued 20 minutes, ran 16", func(t *testing.T) {
		code, out, _ := run(t,
			queued("unit tests (ubuntu-latest, go 1.27, rest-3)", "2026-11-28T10:00:00Z", "2026-11-28T10:20:00Z", "2026-11-28T10:36:00Z"),
			job("cross (linux/amd64)", "completed", "2026-11-28T10:00:00Z", "2026-11-28T10:06:00Z"))
		if code != 1 {
			t.Fatalf("exit %d, want 1:\n%s", code, out)
		}
		if !strings.Contains(out, "over 15 minutes: unit tests (ubuntu-latest, go 1.27, rest-3) took 16.0") {
			t.Errorf("output does not name the job's 16 minutes on a runner:\n%s", out)
		}
	})
	t.Run("over the limit", func(t *testing.T) {
		code, out, sum := run(t,
			job("check (macos-latest, go 1.27)", "completed", "2026-11-28T10:00:00Z", "2026-11-28T10:15:01Z"),
			job("official SDK compatibility (crossservice)", "completed", "2026-11-28T10:00:00Z", "2026-11-28T11:41:48Z"),
			job("cross (linux/amd64)", "completed", "2026-11-28T10:00:00Z", "2026-11-28T10:06:00Z"))
		if code != 1 {
			t.Fatalf("exit %d, want 1:\n%s", code, out)
		}
		for _, want := range []string{
			"over 15 minutes: official SDK compatibility (crossservice) took 101.8",
			"over 15 minutes: check (macos-latest, go 1.27) took 15.0",
			"::error title=Jobs over 15 minutes::2 job(s)",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output does not say %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, "over 15 minutes: cross") {
			t.Errorf("a job within the limit is reported:\n%s", out)
		}
		if !strings.Contains(sum, "- `official SDK compatibility (crossservice)`: 101.8 minutes") {
			t.Errorf("the summary does not name the job: %q", sum)
		}
	})
}

// Every package of cmd/cloudburrow's dependency modules is compiled by
// exactly one of scripts/race-warm.sh's groups, none of this module's is,
// and ci.yml's race-warm job runs one part a group and race-binaries merges
// as many caches (docs/ci.md, "No job over 15 minutes").
func TestRaceWarmGroupsCoverEveryDependencyOnce(t *testing.T) {
	checkWarmGroups(t, "pkgs", "./cmd/cloudburrow/", "race-warm")
}

// The same for make vet on macOS: every package outside this module that
// any package of it or its tests needs (./...) is in exactly one of
// race-warm.sh's vet groups, and ci.yml's vet-warm job runs one part a
// group and the vet job merges as many caches.
func TestVetWarmGroupsCoverEveryDependencyOnce(t *testing.T) {
	checkWarmGroups(t, "vet-pkgs", "./...", "vet-warm")
	_, ci := workflowJobs(t, "ci.yml")
	// make vet still runs everywhere check runs: in check off macOS, and
	// in the vet job, from vet-warm's caches, on macOS.
	if !strings.Contains(ci["check"], "      - run: make vet\n        if: runner.os != 'macOS'\n") {
		t.Error("ci.yml's check job does not run make vet off macOS")
	}
	if !strings.Contains(ci["vet"], "      - run: make vet\n") || !strings.Contains(ci["vet"], "needs: vet-warm") {
		t.Error("ci.yml's vet job does not run make vet on vet-warm's caches")
	}
	for _, id := range []string{"vet-warm", "vet"} {
		if !strings.Contains(ci[id], "os: [macos-latest]") {
			t.Errorf("ci.yml's %s job is not macos-latest's", id)
		}
	}
	// And on the same events as check's macOS row: pushes, not pull
	// requests or merge groups, whose check matrix is Linux alone.
	if !strings.Contains(ci["check"], `'[{"go":"1.27","os":"ubuntu-latest"}]' || '[{"go":"1.26","os":"ubuntu-latest"},{"go":"1.27","os":"ubuntu-latest"},{"go":"1.27","os":"macos-latest"}]'`) {
		t.Error("ci.yml's check matrix changed: the vet jobs' events must follow its macOS row")
	}
	for _, id := range []string{"vet-warm", "vet"} {
		if !strings.Contains(ci[id], "if: github.event_name != 'merge_group' && github.event_name != 'pull_request'") {
			t.Errorf("ci.yml's %s job does not run on the events check's macOS row does", id)
		}
	}
}

// checkWarmGroups checks race-warm.sh's mode (pkgs or vet-pkgs): its groups
// are the dependencies outside this module of root, with its tests, each in
// exactly one group, and ci.yml's job runs one part a group and its
// consumer merges as many caches.
func checkWarmGroups(t *testing.T, mode, root, job string) {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not on PATH")
	}
	dir := filepath.Join("..", "..")
	warm := func(args ...string) []string {
		t.Helper()
		cmd := exec.Command("sh", append([]string{filepath.Join("scripts", "race-warm.sh")}, args...)...)
		cmd.Dir = dir
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("race-warm.sh %s: %v", strings.Join(args, " "), err)
		}
		return strings.Fields(string(out))
	}
	parts := warm("parts")
	n, err := strconv.Atoi(strings.Join(parts, ""))
	if err != nil || n < 1 {
		t.Fatalf("race-warm.sh parts = %q", parts)
	}
	cmd := exec.Command("go", "list", "-deps", "-test", "-f", "{{if .Module}}{{if ne .Module.Path \"github.com/cloudburrow/cloudburrow\"}}{{.ImportPath}}{{end}}{{end}}", root)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -deps: %v", err)
	}
	want := map[string]bool{}
	for _, p := range strings.Fields(string(out)) {
		want[p] = true
	}
	seen := map[string]int{}
	for g := 1; g <= n; g++ {
		pkgs := warm(mode, strconv.Itoa(g))
		if len(pkgs) == 0 {
			t.Errorf("%s group %d has no packages", mode, g)
		}
		for _, p := range pkgs {
			if !want[p] {
				t.Errorf("%s group %d compiles %s, which is not a dependency outside this module", mode, g, p)
			}
			if h, ok := seen[p]; ok {
				t.Errorf("%s is in %s groups %d and %d", p, mode, h, g)
			}
			seen[p] = g
		}
	}
	for p := range want {
		if _, ok := seen[p]; !ok {
			t.Errorf("%s is in no %s group of race-warm.sh", p, mode)
		}
	}
	_, ci := workflowJobs(t, "ci.yml")
	all, err := os.ReadFile(filepath.Join(dir, ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var list []string
	for g := 1; g <= n; g++ {
		list = append(list, strconv.Itoa(g))
	}
	if !strings.Contains(ci[job], "        part: ["+strings.Join(list, ", ")+"]\n") || !strings.Contains(ci[job], "of "+strconv.Itoa(n)+")\n") {
		t.Errorf("ci.yml's %s job does not run race-warm.sh's %d parts", job, n)
	}
	if !strings.Contains(ci[job], "scripts/race-warm.sh "+mode+" ${{ matrix.part }}") {
		t.Errorf("ci.yml's %s job does not compile race-warm.sh %s's groups", job, mode)
	}
	if s := `[ "$n" = ` + strconv.Itoa(n) + ` ] || { echo "merged $n ` + job + ` caches; want ` + strconv.Itoa(n) + `"; exit 1; }`; !strings.Contains(string(all), s) {
		t.Errorf("ci.yml has no %q: %s's parts must be race-warm.sh's %d", s, job, n)
	}
}
