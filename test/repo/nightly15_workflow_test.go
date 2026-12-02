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

// offline.yml, footprint.yml and arm64.yml hold to ci.yml's rule that no job
// runs longer than 15 minutes (docs/ci.md, "No job over 15 minutes"): each
// builds what its tests run in jobs of its own, and a durations job fails
// the run when any job took longer.

// Every job has a timeout-minutes of 1 to 15, and the durations job runs
// scripts/ci-job-durations.sh on its own run, after every other job.
func TestNightlyJobsTimeOutWithin15Minutes(t *testing.T) {
	line := regexp.MustCompile(`(?m)^    timeout-minutes: (.*)$`)
	for _, file := range []string{"offline.yml", "footprint.yml", "arm64.yml"} {
		_, jobs := workflowJobs(t, file)
		if len(jobs) == 0 {
			t.Fatalf("%s has no jobs", file)
		}
		for id, body := range jobs {
			m := line.FindAllStringSubmatch(body, -1)
			if len(m) != 1 {
				t.Errorf("%s's %s job has %d timeout-minutes lines, want one", file, id, len(m))
				continue
			}
			if n, err := strconv.Atoi(strings.TrimSpace(m[0][1])); err != nil || n < 1 || n > 15 {
				t.Errorf("%s's %s job's timeout-minutes is %q, want 1 to 15", file, id, m[0][1])
			}
		}
		durations, ok := jobs["durations"]
		if !ok {
			t.Errorf("%s has no durations job", file)
			continue
		}
		if !strings.Contains(durations, `sh scripts/ci-job-durations.sh "$GITHUB_REPOSITORY" "$GITHUB_RUN_ID" "$GITHUB_RUN_ATTEMPT" 15`) {
			t.Errorf("%s's durations job does not run scripts/ci-job-durations.sh on its own run with a limit of 15", file)
		}
		if !strings.Contains(durations, "if: always()") || !strings.Contains(durations, "actions: read") {
			t.Errorf("%s's durations job must run always, with actions: read", file)
		}
		m := regexp.MustCompile(`(?m)^    needs: \[([^\]]*)\]`).FindStringSubmatch(durations)
		if m == nil {
			t.Errorf("%s's durations job has no needs list", file)
			continue
		}
		needs := strings.Split(m[1], ", ")
		for id := range jobs {
			if id != "durations" && !slices.Contains(needs, id) {
				t.Errorf("%s's durations job does not need its %s job", file, id)
			}
		}
	}
}

// offline.yml's two test jobs run the integration test binary and a CLI
// built before them, with no Go build of their own: test-binary's
// compile and the CLI's build were 12 to 15 minutes of the egress job.
// The guarded CLI is built from the file the test overlays, and checked
// for the guard; the test checks it again.
func TestOfflineWorkflowRunsPrebuiltBinaries(t *testing.T) {
	_, jobs := workflowJobs(t, "offline.yml")
	for id, want := range map[string][]string{
		"test-binary": {`go test -c -tags=integration -o "$RUNNER_TEMP/offline/cloudburrow.test" ./cmd/cloudburrow/`},
		"cli":         {`go build -o "$RUNNER_TEMP/offline/cloudburrow" ./cmd/cloudburrow`},
		"egress-cli": {
			`guard="$GITHUB_WORKSPACE/cmd/cloudburrow/testdata/egressguard/zz_cloudburrow_egressguard.go"`,
			`go build -overlay "$RUNNER_TEMP/overlay.json" -o "$RUNNER_TEMP/offline/cloudburrow-egress" .`,
			`net\.errCloudBurrowEgress`,
		},
		"offline": {
			"needs: [test-binary, cli]",
			`export CLOUDBURROW_TEST_CLI="$RUNNER_TEMP/offline/cloudburrow"`,
			`CLOUDBURROW_TEST_OFFLINE: "1"`,
			"-test.run '^TestPrefetchThenUpOfflineWithNoEgress$'",
			"grep -q -- '^--- PASS: TestPrefetchThenUpOfflineWithNoEgress ('",
		},
		"egress": {
			"needs: [test-binary, egress-cli]",
			`export CLOUDBURROW_TEST_EGRESS_CLI="$RUNNER_TEMP/offline/cloudburrow-egress"`,
			`CLOUDBURROW_TEST_EGRESS: "1"`,
			"-test.run '^TestNoGoogleEgress$'",
			"grep -q -- '^--- PASS: TestNoGoogleEgress ('",
		},
	} {
		body, ok := jobs[id]
		if !ok {
			t.Errorf("offline.yml has no %s job", id)
			continue
		}
		for _, w := range want {
			if !strings.Contains(body, w) {
				t.Errorf("offline.yml's %s job does not contain %q", id, w)
			}
		}
	}
	for _, id := range []string{"offline", "egress"} {
		for _, never := range []string{"go build", "go test", "make "} {
			if strings.Contains(jobs[id], never) {
				t.Errorf("offline.yml's %s job runs %s; it runs the binaries built before it", id, never)
			}
		}
	}
	// The file egress-cli overlays is the one the test overlays, and the
	// test reads CLOUDBURROW_TEST_EGRESS_CLI and checks it for the guard.
	src, err := os.ReadFile(filepath.Join("..", "..", "cmd", "cloudburrow", "egress_integration_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{
		`const egressGuardFile = "testdata/egressguard/zz_cloudburrow_egressguard.go"`,
		`os.Getenv("CLOUDBURROW_TEST_EGRESS_CLI")`,
		`net\.errCloudBurrowEgress`,
	} {
		if !strings.Contains(string(src), w) {
			t.Errorf("cmd/cloudburrow/egress_integration_test.go does not contain %q", w)
		}
	}
	guard, err := os.ReadFile(filepath.Join("..", "..", "cmd", "cloudburrow", "testdata", "egressguard", "zz_cloudburrow_egressguard.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(guard), "package net\n") || !strings.Contains(string(guard), "var errCloudBurrowEgress = ") {
		t.Error("the egress guard's file is not package net with errCloudBurrowEgress")
	}
}

// footprint.yml's measure job runs what make footprint runs after make
// build, on the build job's make build.
func TestFootprintWorkflowMeasuresMakeFootprintsWay(t *testing.T) {
	mk, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mk), "\nfootprint: build\n\tscripts/footprint.sh footprint.json\n") {
		t.Fatal("make footprint is no longer make build then scripts/footprint.sh footprint.json: change footprint.yml with it")
	}
	_, jobs := workflowJobs(t, "footprint.yml")
	if b := jobs["build"]; !strings.Contains(b, "      - run: make build\n") || !strings.Contains(b, "name: footprint-cli") {
		t.Error("footprint.yml's build job does not run make build and upload its CLI")
	}
	f := jobs["footprint"]
	for _, w := range []string{"needs: build", "name: footprint-cli", "      - run: scripts/footprint.sh footprint.json\n", "path: footprint.json"} {
		if !strings.Contains(f, w) {
			t.Errorf("footprint.yml's footprint job does not contain %q", w)
		}
	}
}
