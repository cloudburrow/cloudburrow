package repo

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Functions build (#678) runs the gated Functions tests on an amd64 runner.
// It can only really run on GitHub; what is checked here is its shape: that
// it runs by hand only, where and how long it runs, what it installs, and
// that a skipped test fails it.

// TestFunctionsWorkflowIsDispatchOnly: runners are what the merge queue waits
// on, so functions.yml must never run on a pull request, in the merge queue,
// on a push or on a schedule. Its only trigger is workflow_dispatch.
func TestFunctionsWorkflowIsDispatchOnly(t *testing.T) {
	on, jobs := workflowJobs(t, "functions.yml")
	if got := strings.TrimSpace(on); got != "workflow_dispatch:" {
		t.Errorf("functions.yml's triggers are %q; want workflow_dispatch only", got)
	}
	for _, never := range []string{"pull_request", "merge_group", "schedule", "push", "workflow_run", "workflow_call"} {
		if strings.Contains(on, never) {
			t.Errorf("functions.yml runs on %s; it runs by hand only", never)
		}
	}
	if len(jobs) == 0 {
		t.Fatal("functions.yml has no jobs")
	}
	runsOn := regexp.MustCompile(`(?m)^    runs-on: (.+)$`)
	timeout := regexp.MustCompile(`(?m)^    timeout-minutes: (.*)$`)
	for name, j := range jobs {
		// amd64: the Google builder's only platform.
		if m := runsOn.FindStringSubmatch(j); m == nil || m[1] != "ubuntu-latest" {
			t.Errorf("job %s does not run on ubuntu-latest: %v", name, m)
		}
		// No job over 15 minutes (docs/ci.md): the tests run in parts.
		m := timeout.FindAllStringSubmatch(j, -1)
		if len(m) != 1 {
			t.Errorf("job %s has %d timeout-minutes lines, want one", name, len(m))
			continue
		}
		if n, err := strconv.Atoi(m[0][1]); err != nil || n < 1 || n > 15 {
			t.Errorf("job %s's timeout-minutes is %q, want 1 to 15", name, m[0][1])
		}
	}
}

// functionsSelection is functions.yml's -run: the Functions tests, and
// TestGcloudFunctions and TestTerraformCloudFunctions2Function, whose
// deploys from source are gated the same way (#1377), and
// TestGcloudFunctionsEventTriggers, gcloud's deploys with event triggers
// (#1414), and TestGcloudFunctionsV1, TestConsoleFunctionsV1 and
// TestTerraformCloudFunctionsFunction, gcloud's, the console's and
// Terraform's 1st-gen deploys (#1428).
const functionsSelection = `TestFunctions|^TestGcloudFunctions$|^TestGcloudFunctionsEventTriggers$|^TestGcloudFunctionsV1$|^TestTerraformCloudFunctions2Function$|^TestConsoleFunctionsV1$|^TestTerraformCloudFunctionsFunction$`

// TestFunctionsWorkflowRunsTheGatedTests: it installs the pinned pack,
// checksum-verified, brings up an instance, runs the Functions tests with
// the gate set, fails on a skip, and deletes the clusters.
func TestFunctionsWorkflowRunsTheGatedTests(t *testing.T) {
	_, jobs := workflowJobs(t, "functions.yml")
	all := ""
	for _, j := range jobs {
		all += j
	}

	raw, err := os.ReadFile(filepath.Join("..", "..", "dependencies.json"))
	if err != nil {
		t.Fatal(err)
	}
	var deps struct {
		Components struct {
			Build struct {
				PackCli struct {
					Version string `json:"version"`
				} `json:"packCli"`
			} `json:"build"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &deps); err != nil {
		t.Fatal(err)
	}
	pack := deps.Components.Build.PackCli.Version
	if pack == "" {
		t.Fatal("dependencies.json pins no build.packCli.version")
	}

	for _, want := range []string{
		"https://github.com/buildpacks/pack/releases/download/v" + pack + "/pack-v" + pack + "-linux.tgz",
		`| sha256sum -c -`,
		"make build",
		// The compat binary, built once, and the tools shim and sink with it.
		`go test -c -tags=compat -o "$RUNNER_TEMP/test-binaries/compat.test" ./test/compat`,
		`CLOUDBURROW_TEST_TOOLS_PREBUILT=$RUNNER_TEMP/test-binaries`,
		`compat_shard run`,
		"./bin/cloudburrow up --detach",
		"./bin/cloudburrow wait",
		`scripts/compat-env.sh --strict --only`,
		"TESTS='" + functionsSelection + "'",
		// Every selected test in exactly one part.
		`grep -E "$TESTS" "$RUNNER_TEMP/test-binaries/compat.list"`,
		`CLOUDBURROW_TEST_FUNCTIONS=1 test_bin "$COMPAT_TEST" test/compat`,
		// The skip guard: every test of the part must have passed.
		`grep -q -- "^--- PASS: $t ("`,
		"cloudburrow diagnose",
		"kind delete cluster",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("functions.yml does not contain %q", want)
		}
	}
	if !regexp.MustCompile(`echo "[0-9a-f]{64}  \$RUNNER_TEMP/pack\.tgz" \| sha256sum -c -`).MatchString(all) {
		t.Error("functions.yml does not check pack's tarball against a pinned SHA-256")
	}

	// The selection names exactly the fifteen gated tests, the ungated
	// TestFunctionsAPI, TestFunctionsEventTriggers, TestFunctionsV1API,
	// TestFunctionsFields and TestFunctionsV1Fields (#1464),
	// and gcloud's, the console's and Terraform's Functions tests (#1377,
	// #1414, #1428),
	// so a renamed one cannot
	// drop out unnoticed.
	files, err := filepath.Glob(filepath.Join("..", "compat", "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	decl := regexp.MustCompile(`(?m)^func (Test\w+)\(t \*testing\.T\)`)
	re := regexp.MustCompile(functionsSelection)
	var got []string
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range decl.FindAllStringSubmatch(string(b), -1) {
			if re.MatchString(d[1]) {
				got = append(got, d[1])
			}
		}
	}
	for _, want := range []string{"TestFunctionsFrameworkBuiltWithBuildpacks", "TestFunctionsRebuildReusesLayers", "TestFunctionsBuildBrokenModulePathFails", "TestFunctionsSubmitBuildBuildpacks",
		"TestFunctionsNodejsBuiltWithBuildpacks", "TestFunctionsPythonBuiltWithBuildpacks",
		"TestFunctionsJavaBuiltWithBuildpacks", "TestFunctionsRubyBuiltWithBuildpacks", "TestFunctionsPHPBuiltWithBuildpacks", "TestFunctionsDotnetBuiltWithBuildpacks",
		"TestFunctionsAPIBuildsAndServes", "TestFunctionsAPI", "TestGcloudFunctions", "TestTerraformCloudFunctions2Function",
		"TestFunctionsEventTriggers", "TestFunctionsEventTriggerBuilds", "TestGcloudFunctionsEventTriggers",
		"TestFunctionsV1API", "TestFunctionsV1BuildsAndServes", "TestGcloudFunctionsV1", "TestConsoleFunctionsV1", "TestTerraformCloudFunctionsFunction",
		"TestFunctionsFields", "TestFunctionsV1Fields", "TestFunctionsSecretsBuildsAndMounts", "TestFunctionsSubmitBuildRuntimes2696",
		"TestFunctionsSubmitBuildRuntimesMore2759", "TestFunctionsSubmitBuildPHPFunction2775"} {
		found := false
		for _, g := range got {
			found = found || g == want
		}
		if !found {
			t.Errorf("-run %s does not select %s; it selects %q", functionsSelection, want, got)
		}
	}
	if len(got) != 28 {
		t.Errorf("-run %s selects %q; want the fifteen gated Functions tests, TestFunctionsAPI, TestFunctionsEventTriggers, "+
			"TestFunctionsV1API, TestFunctionsFields, TestFunctionsV1Fields, TestGcloudFunctions, TestGcloudFunctionsEventTriggers, TestGcloudFunctionsV1, "+
			"TestTerraformCloudFunctions2Function, TestConsoleFunctionsV1 and TestTerraformCloudFunctionsFunction", functionsSelection, got)
	}

	// The parts job's PARTS: each selected test in exactly one part, and
	// no part naming a test the selection does not.
	block := regexp.MustCompile(`(?s)\n\s*PARTS=\(\n(.*?)\n\s*\)\n`).FindStringSubmatch(all)
	if block == nil {
		t.Fatal("functions.yml's parts job has no PARTS=( ... )")
	}
	seen := map[string]int{}
	parts := 0
	for _, line := range strings.Split(block[1], "\n") {
		line = strings.Trim(strings.TrimSpace(line), `"`)
		if line == "" {
			continue
		}
		parts++
		for _, name := range strings.Fields(line) {
			seen[name]++
		}
	}
	for _, g := range got {
		if seen[g] != 1 {
			t.Errorf("%s is in %d of functions.yml's parts, want 1", g, seen[g])
		}
	}
	for name := range seen {
		if !slices.Contains(got, name) {
			t.Errorf("functions.yml's parts name %s, which %s does not select", name, functionsSelection)
		}
	}
	if parts < 2 {
		t.Errorf("functions.yml has %d parts; its tests take about 52 minutes and no job may run over 15", parts)
	}
}

// Every action pinned by the SHA ci.yml pins, and nothing beyond reading the
// repository.
func TestFunctionsWorkflowPinsActionsAndPermissions(t *testing.T) {
	uses := regexp.MustCompile(`(?m)^\s+- uses: ([^@\s]+)@(\S+)`)
	ci := map[string]string{}
	for _, m := range uses.FindAllStringSubmatch(readWorkflow(t, "ci.yml"), -1) {
		ci[m[1]] = m[2]
	}
	body := readWorkflow(t, "functions.yml")
	found := uses.FindAllStringSubmatch(body, -1)
	if len(found) == 0 {
		t.Fatal("functions.yml uses no actions")
	}
	for _, m := range found {
		// A sub-action (actions/cache/restore) is pinned by its repository's
		// pin (actions/cache).
		repo := m[1]
		if parts := strings.SplitN(repo, "/", 3); len(parts) == 3 {
			repo = parts[0] + "/" + parts[1]
		}
		want, ok := ci[repo]
		if !ok {
			t.Errorf("functions.yml uses %s, which ci.yml does not pin", m[1])
			continue
		}
		if want != m[2] {
			t.Errorf("%s is pinned at %s; ci.yml pins %s", m[1], m[2], want)
		}
	}
	if !strings.Contains(body, "\npermissions:\n  contents: read\n\n") {
		t.Error("functions.yml does not set top-level permissions to contents: read")
	}
	if n := strings.Count(body, "permissions:"); n != 1 {
		t.Errorf("functions.yml has %d permissions blocks; want the one top-level contents: read", n)
	}
	// A dispatched run is the only kind this workflow has, so the red-run
	// report must count a dispatch on main, in both of its jobs.
	report := readWorkflow(t, "report-red-runs.yml")
	if n := strings.Count(report, "github.event.workflow_run.event == 'workflow_dispatch'"); n != 2 {
		t.Errorf("report-red-runs.yml counts a dispatched run in %d jobs; want both", n)
	}
}
