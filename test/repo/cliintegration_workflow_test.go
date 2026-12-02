package repo

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// cli-integration.yml runs cmd/cloudburrow's integration tests in shard
// jobs from one compiled test binary (#2334), so no job passes 15 minutes
// (docs/ci.md, "No job over 15 minutes"). These keep that so.

// cliIntegrationNightly are the integration-tagged tests of cmd/cloudburrow
// that offline.yml runs nightly instead.
var cliIntegrationNightly = []string{"TestPrefetchThenUpOfflineWithNoEgress", "TestNoGoogleEgress"}

// cliIntegrationTests returns every Test function in cmd/cloudburrow's
// files built only with the integration tag.
func cliIntegrationTests(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", "..", "cmd", "cloudburrow", "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	fn := regexp.MustCompile(`(?m)^func (Test[A-Za-z0-9_]*)\(`)
	var tests []string
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(string(raw), "//go:build integration\n") {
			continue
		}
		for _, m := range fn.FindAllStringSubmatch(string(raw), -1) {
			tests = append(tests, m[1])
		}
	}
	slices.Sort(tests)
	return tests
}

// Every integration test of cmd/cloudburrow runs in exactly one shard of
// cli-integration.yml, or nightly in offline.yml; a test added without a
// shard fails here, on the pull request that adds it, rather than never
// running.
func TestCLIIntegrationShardsRunEveryTestOnce(t *testing.T) {
	const file = "cli-integration.yml"
	_, jobs := workflowJobs(t, file)
	shard, ok := jobs["shard"]
	if !ok {
		t.Fatalf("%s has no shard job", file)
	}
	lists := regexp.MustCompile(`(?m)^            tests: (.+)$`).FindAllStringSubmatch(shard, -1)
	if len(lists) < 2 {
		t.Fatalf("%s's shard job has %d tests: lists, want one a shard and at least two", file, len(lists))
	}
	if n := len(regexp.MustCompile(`(?m)^          - shard: `).FindAllString(shard, -1)); n != len(lists) {
		t.Errorf("%s's shard job has %d shards and %d tests: lists", file, n, len(lists))
	}
	in := map[string]int{}
	for i, l := range lists {
		fields := strings.Fields(l[1])
		if len(fields) == 0 {
			t.Errorf("%s's shard %d runs no test", file, i+1)
		}
		for _, name := range fields {
			if _, dup := in[name]; dup {
				t.Errorf("%s runs %s in shards %d and %d", file, name, in[name], i+1)
			}
			in[name] = i + 1
		}
	}

	all := cliIntegrationTests(t)
	if len(all) == 0 {
		t.Fatal("found no integration-tagged tests in cmd/cloudburrow")
	}
	offline := readWorkflow(t, "offline.yml")
	for _, name := range all {
		if slices.Contains(cliIntegrationNightly, name) {
			if _, ok := in[name]; ok {
				t.Errorf("%s runs %s, which is nightly, in offline.yml", file, name)
			}
			if !strings.Contains(offline, "-test.run '^"+name+"$'") {
				t.Errorf("offline.yml does not run %s", name)
			}
			continue
		}
		if _, ok := in[name]; !ok {
			t.Errorf("%s is in no shard of %s: add it to one (shard job's matrix)", name, file)
		}
	}
	for name := range in {
		if !slices.Contains(all, name) {
			t.Errorf("%s's shards run %s, which is no integration test of cmd/cloudburrow", file, name)
		}
	}
}

// Every job of cli-integration.yml has a timeout-minutes of 1 to 15, and
// the run fails when one took longer (scripts/ci-job-durations.sh).
func TestCLIIntegrationJobsTimeOutWithin15Minutes(t *testing.T) {
	const file = "cli-integration.yml"
	_, jobs := workflowJobs(t, file)
	line := regexp.MustCompile(`(?m)^    timeout-minutes: (.*)$`)
	for id, body := range jobs {
		m := line.FindAllStringSubmatch(body, -1)
		if len(m) != 1 {
			t.Errorf("%s's %s job has %d timeout-minutes lines, want one", file, id, len(m))
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(m[0][1]))
		if err != nil || n < 1 || n > 15 {
			t.Errorf("%s's %s job's timeout-minutes is %q, want 1 to 15", file, id, m[0][1])
		}
	}
	durations, ok := jobs["durations"]
	if !ok {
		t.Fatalf("%s has no durations job", file)
	}
	if !strings.Contains(durations, `sh scripts/ci-job-durations.sh "$GITHUB_REPOSITORY" "$GITHUB_RUN_ID" "$GITHUB_RUN_ATTEMPT" 15`) {
		t.Errorf("%s's durations job does not run scripts/ci-job-durations.sh on its own run with a limit of 15", file)
	}
	if !strings.Contains(durations, "if: always()") || !strings.Contains(durations, "actions: read") {
		t.Errorf("%s's durations job must run always, with actions: read", file)
	}
	m := regexp.MustCompile(`(?m)^    needs: \[([^\]]*)\]`).FindStringSubmatch(durations)
	if m == nil {
		t.Fatalf("%s's durations job has no needs list", file)
	}
	needs := strings.Split(m[1], ", ")
	for id := range jobs {
		if id != "durations" && !slices.Contains(needs, id) {
			t.Errorf("%s's durations job does not need its %s job", file, id)
		}
	}
}
