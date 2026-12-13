package repo

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The linux/arm64 nightly (#689) can only really run on GitHub's arm64
// runners. What can be checked here is its shape: where it runs, when, that
// it brings an instance up and runs an SDK subset, and that nothing in it
// can run unbounded or unpinned.

// workflowJobs splits a workflow file into its trigger block and its
// top-level jobs, by name, with comment lines dropped so that only what runs
// is checked.
func workflowJobs(t *testing.T, file string) (string, map[string]string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", file))
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") {
			kept = append(kept, line)
		}
	}
	text := strings.Join(kept, "\n")
	head, body, ok := strings.Cut(text, "\njobs:\n")
	if !ok {
		t.Fatalf("%s has no jobs", file)
	}
	_, on, ok := strings.Cut(head, "\non:\n")
	if !ok {
		t.Fatalf("%s has no on: block", file)
	}
	on, _, _ = strings.Cut(on, "\n\n")
	jobs := map[string]string{}
	header := regexp.MustCompile(`^  ([a-z0-9-]+):$`)
	name := ""
	for _, line := range strings.Split(body, "\n") {
		if m := header.FindStringSubmatch(line); m != nil {
			name = m[1]
			continue
		}
		if name != "" {
			jobs[name] += line + "\n"
		}
	}
	return on, jobs
}

func TestArm64WorkflowRunsNightlyOnArm64(t *testing.T) {
	on, jobs := workflowJobs(t, "arm64.yml")
	for _, want := range []string{"schedule:", "cron:", "workflow_dispatch:"} {
		if !strings.Contains(on, want) {
			t.Errorf("arm64.yml's triggers have no %s:\n%s", want, on)
		}
	}
	// Runners are what the merge queue waits on (#689).
	for _, never := range []string{"pull_request", "merge_group"} {
		if strings.Contains(on, never) {
			t.Errorf("arm64.yml runs on %s; it is nightly and by hand only", never)
		}
	}
	if len(jobs) == 0 {
		t.Fatal("arm64.yml has no jobs")
	}
	runsOn := regexp.MustCompile(`(?m)^    runs-on: (.+)$`)
	timeout := regexp.MustCompile(`(?m)^    timeout-minutes: [1-9][0-9]*$`)
	for name, j := range jobs {
		// bigquery-emulator only builds the embedded emulator binaries, once
		// per run and from ci.yml's cache (#1130); it cross-compiles, so it
		// runs on the runner ci.yml's build uses. Every other job tests arm64.
		// durations only reads the run's jobs from the API.
		wantRunner := "ubuntu-24.04-arm"
		if name == "bigquery-emulator" || name == "durations" {
			wantRunner = "ubuntu-latest"
		}
		if m := runsOn.FindStringSubmatch(j); m == nil || m[1] != wantRunner {
			t.Errorf("job %s does not run on %s: %v", name, wantRunner, m)
		}
		if !timeout.MatchString(j) {
			t.Errorf("job %s has no timeout-minutes", name)
		}
	}
}

func TestArm64WorkflowRunsCheckUpAndACompatSubset(t *testing.T) {
	_, jobs := workflowJobs(t, "arm64.yml")
	all := ""
	for _, j := range jobs {
		all += j
	}
	for _, want := range []string{
		"make build",
		"./bin/cloudburrow up --detach",
		"./bin/cloudburrow wait",
		// compat.test, compiled once by compat-binary, run as go test
		// would run it (.github/scripts/test-bin.sh).
		"go test -c -tags=compat -o \"$RUNNER_TEMP/compat/compat.test\" ./test/compat/",
		". .github/scripts/test-bin.sh",
		`test_bin "$COMPAT_TEST" test/compat -count=1 -timeout "$(left)" -v -run "$TESTS"`,
		// The skip guard: every selected test must have passed.
		`test_bin "$COMPAT_TEST" test/compat -list "$TESTS"`,
		`grep -q -- "^--- PASS: $t ("`,
		"kind delete cluster",
		"kind export logs",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("arm64.yml does not contain %q", want)
		}
	}
	// The cluster job runs the build and compat-binary jobs' binaries,
	// with no Go build of its own: make build and compat.test's compile
	// were 11 of its 12 to 14 minutes (run 46453118238).
	cluster := jobs["cluster"]
	if !strings.Contains(cluster, "needs: [build, compat-binary]") {
		t.Error("arm64.yml's cluster job does not need build and compat-binary")
	}
	for _, never := range []string{"make build", "go build", "go test"} {
		if strings.Contains(cluster, never) {
			t.Errorf("arm64.yml's cluster job runs %s; it runs the binaries built before it", never)
		}
	}
	for _, artifact := range []string{"name: arm64-cli", "name: arm64-compat-test"} {
		if !strings.Contains(cluster, artifact) {
			t.Errorf("arm64.yml's cluster job does not download %s", artifact)
		}
	}
	// The subset names official-SDK tests that exist in test/compat.
	m := regexp.MustCompile(`TESTS='([^']+)'`).FindStringSubmatch(all)
	if m == nil {
		t.Fatal("arm64.yml sets no TESTS regex")
	}
	re, err := regexp.Compile(m[1])
	if err != nil {
		t.Fatalf("TESTS is not a valid regex: %v", err)
	}
	// A renamed test would drop out of the subset silently: the skip guard
	// lists what matches, so it would not notice. Count what matches here.
	files, err := filepath.Glob(filepath.Join("..", "compat", "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	decl := regexp.MustCompile(`(?m)^func (Test\w+)\(t \*testing\.T\)`)
	var storage, pubsub int
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range decl.FindAllStringSubmatch(string(b), -1) {
			if !re.MatchString(d[1]) {
				continue
			}
			switch {
			case strings.HasPrefix(d[1], "TestStorage"):
				storage++
			case strings.HasPrefix(d[1], "TestPubSub"):
				pubsub++
			}
		}
	}
	// The eight Storage and four Pub/Sub tests the workflow names.
	if storage != 8 || pubsub != 4 {
		t.Errorf("TESTS matches %d Storage and %d Pub/Sub tests in test/compat; the workflow names 8 and 4", storage, pubsub)
	}
}

