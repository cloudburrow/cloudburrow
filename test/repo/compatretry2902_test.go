package repo

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// #2902: a compat part that a slow runner's setup left too little time
// refuses its tests ("setup ran long"); when no test of its job had started
// it is retried once, on a new runner, in the same run (docs/ci.md, "Parts
// refused at setup").

// ciWorkflowYAML decodes ci.yml, its aliases resolved.
func ciWorkflowYAML(t *testing.T) map[string]map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]map[string]any `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatal(err)
	}
	return wf.Jobs
}

func jobNeeds(t *testing.T, job map[string]any, id string) []string {
	t.Helper()
	var needs []string
	switch n := job["needs"].(type) {
	case string:
		needs = []string{n}
	case []any:
		for _, x := range n {
			needs = append(needs, fmt.Sprint(x))
		}
	default:
		t.Fatalf("ci.yml's %s job has no needs list", id)
	}
	return needs
}

func retryJobSteps(t *testing.T, job map[string]any, id string) []map[string]any {
	t.Helper()
	raw, ok := job["steps"].([]any)
	if !ok {
		t.Fatalf("ci.yml's %s job has no steps", id)
	}
	var steps []map[string]any
	for _, s := range raw {
		m, ok := s.(map[string]any)
		if !ok {
			t.Fatalf("ci.yml's %s job has a step that is not a mapping", id)
		}
		steps = append(steps, m)
	}
	return steps
}

func stepString(step map[string]any, key string) string {
	if v, ok := step[key]; ok {
		return fmt.Sprint(v)
	}
	return ""
}

func stepWith(step map[string]any, key string) string {
	with, _ := step["with"].(map[string]any)
	if v, ok := with[key]; ok {
		return fmt.Sprint(v)
	}
	return ""
}

// TestCompatRetryTakesOnlyRefusedParts2902: the retry job runs after the
// compat matrix, takes its parts only from the refused parts' artifacts,
// runs them with the compat job's own steps, and ci-green and
// compat-coverage need it; a refused part's test steps skip, and the
// retry's artifacts do not collide with the first attempt's.
func TestCompatRetryTakesOnlyRefusedParts2902(t *testing.T) {
	jobs := ciWorkflowYAML(t)
	compat, refused, retry := jobs["compat"], jobs["compat-refused"], jobs["compat-retry"]
	if compat == nil || refused == nil || retry == nil {
		t.Fatal("ci.yml has no compat, compat-refused or compat-retry job")
	}

	// compat-refused runs after both halves of the compat matrix, and
	// reads only the refused parts' artifacts.
	rn := jobNeeds(t, refused, "compat-refused")
	for _, want := range []string{"compat", "compat-b"} {
		if !slices.Contains(rn, want) {
			t.Errorf("compat-refused does not need %s: %v", want, rn)
		}
	}
	if s := stepString(refused, "if"); !strings.Contains(s, "!cancelled()") || !strings.Contains(s, "needs.compat.result != 'skipped' || needs.compat-b.result != 'skipped'") {
		t.Errorf("compat-refused does not run whenever a compat job ran: if %q", s)
	}
	var downloads, lists int
	for _, s := range retryJobSteps(t, refused, "compat-refused") {
		if strings.HasPrefix(stepString(s, "uses"), "actions/download-artifact@") {
			downloads++
			if stepWith(s, "pattern") != "compat-refused-*" || stepWith(s, "name") != "" {
				t.Errorf("compat-refused downloads %q/%q, want only the compat-refused-* artifacts", stepWith(s, "name"), stepWith(s, "pattern"))
			}
		}
		if strings.Contains(stepString(s, "run"), `scripts/compat-refusal.sh matrix refused "$GITHUB_OUTPUT"`) && stepString(s, "id") == "refused" {
			lists++
		}
	}
	if downloads != 1 || lists != 1 {
		t.Errorf("compat-refused has %d downloads and %d compat-refusal.sh matrix steps (id refused), want one each", downloads, lists)
	}
	outs, _ := refused["outputs"].(map[string]any)
	if fmt.Sprint(outs["matrix"]) != "${{ steps.refused.outputs.matrix }}" || fmt.Sprint(outs["any"]) != "${{ steps.refused.outputs.any }}" {
		t.Errorf("compat-refused's outputs are %v, want matrix and any from its refused step", outs)
	}

	// compat-retry depends on the compat matrix and on compat-refused, and
	// its matrix is compat-refused's alone, run only when a part was
	// refused.
	tn := jobNeeds(t, retry, "compat-retry")
	for _, want := range append(jobNeeds(t, compat, "compat"), "compat", "compat-b", "compat-refused") {
		if !slices.Contains(tn, want) {
			t.Errorf("compat-retry does not need %s: %v", want, tn)
		}
	}
	strategy, _ := retry["strategy"].(map[string]any)
	if got := fmt.Sprint(strategy["matrix"]); got != "${{ fromJSON(needs.compat-refused.outputs.matrix) }}" {
		t.Errorf("compat-retry's matrix is %q, want compat-refused's", got)
	}
	if strategy["fail-fast"] != false {
		t.Error("compat-retry's matrix is not fail-fast: false")
	}
	if s := stepString(retry, "if"); !strings.Contains(s, "needs.compat-refused.result == 'success'") || !strings.Contains(s, "needs.compat-refused.outputs.any == 'true'") {
		t.Errorf("compat-retry runs whatever compat-refused found: if %q", s)
	}
	for _, k := range []string{"steps", "env", "permissions", "runs-on", "timeout-minutes"} {
		if !reflect.DeepEqual(compat[k], retry[k]) {
			t.Errorf("compat-retry's %s is not the compat job's", k)
		}
	}
	// scripts/require-ci-green.sh counts every job named "official SDK
	// compatibility (" as a shard that must not be skipped: the retry,
	// skipped when nothing was refused, must not be one.
	name := fmt.Sprint(retry["name"])
	if !strings.HasPrefix(name, "official SDK compatibility retry (") || strings.HasPrefix(name, "official SDK compatibility (") {
		t.Errorf("compat-retry is named %q", name)
	}

	// The refused parts' artifacts come only from a part that refused and
	// otherwise passed, and never from the retry (COMPAT_RETRY makes it
	// fail instead).
	env, _ := compat["env"].(map[string]any)
	if fmt.Sprint(env["COMPAT_RETRY"]) != "${{ matrix.retry }}" {
		t.Errorf("the compat jobs' COMPAT_RETRY is %v, want ${{ matrix.retry }}", env["COMPAT_RETRY"])
	}
	steps := retryJobSteps(t, compat, "compat")
	gate := -1
	var producers int
	for i, s := range steps {
		name := stepString(s, "name")
		if name == "Check the time setup left" {
			gate = i
		}
		if n := stepWith(s, "name"); strings.HasPrefix(n, "compat-refused-") {
			producers++
			if n != "compat-refused-${{ matrix.shard }}-${{ matrix.part }}" || stepWith(s, "path") != "compat-refused.tsv" ||
				stepString(s, "if") != "success() && env.COMPAT_REFUSED == '1'" || stepWith(s, "if-no-files-found") != "error" {
				t.Errorf("the compat-refused artifact's step is %v", s)
			}
			if i != len(steps)-1 {
				t.Error("the compat-refused artifact is not the compat job's last step: a later step's failure would not stop the retry")
			}
		}
		// Every other artifact a part uploads ends in its retry's suffix.
		if n := stepWith(s, "name"); strings.HasPrefix(stepString(s, "uses"), "actions/upload-artifact@") && !strings.HasPrefix(n, "compat-refused-") &&
			strings.Contains(n, "${{ matrix.part }}") && !strings.HasSuffix(n, "${{ matrix.part }}${{ matrix.retry }}") {
			t.Errorf("the compat job's artifact %q would have the same name in the part's retry", n)
		}
	}
	if producers != 1 {
		t.Errorf("the compat job uploads %d compat-refused-* artifacts, want one", producers)
	}
	if gate < 0 {
		t.Fatal("the compat job has no \"Check the time setup left\" step")
	}

	// Both "setup ran long" gates, and the walk-through phase that could
	// not start its test in time (#3048), refuse through
	// compat-refusal.sh, which decides whether the part may be retried;
	// none fails on its own.
	ci := readWorkflow(t, "ci.yml")
	if n := strings.Count(ci, "scripts/compat-refusal.sh refuse \"setup took "); n != 3 {
		t.Errorf("ci.yml calls compat-refusal.sh refuse at %d gates, want 3", n)
	}
	if n := strings.Count(ci, ". The tests were not started.\" || exit 1\n"); n != 3 {
		t.Errorf("%d gates fail when compat-refusal.sh refuses the retry, want 3", n)
	}
	if strings.Contains(ci, "::error title=setup ran long::") {
		t.Error("ci.yml fails a part as \"setup ran long\" without asking compat-refusal.sh whether it may be retried")
	}

	// After the first gate, a step that runs tests skips once the part is
	// refused; only saves, uploads, the egress check and the teardown
	// (always() or failure()) still run.
	for _, s := range steps[gate+1:] {
		cond := stepString(s, "if")
		if strings.Contains(cond, "always()") || strings.HasPrefix(cond, "failure()") || strings.Contains(cond, "env.COMPAT_REFUSED == '1'") {
			continue
		}
		if !strings.HasSuffix(cond, "&& env.COMPAT_REFUSED != '1'") {
			t.Errorf("the compat job's step %q (if %q) runs in a part refused at setup", stepString(s, "name"), cond)
		}
	}

	// compat-coverage and ci-green wait for the retry, and coverage counts
	// a refused part by its retry's logs.
	cov := jobs["compat-coverage"]
	if cn := jobNeeds(t, cov, "compat-coverage"); !slices.Contains(cn, "compat-retry") || !slices.Contains(cn, "compat-refused") {
		t.Errorf("compat-coverage does not need compat-refused and compat-retry: %v", cn)
	}
	run := ""
	for _, s := range retryJobSteps(t, cov, "compat-coverage") {
		run += stepString(s, "run")
	}
	for _, want := range []string{`scripts/compat-refusal.sh retried "$d" || refused=$?`, `[ -d "$d-retry" ] || {`, "d=$d-retry ;;", "*) missing=1; continue ;;"} {
		if !strings.Contains(run, want) {
			t.Errorf("compat-coverage does not count a refused part by its retry's logs: no %q", want)
		}
	}
	green := jobNeeds(t, jobs["ci-green"], "ci-green")
	for _, want := range []string{"compat-refused", "compat-retry"} {
		if !slices.Contains(green, want) {
			t.Errorf("ci-green does not need %s", want)
		}
	}
	// The main reports see it too; the recovered report would be skipped
	// by success() whenever the retry is.
	for _, id := range []string{"report-main-failure", "report-main-recovered"} {
		if n := jobNeeds(t, jobs[id], id); !slices.Contains(n, "compat-retry") {
			t.Errorf("%s does not need compat-retry", id)
		}
	}
	if cond := stepString(jobs["report-main-recovered"], "if"); strings.Contains(cond, "success()") || !strings.Contains(cond, "!failure() && !cancelled()") {
		t.Errorf("report-main-recovered's if %q skips it whenever compat-retry is skipped", cond)
	}
}

// TestCompatRefusalScript2902 runs scripts/compat-refusal.sh: a part is
// marked for its retry only when no test of its job started and it is not
// the retry; the matrix holds just the refused parts; and coverage takes a
// part's retry's logs only for a part refused before any test.
func TestCompatRefusalScript2902(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "compat-refusal.sh"))
	if err != nil {
		t.Fatal(err)
	}
	run := func(dir string, env []string, args ...string) (string, int) {
		t.Helper()
		cmd := exec.Command("sh", append([]string{script}, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), env...)
		out, err := cmd.CombinedOutput()
		code := 0
		if err != nil {
			ee, ok := err.(*exec.ExitError)
			if !ok {
				t.Fatal(err)
			}
			code = ee.ExitCode()
		}
		return string(out), code
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	const msg = "setup took 705 s of the job's 15 minutes and left this part 75 s, under the 418 s its tests are planned at. The tests were not started."
	part := func(t *testing.T) (string, string, []string) {
		dir := t.TempDir()
		ghEnv := filepath.Join(t.TempDir(), "github-env")
		write(ghEnv, "")
		// A log in the checkout below the workspace is no test of this job.
		write(filepath.Join(dir, "testdata", "old.log"), "=== RUN   TestOld\n--- PASS: TestOld (0.00s)\n")
		write(filepath.Join(dir, "prefetch.log"), "prefetched 12 images\n")
		write(filepath.Join(dir, "compat.log"), "")
		return dir, ghEnv, []string{"SHARD=gke", "PART=37", "PARTS=38", "JOB_START=1", "GITHUB_ENV=" + ghEnv, "COMPAT_RETRY="}
	}

	t.Run("refused before any test", func(t *testing.T) {
		dir, ghEnv, env := part(t)
		out, code := run(dir, env, "refuse", msg)
		if code != 0 || !strings.Contains(out, "::warning title=setup ran long; part retried::"+msg) || !strings.Contains(out, "official SDK compatibility retry (gke 37/38)") {
			t.Fatalf("refuse = %d:\n%s", code, out)
		}
		if e, _ := os.ReadFile(ghEnv); string(e) != "COMPAT_REFUSED=1\n" {
			t.Errorf("GITHUB_ENV = %q, want COMPAT_REFUSED=1", e)
		}
		m, err := os.ReadFile(filepath.Join(dir, "compat-refused.tsv"))
		if err != nil {
			t.Fatal(err)
		}
		f := strings.Split(strings.TrimSuffix(string(m), "\n"), "\t")
		if len(f) != 5 || f[0] != "gke" || f[1] != "37" || f[2] != "38" || f[4] != msg {
			t.Errorf("compat-refused.tsv = %q", m)
		}
		// Coverage then takes its retry's logs: its compat-log artifact
		// holds the refusal, its empty compat.log and the block's logs.
		logs := t.TempDir()
		write(filepath.Join(logs, "compat-refused.tsv"), string(m))
		write(filepath.Join(logs, "compat.log"), "")
		write(filepath.Join(logs, "kindblock-logs", "watch.log"), "node cloudburrow-ci-control-plane blocked\n")
		if out, code := run(logs, nil, "retried", logs); code != 0 {
			t.Errorf("retried on a refused part = %d: %s", code, out)
		}
	})

	for name, log := range map[string]string{
		"a test ran":       "=== RUN   TestStandinHostUp\n--- PASS: TestStandinHostUp (1.20s)\n",
		"a test failed":    "--- FAIL: TestStandinHostUp (1.20s)\n",
		"a test started":   "=== RUN   TestStandinHostUp\n",
		"a subtest result": "    --- SKIP: TestX/sub (0.00s)\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir, ghEnv, env := part(t)
			write(filepath.Join(dir, "standin.log"), "starting\n"+log)
			out, code := run(dir, env, "refuse", msg)
			if code != 1 || !strings.Contains(out, "::error title=setup ran long::"+msg) || !strings.Contains(out, "standin.log") {
				t.Errorf("refuse after %s = %d:\n%s", name, code, out)
			}
			if e, _ := os.ReadFile(ghEnv); len(e) != 0 {
				t.Errorf("GITHUB_ENV = %q, want nothing", e)
			}
			if _, err := os.Stat(filepath.Join(dir, "compat-refused.tsv")); err == nil {
				t.Error("a part in which a test ran was marked refused")
			}
		})
	}

	t.Run("the retry refuses again", func(t *testing.T) {
		dir, ghEnv, env := part(t)
		out, code := run(dir, append(env, "COMPAT_RETRY=-retry"), "refuse", msg)
		if code != 1 || !strings.Contains(out, "::error title=setup ran long::") || !strings.Contains(out, "not retried again") {
			t.Errorf("refuse in the retry = %d:\n%s", code, out)
		}
		if e, _ := os.ReadFile(ghEnv); len(e) != 0 {
			t.Errorf("GITHUB_ENV = %q, want nothing", e)
		}
		if _, err := os.Stat(filepath.Join(dir, "compat-refused.tsv")); err == nil {
			t.Error("the retry was marked refused")
		}
	})

	t.Run("bad part", func(t *testing.T) {
		dir, _, env := part(t)
		if out, code := run(dir, append(env, "PART=x"), "refuse", msg); code == 0 {
			t.Errorf("refuse with PART=x passed:\n%s", out)
		}
	})

	type entry struct {
		Shard string `json:"shard"`
		Part  int    `json:"part"`
		Parts int    `json:"parts"`
		Retry string `json:"retry"`
	}
	matrix := func(t *testing.T, dir string) ([]entry, string, string, int) {
		outFile := filepath.Join(t.TempDir(), "output")
		write(outFile, "")
		out, code := run(t.TempDir(), nil, "matrix", dir, outFile)
		raw, _ := os.ReadFile(outFile)
		var m struct{ Include []entry }
		var anyOut string
		for _, line := range strings.Split(string(raw), "\n") {
			if v, ok := strings.CutPrefix(line, "matrix="); ok {
				if err := json.Unmarshal([]byte(v), &m); err != nil {
					t.Fatalf("matrix= %q: %v", v, err)
				}
				if m.Include == nil {
					t.Errorf("matrix= %q has no include list", v)
				}
			}
			if v, ok := strings.CutPrefix(line, "any="); ok {
				anyOut = v
			}
		}
		return m.Include, anyOut, out, code
	}

	t.Run("nothing refused", func(t *testing.T) {
		got, anyOut, out, code := matrix(t, filepath.Join(t.TempDir(), "refused"))
		if code != 0 || len(got) != 0 || anyOut != "false" {
			t.Errorf("matrix with nothing refused = %d, %v, any=%q:\n%s", code, got, anyOut, out)
		}
	})
	t.Run("one refused", func(t *testing.T) {
		// download-artifact puts a lone matched artifact at the path itself.
		dir := t.TempDir()
		write(filepath.Join(dir, "compat-refused.tsv"), "vpcvms\t19\t20\t185\t"+msg+"\n")
		got, anyOut, out, code := matrix(t, dir)
		want := []entry{{"vpcvms", 19, 20, "-retry"}}
		if code != 0 || !reflect.DeepEqual(got, want) || anyOut != "true" || !strings.Contains(out, "::warning title=compat part retried::vpcvms 19/20 refused its tests after 185 s of setup") {
			t.Errorf("matrix = %d, %v, any=%q, want %v:\n%s", code, got, anyOut, want, out)
		}
	})
	t.Run("several refused", func(t *testing.T) {
		dir := t.TempDir()
		write(filepath.Join(dir, "compat-refused-gke-29", "compat-refused.tsv"), "gke\t29\t38\t279\t"+msg+"\n")
		write(filepath.Join(dir, "compat-refused-gke-37", "compat-refused.tsv"), "gke\t37\t38\t288\t"+msg+"\n")
		write(filepath.Join(dir, "compat-refused-crossservice-6", "compat-refused.tsv"), "crossservice\t6\t35\t262\t"+msg+"\n")
		got, anyOut, out, code := matrix(t, dir)
		want := []entry{{"crossservice", 6, 35, "-retry"}, {"gke", 29, 38, "-retry"}, {"gke", 37, 38, "-retry"}}
		if code != 0 || !reflect.DeepEqual(got, want) || anyOut != "true" || strings.Count(out, "::warning title=compat part retried::") != 3 {
			t.Errorf("matrix = %d, %v, any=%q, want %v:\n%s", code, got, anyOut, want, out)
		}
	})
	for name, row := range map[string]string{
		"no shard":       "\t3\t4\t100\tx\n",
		"shard injected": "gke\",\"x\t3\t4\t100\tx\n",
		"part past":      "gke\t5\t4\t100\tx\n",
		"part zero":      "gke\t0\t4\t100\tx\n",
		"part not int":   "gke\t3a\t4\t100\tx\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			write(filepath.Join(dir, "compat-refused.tsv"), row)
			if got, anyOut, out, code := matrix(t, dir); code == 0 || anyOut != "" || got != nil {
				t.Errorf("matrix on %q = %d, %v, any=%q:\n%s", row, code, got, anyOut, out)
			}
		})
	}

	t.Run("retried", func(t *testing.T) {
		notRefused := t.TempDir()
		write(filepath.Join(notRefused, "compat.log"), "--- PASS: TestA (1.00s)\n")
		if out, code := run(notRefused, nil, "retried", notRefused); code != 1 {
			t.Errorf("retried on a part that was not refused = %d: %s", code, out)
		}
		// Marked refused, yet a test ran: neither counted nor retried.
		bad := t.TempDir()
		write(filepath.Join(bad, "compat-refused.tsv"), "gke\t3\t4\t100\tx\n")
		write(filepath.Join(bad, "kindblock-logs", "x.log"), "--- FAIL: TestB (1.00s)\n")
		if out, code := run(bad, nil, "retried", bad); code != 2 || !strings.Contains(out, "x.log") {
			t.Errorf("retried on a refused part with a test line = %d: %s", code, out)
		}
	})
}
