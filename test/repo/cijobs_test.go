package repo

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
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
	// And on pushes to main, a job over 12 minutes in each of the last
	// three main runs (#2621).
	if !strings.Contains(ci["ci-green"], "        if: github.event_name == 'push' && github.ref == 'refs/heads/main'\n") ||
		!strings.Contains(ci["ci-green"], `sh scripts/ci-job-trend.sh "$GITHUB_REPOSITORY" "$GITHUB_RUN_ID" "$GITHUB_RUN_ATTEMPT" 12 3 scripts/ci-job-trend-allowances.tsv`) ||
		!strings.Contains(ci["ci-green"], "            scripts/ci-job-trend.sh\n") || !strings.Contains(ci["ci-green"], "            scripts/ci-job-trend-allowances.tsv\n") {
		t.Error("ci.yml's ci-green does not run scripts/ci-job-trend.sh with a limit of 12 over 3 runs on pushes to main")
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
		!strings.Contains(ci["race-binaries"], "go test -c -race -ldflags=-w -o \"$RUNNER_TEMP/race/cloudburrow.test\" ./cmd/cloudburrow/") {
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

// The repo parts split test/repo's tests: each test in exactly one, none
// empty, every test RACE_REPO_WEIGHTS weighs is one of test/repo's, and no
// part plans more than 150 s of them (under -race on an M-series Mac,
// about 360 s on macos-latest: test/repo alone ran 708 s of rest-1's 15
// minutes there, main run 47374693358). A part past that needs another
// part (RACE_REPO_PARTS, and ci.yml's unit matrix), not a longer job.
func TestRaceShardsSplitTheRepoTestsOnce(t *testing.T) {
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	decl := regexp.MustCompile(`(?m)^func (Test[A-Za-z0-9_]*)\(t \*testing\.T\)`)
	tests := map[string]bool{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range decl.FindAllSubmatch(b, -1) {
			tests[string(m[1])] = true
		}
	}
	if !tests["TestRaceShardsSplitTheRepoTestsOnce"] {
		t.Fatal("test/repo's test declarations were not read")
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "race-shards.sh"))
	if err != nil {
		t.Fatal(err)
	}
	wm := regexp.MustCompile(`(?s)\nRACE_REPO_WEIGHTS='([^']*)'`).FindSubmatch(raw)
	if wm == nil {
		t.Fatal("race-shards.sh has no RACE_REPO_WEIGHTS")
	}
	weight := map[string]int{}
	for _, line := range strings.Split(string(wm[1]), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			t.Fatalf("RACE_REPO_WEIGHTS line %q is not <test> <seconds>", line)
		}
		n, err := strconv.Atoi(f[1])
		if err != nil || n < 1 {
			t.Errorf("RACE_REPO_WEIGHTS gives %s %q seconds", f[0], f[1])
		}
		if !tests[f[0]] {
			t.Errorf("RACE_REPO_WEIGHTS weighs %s, which is not a test of test/repo", f[0])
		}
		weight[f[0]] = n
	}
	names := sortedKeys(tests)
	list := filepath.Join(t.TempDir(), "repo.list")
	if err := os.WriteFile(list, []byte(strings.Join(names, "\n")+"\nBenchmarkX\nok  \tpkg\t0.1s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	seen := map[string]string{}
	parts := 0
	for _, part := range raceShards(t, "list") {
		if !strings.HasPrefix(part, "repo-") {
			continue
		}
		parts++
		got := raceShards(t, "repo-tests", strings.TrimPrefix(part, "repo-"), list)
		if len(got) == 0 {
			t.Errorf("%s runs none of test/repo's %d tests", part, len(names))
		}
		load := 0
		for _, n := range got {
			if q, ok := seen[n]; ok {
				t.Errorf("%s is in %s and %s", n, q, part)
			}
			seen[n] = part
			load += weight[n]
		}
		if load > 150 {
			t.Errorf("%s plans %d s of test/repo's tests, over 150: add a repo part", part, load)
		}
	}
	if parts < 2 {
		t.Errorf("race-shards.sh lists %d repo parts, want test/repo split", parts)
	}
	for _, n := range names {
		if _, ok := seen[n]; !ok {
			t.Errorf("%s is in no repo part", n)
		}
	}
	if len(seen) != len(names) {
		t.Errorf("the repo parts run %d names, want the %d tests", len(seen), len(names))
	}
}

// Every package make test-race runs is in exactly one of race-shards.sh's
// parts: the rest parts hold every package but the WebAssembly ones,
// cmd/cloudburrow and test/repo, each once, and each WebAssembly package
// is a part's (internal/service/vertexai three parts', split by test name:
// -run of two patterns and -skip of their union), and so are cmd/cloudburrow (cli-1 and
// cli-2, split by a hash of its tests' names) and test/repo (repo-1 to
// repo-7, split by its tests' weights).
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
			if strings.HasPrefix(part, "rest-") && (wasmSet[p] || p == "./cmd/cloudburrow" || p == "./test/repo" || p == "./internal/bigqueryfront") {
				t.Errorf("part %s runs %s, which has parts of its own", part, p)
			}
			// vertexai's, cmd/cloudburrow's and test/repo's parts split
			// their tests.
			if q, ok := seen[p]; ok && !((p == "./internal/service/vertexai" || p == "./cmd/cloudburrow" || p == "./test/repo") && q != part) {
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
	// vertexai's three parts are two patterns run and their union
	// skipped, so each test runs in exactly one.
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "race-shards.sh"))
	if err != nil {
		t.Fatal(err)
	}
	// Every package RACE_WEIGHTS weighs is a rest part's, and no rest part
	// plans more than 400 s of them (#3174: the weights are estimated
	// seconds of a package's race build and tests on macos-latest: seven
	// parts would plan up to 427 s, eight plan 374 at most, and seven held
	// rest-5 at 13.6 and 13.0 minutes). A part past that needs another
	// (RACE_REST_PARTS, and ci.yml's unit matrix), not a longer job.
	wm = regexp.MustCompile(`(?s)\nRACE_WEIGHTS='([^']*)'`).FindSubmatch(raw)
	if wm == nil {
		t.Fatal("race-shards.sh has no RACE_WEIGHTS")
	}
	weight := map[string]int{}
	for _, line := range strings.Split(string(wm[1]), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			t.Fatalf("RACE_WEIGHTS line %q is not <package> <seconds>", line)
		}
		n, err := strconv.Atoi(f[1])
		if err != nil || n < 1 {
			t.Errorf("RACE_WEIGHTS gives %s %q seconds", f[0], f[1])
		}
		if part := seen[f[0]]; !strings.HasPrefix(part, "rest-") {
			t.Errorf("RACE_WEIGHTS weighs %s, which is in no rest part", f[0])
		}
		weight[f[0]] = n
	}
	load := map[string]int{}
	for p, part := range seen {
		if strings.HasPrefix(part, "rest-") {
			load[part] += weight[p]
		}
	}
	for part, l := range load {
		if l > 400 {
			t.Errorf("%s plans %d s of RACE_WEIGHTS, over 400: add a rest part", part, l)
		}
	}
	for _, want := range []string{`-run "^($VERTEXAI_WASM_1)\$"`, `-run "^($VERTEXAI_WASM_2)\$"`, `-skip "$VERTEXAI_WASM_TESTS"`,
		`VERTEXAI_WASM_TESTS="^($VERTEXAI_WASM_1|$VERTEXAI_WASM_2)\$"`} {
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

// ci-job-trend.sh, against a fake gh (#2621): it fails when a job took
// longer than 12 minutes in this run and in each of the two newest
// completed push runs of its workflow and branch before it, passing over
// cancelled runs and newer ones; a job over the limit in this run alone
// only warns, and so does one with too few earlier runs to judge.
func TestCIJobTrendFailsAJobOverTheLimitInEveryRun(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh is not on PATH")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is not on PATH")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "ci-job-trend.sh"))
	if err != nil {
		t.Fatal(err)
	}
	// gh api <path> [--paginate] [--jq <filter>]: the file for the path,
	// through jq -r when a filter is given, as gh prints it. A run's
	// artifacts listing is empty unless the run has a ci-job-durations
	// artifact (artifacts-<run>.json, its zip artifact-<run>.zip). A call it
	// cannot answer is written to errors, and the test fails on it: the
	// script retries a failed call five times, sleeping 100 s in all, which
	// once took this test past 10 minutes under -race (Landing 203).
	const fake = `#!/bin/sh
echo "$*" >>"$FAKE_GH/calls"
url="" jqx=""
while [ $# -gt 0 ]; do
  case "$1" in
    --jq) jqx=$2; shift 2 ;;
    api | --paginate) shift ;;
    *) url=$1; shift ;;
  esac
done
case "$url" in
  */actions/runs/*/attempts/*/jobs*) r=${url#*/actions/runs/}; f="$FAKE_GH/jobs-${r%%/*}.json" ;;
  */actions/runs/*/artifacts\?name=ci-job-durations) r=${url#*/actions/runs/}; f="$FAKE_GH/artifacts-${r%%/*}.json"; [ -f "$f" ] || f="$FAKE_GH/no-artifacts.json" ;;
  */actions/artifacts/*/zip) r=${url#*/actions/artifacts/}; f="$FAKE_GH/artifact-${r%%/*}.zip" ;;
  */actions/workflows/*/runs*) f="$FAKE_GH/runs.json" ;;
  */actions/runs/*) f="$FAKE_GH/run.json" ;;
  *) echo "fake gh: no $url" >>"$FAKE_GH/errors"; exit 1 ;;
esac
[ -f "$f" ] || { echo "fake gh: no $f for $url" >>"$FAKE_GH/errors"; exit 1; }
if [ -n "$jqx" ]; then
  jq -r "$jqx" "$f" || { echo "fake gh: jq $jqx failed on $f" >>"$FAKE_GH/errors"; exit 1; }
else
  cat "$f"
fi
`
	// job is a completed job that ran the given minutes.
	job := func(name string, minutes int) string {
		return fmt.Sprintf(`{"name":%q,"status":"completed","conclusion":"success","started_at":"2026-12-06T10:00:00Z","completed_at":"2026-12-06T10:%02d:30Z"}`, name, minutes)
	}
	type run struct {
		id, attempt    int
		created, concl string
		jobs           []string
	}
	var allowances string
	// durations: a run's ci-job-durations artifact (-t lines: seconds,
	// conclusion, name), by run id, which the script reads instead of the
	// run's jobs' pages.
	durations := map[int]string{}
	exec1 := func(t *testing.T, runs ...run) (int, string, string, string) {
		t.Helper()
		bin, data := t.TempDir(), t.TempDir()
		write := func(name, body string) {
			if err := os.WriteFile(filepath.Join(data, name), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(fake), 0o755); err != nil {
			t.Fatal(err)
		}
		// runs[0] is this run; the rest are the workflow's listing, newest
		// first.
		write("run.json", fmt.Sprintf(`{"id":%d,"workflow_id":77,"head_branch":"main","created_at":%q}`, runs[0].id, runs[0].created))
		var listed []string
		for _, r := range runs {
			write(fmt.Sprintf("jobs-%d.json", r.id), `{"jobs":[`+strings.Join(r.jobs, ",")+`]}`)
			if r.concl != "" {
				listed = append(listed, fmt.Sprintf(`{"id":%d,"run_attempt":%d,"created_at":%q,"conclusion":%q}`, r.id, r.attempt, r.created, r.concl))
			}
		}
		write("runs.json", `{"workflow_runs":[`+strings.Join(listed, ",")+`]}`)
		write("no-artifacts.json", `{"total_count":0,"artifacts":[]}`)
		for _, r := range runs {
			tsv, ok := durations[r.id]
			if !ok {
				continue
			}
			write(fmt.Sprintf("artifacts-%d.json", r.id), fmt.Sprintf(`{"total_count":2,"artifacts":[`+
				`{"name":"ci-job-durations","expired":true,"archive_download_url":"https://api.github.com/repos/cloudburrow/cloudburrow/actions/artifacts/1/zip"},`+
				`{"name":"ci-job-durations","expired":false,"archive_download_url":"https://api.github.com/repos/cloudburrow/cloudburrow/actions/artifacts/%d/zip"}]}`, r.id))
			var zb bytes.Buffer
			zw := zip.NewWriter(&zb)
			w, err := zw.Create("durations.tsv")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(w, tsv); err != nil {
				t.Fatal(err)
			}
			if err := zw.Close(); err != nil {
				t.Fatal(err)
			}
			write(fmt.Sprintf("artifact-%d.zip", r.id), zb.String())
		}
		summary := filepath.Join(data, "summary.md")
		args := []string{script, "cloudburrow/cloudburrow", strconv.Itoa(runs[0].id), strconv.Itoa(runs[0].attempt), "12", "3"}
		if allowances != "" {
			write("allowances.tsv", allowances)
			args = append(args, filepath.Join(data, "allowances.tsv"))
		}
		cmd := exec.Command(sh, args...)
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
		sum, _ := os.ReadFile(summary)
		if errs, _ := os.ReadFile(filepath.Join(data, "errors")); len(errs) > 0 {
			t.Errorf("ci-job-trend.sh made calls the fake gh cannot answer:\n%s", errs)
		}
		return code, string(out), string(sum), string(calls)
	}
	const slow, fast, other = "official SDK compatibility (sql 22/28)", "build the race test binary (macos-latest, go 1.27)", "unit tests (macos-latest, go 1.27, rest-3)"
	this := run{100, 2, "2026-12-06T23:00:00Z", "", []string{job(slow, 13), job(fast, 13), job(other, 5)}}
	newer := run{101, 1, "2026-12-06T23:30:00Z", "success", []string{job(slow, 1), job(fast, 1)}}
	cancelled := run{99, 1, "2026-12-06T22:30:00Z", "cancelled", []string{job(slow, 1), job(fast, 1)}}
	earlier1 := run{98, 1, "2026-12-06T22:00:00Z", "failure", []string{job(slow, 12), job(fast, 9)}}
	earlier2 := run{97, 3, "2026-12-06T21:00:00Z", "success", []string{job(slow, 14), job(fast, 14)}}
	oldest := run{96, 1, "2026-12-06T20:00:00Z", "success", []string{job(slow, 1), job(fast, 1)}}

	t.Run("over in every run", func(t *testing.T) {
		code, out, sum, calls := exec1(t, this, newer, cancelled, earlier1, earlier2, oldest)
		if code != 1 {
			t.Fatalf("exit %d, want 1:\n%s", code, out)
		}
		for _, want := range []string{
			"fail   13.5  12.5  14.5  " + slow,
			"warn   13.5   9.5  14.5  " + fast,
			"::warning title=Job over 12 minutes::" + fast,
			"::error title=Jobs over 12 minutes in 3 runs::1 job(s)",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("output does not say %q:\n%s", want, out)
			}
		}
		if strings.Contains(out, other) {
			t.Errorf("output names a job under the limit:\n%s", out)
		}
		if !strings.Contains(sum, slow) || strings.Contains(sum, fast) {
			t.Errorf("the summary names the wrong jobs: %q", sum)
		}
		for _, want := range []string{"actions/runs/100/attempts/2/jobs", "actions/runs/98/attempts/1/jobs", "actions/runs/97/attempts/3/jobs",
			"actions/workflows/77/runs?branch=main&event=push&status=completed"} {
			if !strings.Contains(calls, want) {
				t.Errorf("gh was not called for %q:\n%s", want, calls)
			}
		}
		for _, unwanted := range []string{"runs/101/", "runs/99/", "runs/96/"} {
			if strings.Contains(calls, unwanted) {
				t.Errorf("gh read %q, a newer, cancelled or fourth run:\n%s", unwanted, calls)
			}
		}
	})
	t.Run("over in this run alone", func(t *testing.T) {
		code, out, sum, _ := exec1(t, this, earlier1, run{97, 1, "2026-12-06T21:00:00Z", "success", []string{job(slow, 11), job(fast, 11)}})
		if code != 0 {
			t.Fatalf("exit %d, want 0:\n%s", code, out)
		}
		if !strings.Contains(out, "warn   13.5  12.5  11.5  "+slow) || sum != "" {
			t.Errorf("output does not warn of %s alone, or a summary was written (%q):\n%s", slow, sum, out)
		}
	})
	t.Run("too few runs", func(t *testing.T) {
		code, out, _, _ := exec1(t, this, earlier2)
		if code != 0 || !strings.Contains(out, "warn   13.5  14.5  "+slow) {
			t.Fatalf("exit %d, want 0 and a warning:\n%s", code, out)
		}
	})
	t.Run("an allowance", func(t *testing.T) {
		allowances = "# a comment\n15\t^official SDK compatibility \\(sql [0-9]+/[0-9]+\\)$\n"
		defer func() { allowances = "" }()
		code, out, _, _ := exec1(t, this, earlier1, earlier2)
		if code != 0 || !strings.Contains(out, "warn   13.5  12.5  14.5  "+slow+" (allowed 15)") {
			t.Fatalf("exit %d, want 0 and a warning naming the allowance:\n%s", code, out)
		}
		allowances = "13\t^official SDK compatibility \\(sql [0-9]+/[0-9]+\\)$\n"
		over := run{98, 1, "2026-12-06T22:00:00Z", "success", []string{job(slow, 13)}}
		if code, out, _, _ := exec1(t, this, over, earlier2); code != 1 || !strings.Contains(out, "fail   13.5  13.5  14.5  "+slow+" (allowed 13)") {
			t.Fatalf("exit %d, want 1: every run is over the allowance of 13:\n%s", code, out)
		}
		allowances = "16\t^x$\n"
		if code, out, _, _ := exec1(t, this, earlier1, earlier2); code != 2 {
			t.Fatalf("exit %d, want 2: an allowance over 15 is refused:\n%s", code, out)
		}
	})
	t.Run("an earlier run's durations artifact", func(t *testing.T) {
		art := earlier1
		art.jobs = nil // no jobs on its pages: its times must come from the artifact
		durations[art.id] = fmt.Sprintf("%d\tsuccess\t%s\n%d\tsuccess\t%s\n", 13*60+30, slow, 9*60, fast)
		defer delete(durations, art.id)
		code, out, _, calls := exec1(t, this, art, earlier2)
		if code != 1 || !strings.Contains(out, "fail   13.5  13.5  14.5  "+slow) {
			t.Fatalf("exit %d, want 1, with run 98's times from its artifact:\n%s", code, out)
		}
		if !strings.Contains(calls, "actions/artifacts/98/zip") || strings.Contains(calls, "actions/runs/98/attempts/1/jobs") {
			t.Errorf("gh did not read run 98's artifact, or read its jobs' pages as well:\n%s", calls)
		}
	})
	t.Run("a job missing from a run", func(t *testing.T) {
		code, out, _, _ := exec1(t, this, earlier1, run{97, 1, "2026-12-06T21:00:00Z", "success", []string{job(fast, 14)}})
		if code != 0 || !strings.Contains(out, "warn   13.5  12.5     -  "+slow) {
			t.Fatalf("exit %d, want 0 and a warning:\n%s", code, out)
		}
	})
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
	var runWith func(t *testing.T, budgets string, jobs ...string) (int, string, string)
	run := func(t *testing.T, jobs ...string) (int, string, string) {
		t.Helper()
		return runWith(t, "", jobs...)
	}
	runWith = func(t *testing.T, budgets string, jobs ...string) (int, string, string) {
		t.Helper()
		bin, data := t.TempDir(), t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(fake), 0o755); err != nil {
			t.Fatal(err)
		}
		// One page (TestCIJobDurationsListsEachPageOnce has more).
		body := fmt.Sprintf(`{"total_count":%d,"jobs":[%s]}`, len(jobs), strings.Join(jobs, ","))
		if err := os.WriteFile(filepath.Join(data, "jobs.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		summary := filepath.Join(data, "summary.md")
		args := []string{script, "cloudburrow/cloudburrow", "123", "2", "15"}
		if budgets != "" {
			f := filepath.Join(data, "budgets.tsv")
			if err := os.WriteFile(f, []byte(budgets), 0o600); err != nil {
				t.Fatal(err)
			}
			args = append(args, f)
		}
		cmd := exec.Command(sh, args...)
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
		// A usage error (2) is refused before the jobs are read.
		if code != 2 && !strings.Contains(string(calls), "repos/cloudburrow/cloudburrow/actions/runs/123/attempts/2/jobs") {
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
			"::error title=Jobs over their limit::2 job(s)",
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
	// scripts/ci-job-budgets.tsv's: a job its line matches is held to
	// that line's minutes, the first matching line's, and the others to
	// the limit.
	budgets := "# a comment\n10\t^build the Dataflow templates \\(\n12\t^official SDK compatibility \\(dataflow [0-9]+/[0-9]+\\)$\n" +
		"14\t^build the\n"
	t.Run("over a budget", func(t *testing.T) {
		code, out, sum := runWith(t, budgets,
			job("build the Dataflow templates (v2/sourcedb-to-spanner)", "completed", "2026-11-28T10:00:00Z", "2026-11-28T10:10:30Z"),
			job("build the Dataflow templates (v1)", "completed", "2026-11-28T10:00:00Z", "2026-11-28T10:09:30Z"),
			job("official SDK compatibility (dataflow 3/40)", "completed", "2026-11-28T10:00:00Z", "2026-11-28T10:11:00Z"),
			job("official SDK compatibility (spark 3/26)", "completed", "2026-11-28T10:00:00Z", "2026-11-28T10:14:00Z"),
			job("build the CLI", "completed", "2026-11-28T10:00:00Z", "2026-11-28T10:13:00Z"))
		if code != 1 {
			t.Fatalf("exit %d, want 1:\n%s", code, out)
		}
		if want := "over 10 minutes: build the Dataflow templates (v2/sourcedb-to-spanner) took 10.5"; !strings.Contains(out, want) {
			t.Errorf("output does not say %q:\n%s", want, out)
		}
		for _, bad := range []string{"over 10 minutes: build the Dataflow templates (v1)", "dataflow 3/40) took", "spark 3/26) took", "build the CLI took"} {
			if strings.Contains(out, bad) {
				t.Errorf("a job within its limit is reported (%q):\n%s", bad, out)
			}
		}
		if !strings.Contains(out, "13.0  success   build the CLI (14)") || !strings.Contains(out, "11.0  success   official SDK compatibility (dataflow 3/40) (12)") {
			t.Errorf("output does not give each job its limit:\n%s", out)
		}
		if !strings.Contains(sum, "- `build the Dataflow templates (v2/sourcedb-to-spanner)`: 10.5 minutes, over 10") {
			t.Errorf("the summary does not name the job and its budget: %q", sum)
		}
	})
	t.Run("a budget over the limit", func(t *testing.T) {
		code, out, _ := runWith(t, "16\t^build\n", job("build the CLI", "completed", "2026-11-28T10:00:00Z", "2026-11-28T10:13:00Z"))
		if code != 2 || !strings.Contains(out, "more than the limit of 15") {
			t.Errorf("exit %d, want 2 refusing a budget over the limit:\n%s", code, out)
		}
	})
}

// scripts/ci-job-budgets.tsv is minutes<TAB>regex lines, none over 15, and
// holds the Dataflow templates' build stages to 10 minutes and the nightly
// dataflow parts to 12 (#2256), the names nightly-sql-ephemeral.yml gives
// them.
func TestCIJobBudgetsHoldTheDataflowJobs(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "scripts", "ci-job-budgets.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	type budget struct {
		mins int
		re   *regexp.Regexp
	}
	var budgets []budget
	for i, line := range strings.Split(string(b), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 2 {
			t.Fatalf("line %d is not minutes<TAB>regex: %q", i+1, line)
		}
		m, err := strconv.Atoi(f[0])
		if err != nil || m < 1 || m > 15 {
			t.Errorf("line %d gives %q minutes; want 1 to 15", i+1, f[0])
		}
		budgets = append(budgets, budget{m, regexp.MustCompile(f[1])})
	}
	limit := func(name string) int {
		for _, b := range budgets {
			if b.re.MatchString(name) {
				return b.mins
			}
		}
		return 15
	}
	for name, want := range map[string]int{
		"build the Dataflow templates (v2/sourcedb-to-spanner, stage 1/3)": 10,
		"build the Dataflow templates (v1, stage 2/3)":                     10,
		"build the Dataflow templates (python, stage 3/3)":                 10,
		"official SDK compatibility (dataflow 12/40)":                      12,
		"official SDK compatibility (spark 12/26)":                         15,
		"official SDK compatibility (sql 1/14, ephemeral)":                 15,
		"build the Ranger Admin image":                                     15,
	} {
		if got := limit(name); got != want {
			t.Errorf("%q is held to %d minutes; want %d", name, got, want)
		}
	}
	// The names above are the ones the nightly gives those jobs.
	_, jobs := workflowJobs(t, nightlySQLWorkflow)
	for id, want := range map[string]string{
		"dataflow-templates-1": "name: build the Dataflow templates (${{ matrix.module }}, stage 1/3)\n",
		"dataflow-templates-2": "name: build the Dataflow templates (${{ matrix.module }}, stage 2/3)\n",
		"dataflow-templates":   "name: build the Dataflow templates (${{ matrix.module }}, stage 3/3)\n",
		"dataflow":             "name: official SDK compatibility (dataflow ${{ matrix.part }}/${{ matrix.parts }})\n",
	} {
		if !strings.Contains(jobs[id], want) {
			t.Errorf("%s's %s job is not named %q", nightlySQLWorkflow, id, strings.TrimSpace(want))
		}
	}
}

// Every package of cmd/cloudburrow's dependency modules is compiled by
// exactly one of scripts/race-warm.sh's groups, none of this module's is,
// and ci.yml's race-warm job runs one part a group and race-binaries merges
// as many caches (docs/ci.md, "No job over 15 minutes").
func TestRaceWarmGroupsCoverEveryDependencyOnce(t *testing.T) {
	checkWarmGroups(t, "pkgs", "./cmd/cloudburrow/", "race-warm")
}

// macOS's cmd/cloudburrow race test binary is cross-built on
// ubuntu-latest for darwin/arm64 without cgo (-race needs none on macOS),
// race-warm's macOS groups with it, and unit-cli runs it on macos-latest:
// on macos-latest its go test -c took 299 to 742 s with the same inputs,
// after a race-warm-mod job of 3 minutes (#2730).
func TestMacOSRaceBinaryIsCrossBuiltOnLinux(t *testing.T) {
	_, ci := workflowJobs(t, "ci.yml")
	if _, ok := ci["race-warm-mod"]; ok {
		t.Error("ci.yml still has the race-warm-mod job")
	}
	row := `{"go":"1.27","os":"macos-latest","runner":"ubuntu-latest","goos":"darwin","goarch":"arm64","cgo":"0"}`
	for job, env := range map[string]string{
		"race-warm":     "      GOOS: ${{ matrix.target.goos }}\n      GOARCH: ${{ matrix.target.goarch }}\n      CGO_ENABLED: ${{ matrix.target.cgo }}\n",
		"race-binaries": "      GOOS: ${{ matrix.goos }}\n      GOARCH: ${{ matrix.goarch }}\n      CGO_ENABLED: ${{ matrix.cgo }}\n",
	} {
		if !strings.Contains(ci[job], row) {
			t.Errorf("ci.yml's %s job has no macOS row built on ubuntu-latest for darwin/arm64 without cgo (%s)", job, row)
		}
		if !strings.Contains(ci[job], env) {
			t.Errorf("ci.yml's %s job does not take GOOS, GOARCH and CGO_ENABLED from its row", job)
		}
		if strings.Contains(ci[job], `"os":"macos-latest"}`) || strings.Contains(ci[job], "runs-on: ${{ matrix.os }}") || strings.Contains(ci[job], "runs-on: ${{ matrix.target.os }}") {
			t.Errorf("ci.yml's %s job still runs a row on the OS its tests run on", job)
		}
	}
	if !strings.Contains(ci["unit-cli"], "runs-on: ${{ matrix.target.os }}") || !strings.Contains(ci["unit-cli"], `"os":"macos-latest"`) {
		t.Error("ci.yml's unit-cli job no longer runs the race test binary on macos-latest")
	}
}

// scripts/cli-deps.sh lists every package cmd/cloudburrow needs but
// internal/storageimage, internal/logagentimage and their importers, and
// ci.yml's build and build-onnx jobs compile those (make cli-deps, make
// onnx-deps) before they wait for the embedded job's binaries, which that
// job builds once a run, one job an architecture (#2730).
func TestBuildJobsCompileBesideTheEmbeddedJob(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not on PATH")
	}
	dir := filepath.Join("..", "..")
	const self = "github.com/cloudburrow/cloudburrow"
	cmd := exec.Command("go", "list", "-deps", "-f", "{{.ImportPath}} {{join .Deps \" \"}}", "./cmd/cloudburrow/")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list -deps: %v", err)
	}
	embeds := map[string]bool{self + "/internal/storageimage": true, self + "/internal/logagentimage": true}
	want := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 || embeds[f[0]] || slices.ContainsFunc(f[1:], func(d string) bool { return embeds[d] }) {
			continue
		}
		want[f[0]] = true
	}
	if want[self+"/cmd/cloudburrow"] || len(want) < 1000 {
		t.Fatalf("go list gave %d packages, cmd/cloudburrow among them: %v", len(want), want[self+"/cmd/cloudburrow"])
	}
	cmd = exec.Command("sh", filepath.Join("scripts", "cli-deps.sh"))
	cmd.Dir = dir
	out, err = cmd.Output()
	if err != nil {
		t.Fatalf("cli-deps.sh: %v", err)
	}
	got := map[string]bool{}
	for _, p := range strings.Fields(string(out)) {
		if got[p] || !want[p] {
			t.Errorf("cli-deps.sh lists %s twice, or one that embeds a binary or imports one that does", p)
		}
		got[p] = true
	}
	for p := range want {
		if !got[p] {
			t.Errorf("cli-deps.sh leaves out %s", p)
		}
	}

	_, ci := workflowJobs(t, "ci.yml")
	for _, s := range []string{"arch: [amd64, arm64]", "make storage-binaries logging-agent-binaries EMBEDDED_ARCHES=${{ matrix.arch }}", "name: cloudburrow-embedded-${{ matrix.arch }}"} {
		if !strings.Contains(ci["embedded"], s) {
			t.Errorf("ci.yml's embedded job has no %q", s)
		}
	}
	if strings.Contains(ci["embedded"], "needs:") {
		t.Error("ci.yml's embedded job waits for another: it must start with the build jobs")
	}
	for job, steps := range map[string][]string{
		"build":      {"- run: make cli-deps\n", "wait-artifact.sh \"$deadline\" cloudburrow-embedded-amd64 cloudburrow-embedded-arm64", "- run: make -o storage-binaries -o logging-agent-binaries build\n"},
		"build-onnx": {"- run: make onnx-deps\n", "wait-artifact.sh \"$deadline\" cloudburrow-embedded-amd64 cloudburrow-embedded-arm64", "- run: make bigquery-binaries onnx-binary\n"},
	} {
		at := -1
		for _, s := range steps {
			i := strings.Index(ci[job], s)
			if i < at {
				t.Errorf("ci.yml's %s job has no %q after the step before it", job, s)
			}
			at = i
		}
		if strings.Contains(ci[job], "embedded") && strings.Contains(ci[job], "needs: [embedded") {
			t.Errorf("ci.yml's %s job needs the embedded job, so it starts only after it", job)
		}
		if !strings.Contains(ci[job], "make storage-binaries logging-agent-binaries\n") || !strings.Contains(ci[job], "actions: read") {
			t.Errorf("ci.yml's %s job cannot read the run's artifacts, or builds no fallback when they are not there", job)
		}
	}
	if !strings.Contains(ci["build-macos"], "needs: [bigquery-emulator, embedded, build-warm-macos]") || !strings.Contains(ci["build-macos"], "pattern: cloudburrow-embedded-*") {
		t.Error("ci.yml's build-macos job does not take the embedded job's binaries")
	}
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

