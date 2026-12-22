package repo

import (
	"regexp"
	"strings"
	"testing"
)

// TestRemotehostsBinariesFailLoudly (#2309): ci.yml's remotehosts-binaries
// job compiles internal/remotecompute's and cmd/cloudburrow's test binaries
// once a run, and the remotehosts part that runs the stand-in tests runs
// them (scripts/remote-compute-shard.sh standin-tests with
// REMOTECOMPUTE_TEST and CLOUDBURROW_CMD_TEST) rather than build them,
// which was most of its step's 11 minutes. A failed build must fail
// that part at once, naming the job, not fall back to go test: the job
// has no continue-on-error, ci-green needs it, and the compat job runs
// when it failed, so the other shards' parts still run.
func TestRemotehostsBinariesFailLoudly(t *testing.T) {
	_, jobs := workflowJobs(t, "ci.yml")
	bins, ok := jobs["remotehosts-binaries"]
	if !ok {
		t.Fatal("ci.yml has no remotehosts-binaries job")
	}
	if strings.Contains(bins, "continue-on-error") {
		t.Error("remotehosts-binaries has continue-on-error")
	}
	for _, want := range []string{
		`go test -c -ldflags='-s -w' -o "$RUNNER_TEMP/remotehosts-binaries/remotecompute.test" ./internal/remotecompute/`,
		`go test -c -ldflags='-s -w' -o "$RUNNER_TEMP/remotehosts-binaries/cloudburrow-cmd.test" ./cmd/cloudburrow/`,
		"name: remotehosts-binaries",
		"if-no-files-found: error",
	} {
		if !strings.Contains(bins, want) {
			t.Errorf("remotehosts-binaries does not have %s", want)
		}
	}

	compat := jobs["compat"]
	if !regexp.MustCompile(`needs: \[[^\]]*\bremotehosts-binaries\b`).MatchString(compat) {
		t.Error("the compat job does not need remotehosts-binaries")
	}
	if !strings.Contains(compat, "needs.remotehosts-binaries.result == 'failure'") {
		t.Error("the compat job does not run its other shards' parts when remotehosts-binaries failed")
	}
	req := regexp.MustCompile(`(?s)- name: Require the stand-in tests' binaries\n\s+if: matrix\.shard == 'remotehosts' && steps\.part\.outputs\.standin == 'true' && needs\.remotehosts-binaries\.result != 'success'(?: && env\.COMPAT_REFUSED != '1')?\n.*?exit 1`)
	step := req.FindString(compat)
	if step == "" {
		t.Error("the remotehosts standin part does not fail at once when remotehosts-binaries did not succeed")
	} else if !strings.Contains(step, "::error") || !strings.Contains(step, "remotehosts-binaries") {
		t.Errorf("the standin part's failure does not name the remotehosts-binaries job:\n%s", step)
	}
	run := regexp.MustCompile(`(?s)- name: Run the stand-in remote hosts' tests\n.*?remote-compute-shard\.sh standin-tests`).FindString(compat)
	if run == "" {
		t.Fatal("the compat job has no step running remote-compute-shard.sh standin-tests")
	}
	for _, v := range []string{"REMOTECOMPUTE_TEST=$RUNNER_TEMP/remotehosts-binaries/remotecompute.test", "CLOUDBURROW_CMD_TEST=$RUNNER_TEMP/remotehosts-binaries/cloudburrow-cmd.test"} {
		if !strings.Contains(run, v) {
			t.Errorf("the stand-in tests' step does not set %s, so it would build them with go test", v)
		}
	}
	if regexp.MustCompile(`(?s)download-artifact@[^\n]*\n\s+if: [^\n]*standin[^\n]*\n\s+continue-on-error`).MatchString(compat) {
		t.Error("the stand-in tests' binaries' download has continue-on-error")
	}

	if !regexp.MustCompile(`needs: \[[^\]]*\bremotehosts-binaries\b`).MatchString(jobs["ci-green"]) {
		t.Error("ci-green does not need remotehosts-binaries")
	}
}