// The check job is make check in parts (#2273): fmt-check and vet, every
// test-race-shard numbered shard of one RACE_SHARDS and one wasm shard per
// Makefile WASM_PKGS entry, so that nothing make check runs is dropped;
// and each part has at most 15 minutes. make build, with its arm64 check,
// is the build job's.
func TestArm64WorkflowCheckCoversMakeCheckInParts(t *testing.T) {
	_, jobs := workflowJobs(t, "arm64.yml")
	j, ok := jobs["check"]
	if !ok {
		t.Fatal("arm64.yml has no check job")
	}
	if m := regexp.MustCompile(`(?m)^    timeout-minutes: ([0-9]+)$`).FindStringSubmatch(j); m == nil {
		t.Error("the check job has no timeout-minutes")
	} else if n, _ := strconv.Atoi(m[1]); n > 15 {
		t.Errorf("the check job's timeout-minutes is %d; each part must finish within 15", n)
	}
	runs := regexp.MustCompile(`(?m)^            run: (.+)$`).FindAllStringSubmatch(j, -1)
	var all []string
	for _, r := range runs {
		all = append(all, r[1])
	}
	has := func(s string) bool {
		for _, r := range all {
			if r == s {
				return true
			}
		}
		return false
	}
	if !has("make fmt-check vet") {
		t.Errorf("the check job does not run make fmt-check vet: %q", all)
	}
	if b := jobs["build"]; !strings.Contains(b, "\n          make build\n") || !strings.Contains(b, "GOARCH=arm64") {
		t.Error("arm64.yml's build job does not run make build and check that bin/cloudburrow is arm64")
	}
	shards := 0
	for _, r := range all {
		if m := regexp.MustCompile(`RACE_SHARDS=([0-9]+)`).FindStringSubmatch(r); m != nil {
			shards, _ = strconv.Atoi(m[1])
			break
		}
	}
	if shards < 1 {
		t.Fatalf("the check job runs no test-race-shard RACE_SHARDS=N: %q", all)
	}
	for i := 0; i < shards; i++ {
		if want := fmt.Sprintf("make test-race-shard RACE_SHARDS=%d RACE_SHARD=%d", shards, i); !has(want) {
			t.Errorf("the check job does not run %q", want)
		}
	}
	mk, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^WASM_PKGS\s*:=\s*(.+)$`).FindSubmatch(mk)
	if m == nil {
		t.Fatal("the Makefile sets no WASM_PKGS")
	}
	wasm := len(strings.Fields(string(m[1])))
	for i := 1; i <= wasm; i++ {
		if want := fmt.Sprintf("make test-race-shard WASM_SHARDS=%d RACE_SHARD=wasm-%d WASM_TEST_TIMEOUT=13m", wasm, i); !has(want) {
			t.Errorf("the check job does not run %q", want)
		}
	}
	if got := len(all); got != 1+shards+wasm {
		t.Errorf("the check job has %d parts; want fmt-check and vet, %d race shards and %d wasm shards: %q", got, shards, wasm, all)
	}
}

// Every action is pinned by SHA, and by the same SHA ci.yml pins, so a
// dependency update cannot leave the nightly on an older action.
func TestArm64WorkflowPinsActionsLikeCI(t *testing.T) {
	uses := regexp.MustCompile(`(?m)^\s+- uses: ([^@\s]+)@(\S+)`)
	read := func(file string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", file))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	ci := map[string]string{}
	for _, m := range uses.FindAllStringSubmatch(read("ci.yml"), -1) {
		ci[m[1]] = m[2]
	}
	sha := regexp.MustCompile(`^[0-9a-f]{40}$`)
	found := uses.FindAllStringSubmatch(read("arm64.yml"), -1)
	if len(found) == 0 {
		t.Fatal("arm64.yml uses no actions")
	}
	for _, m := range found {
		if !sha.MatchString(m[2]) {
			t.Errorf("%s is not pinned by SHA: %s", m[1], m[2])
		}
		if want, ok := ci[m[1]]; ok && want != m[2] {
			t.Errorf("%s is pinned at %s; ci.yml pins %s", m[1], m[2], want)
		}
	}
}

// The workflow asks for nothing beyond reading the repository, and the
// durations job for reading the run's jobs too.
func TestArm64WorkflowHasMinimalPermissions(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "arm64.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "\npermissions:\n  contents: read\n\n") {
		t.Error("arm64.yml does not set top-level permissions to contents: read")
	}
	if n := strings.Count(string(b), "permissions:"); n != 2 {
		t.Errorf("arm64.yml has %d permissions blocks; want the top-level contents: read and durations'", n)
	}
	_, jobs := workflowJobs(t, "arm64.yml")
	for id, j := range jobs {
		if !strings.Contains(j, "permissions:") {
			continue
		}
		if id != "durations" || !strings.Contains(j, "    permissions:\n      contents: read\n      actions: read\n    steps:") {
			t.Errorf("arm64.yml's %s job asks for permissions beyond contents: read and, for durations, actions: read", id)
		}
	}
}