// The jobs that hand Go build caches to one another (vet-warm to vet,
// race-warm to race-binaries, build-warm-macos to build-macos) build with
// one exact patch release. Go's build cache is keyed on the exact
// compiler, and with "1.27" from the runner image build-warm-macos's caches
// were go1.27.4's while build-macos ran go1.27.5, compiled everything cold
// and ran out its 15 minutes (main run 50020775565, #3098). The warm jobs
// take the newest patch (check-latest) and record it beside their cache;
// the consumer sets up that one, and merges no cache of another Go. No job
// is added in front of the warm jobs: macOS runners are taken in the order
// jobs are queued, and the warm jobs must queue with the run's first.
func TestWarmCacheJobsShareOneGoPatch(t *testing.T) {
	_, ci := workflowJobs(t, "ci.yml")
	setupGo := regexp.MustCompile(`(?m)^          go-version: (.*)\n          check-latest: (.*)$`)
	for _, pair := range []struct{ warm, consumer, file, first string }{
		{"vet-warm", "vet", "vet-warm", "vet-warm-${{ matrix.os }}-go${{ matrix.go }}-1"},
		{"race-warm", "race-binaries", "race-warm", "race-warm-${{ matrix.os }}-go${{ matrix.go }}-1"},
		{"build-warm-macos", "build-macos", "build-warm", "build-warm-macos-latest-go1.27-1"},
	} {
		w, c := ci[pair.warm], ci[pair.consumer]
		if strings.Contains(w, "    needs:") {
			t.Errorf("ci.yml's %s job waits for another job: it must queue with the run's first jobs", pair.warm)
		}
		if got := setupGo.FindAllStringSubmatch(w, -1); len(got) != 1 || got[0][2] != "true" {
			t.Errorf("ci.yml's %s job sets up Go %v, want one setup-go with check-latest: true", pair.warm, got)
		}
		if !strings.Contains(w, `go env GOVERSION > "$RUNNER_TEMP/`+pair.file+`.goversion"`) ||
			!strings.Contains(w, "            ${{ runner.temp }}/"+pair.file+".goversion\n") {
			t.Errorf("ci.yml's %s job does not upload the Go its cache was built by", pair.warm)
		}
		read := `v=$(cat "$RUNNER_TEMP/` + pair.file + `/` + pair.first + `/` + pair.file + `.goversion")`
		got := setupGo.FindAllStringSubmatch(c, -1)
		if len(got) != 1 || got[0][1] != "${{ steps.warm-go.outputs.version }}" || got[0][2] != "false" {
			t.Errorf("ci.yml's %s job sets up Go %v, not the one its warm jobs recorded", pair.consumer, got)
		}
		if i, j := strings.Index(c, read), strings.Index(c, "uses: actions/setup-go@"); i < 0 || j < i {
			t.Errorf("ci.yml's %s job does not read %s before setup-go", pair.consumer, read)
		}
		if !strings.Contains(c, `built=$(cat "${f%.tar.zst}.goversion")`) ||
			!strings.Contains(c, `if [ "$built" != "$(go env GOVERSION)" ]; then`) {
			t.Errorf("ci.yml's %s job merges caches without checking they were built by its Go", pair.consumer)
		}
	}
}

// The same for action-selftest.yml (#3098): its build-warm parts compile
// what the action's version: source build compiles, for the selftest and
// failing-test jobs, which set up the Go build-warm recorded (1.27 when
// build-warm was skipped or failed and there are no caches).
func TestActionSelftestWarmCacheSharesOneGoPatch(t *testing.T) {
	_, jobs := workflowJobs(t, "action-selftest.yml")
	setupGo := regexp.MustCompile(`(?m)^          go-version: (.*)$`)
	w := jobs["build-warm"]
	if got := setupGo.FindAllStringSubmatch(w, -1); len(got) != 1 || !strings.Contains(w, "          check-latest: true\n") {
		t.Errorf("action-selftest.yml's build-warm job sets up Go %v, want one setup-go with check-latest: true", got)
	}
	if !strings.Contains(w, `go env GOVERSION > "$RUNNER_TEMP/build-warm.goversion"`) ||
		!strings.Contains(w, "            ${{ runner.temp }}/build-warm.goversion\n") ||
		!strings.Contains(w, "part: [storage, 1, 2, 3]") {
		t.Error("action-selftest.yml's build-warm job does not upload the Go its cache was built by, or has no storage part")
	}
	read := `v=$(cat "$RUNNER_TEMP/build-warm/action-selftest-build-warm-storage/build-warm.goversion")`
	for _, id := range []string{"selftest", "failing-test"} {
		c := jobs[id]
		if c == "" {
			t.Fatalf("action-selftest.yml has no %s job", id)
		}
		got := setupGo.FindAllStringSubmatch(c, -1)
		if len(got) != 1 || got[0][1] != "${{ steps.warm-go.outputs.version || '1.27' }}" {
			t.Errorf("action-selftest.yml's %s job sets up Go %v, not the one build-warm recorded", id, got)
		}
		if i, j := strings.Index(c, read), strings.Index(c, "uses: actions/setup-go@"); i < 0 || j < i {
			t.Errorf("action-selftest.yml's %s job does not read %s before setup-go", id, read)
		}
		if !strings.Contains(c, `built=$(cat "${f%.tar.zst}.goversion")`) ||
			!strings.Contains(c, `if [ "$built" != "$(go env GOVERSION)" ]; then`) {
			t.Errorf("action-selftest.yml's %s job merges caches without checking they were built by its Go", id)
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
