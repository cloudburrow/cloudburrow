package repo

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The rest of #2816: every GitHub API call whose failure can turn a green
// run red waits out GitHub's rate limit. A gh call goes through
// .github/scripts/bounded.sh (or gh-api.sh's helpers), not a bare
// `timeout <seconds>`, which bounds the call but takes a refusal by the
// limit for a failure: report-red-runs.yml, action-selftest.yml's
// verify-cleanup and release.yml's promote, tap and runtime-image-publish
// now check out bounded.sh and gh-api.sh alone for it (release.yml's at the
// tag, as its every checkout), and scripts/spanner-emulator-fetch.sh
// (ci.yml's build job) and scripts/osv-mirror.sh call it too.
//
// The one exception is scheduled-release.yml's tag job. It holds contents:
// write, so it checks out nothing and runs nothing from the source tree
// (TestScheduledReleaseWorkflow), and bounded.sh is not on disk there. Its
// two gh api calls wait out the rate limit inline, in the step itself:
// TestTagJobWaitsOutTheRateLimitInline.

// ghRateFiles are the files the check reads: networkBoundFiles and the
// scripts the workflows run that call gh.
func ghRateFiles(t *testing.T) []string {
	t.Helper()
	files := networkBoundFiles(t)
	for _, s := range []string{"spanner-emulator-fetch.sh", "osv-mirror.sh", "require-ci-green.sh", "require-upgrade-green.sh", "scheduled-release.sh", "ci-job-durations.sh", "ci-job-trend.sh"} {
		files = append(files, filepath.Join("..", "..", "scripts", s))
	}
	return files
}

// ghWaitsOut: what may precede a gh call on its line. bounded.sh (or
// osv-mirror.sh's bounded, which runs it), or gh-api.sh's own helpers.
var ghWaitsOut = regexp.MustCompile(`(?:bounded\.sh\b.*|(?:^|[\s;&|(!]|\$\()bounded\s.*|\bgh_api_bounded\s+\S+\s+)$`)

func TestGhCallsWaitOutTheRateLimit(t *testing.T) {
	_, sched := workflowJobs(t, "scheduled-release.yml")
	tagJob := sched["tag"]
	for _, f := range ghRateFiles(t) {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		rel, _ := filepath.Rel(filepath.Join("..", ".."), f)
		lines, nums := logicalLines(string(raw))
		for i, l := range lines {
			for _, m := range otherCall.FindAllStringSubmatchIndex(l, -1) {
				call := l[m[2]:m[3]]
				if !strings.HasPrefix(call, "gh") {
					continue
				}
				if rel == filepath.Join(".github", "workflows", "scheduled-release.yml") && tagJobWaitsInline(tagJob, l) {
					continue
				}
				if !ghWaitsOut.MatchString(l[:m[2]]) {
					t.Errorf("%s:%d: %s outside bounded.sh, so a refusal by GitHub's rate limit fails it (docs/ci.md, \"GitHub's rate limit\"): %s", rel, nums[i], call, strings.TrimSpace(l))
				}
			}
		}
	}
}

// tagInlineWait is how scheduled-release.yml's tag job waits out the rate
// limit without a checkout: each gh api try bounded, only a refusal by the
// limit tried again, after the reset `gh api rate_limit` gives, and no wait
// begun past the job's deadline.
var tagInlineWait = []string{
	"              if timeout -k 5 60 gh api \"$@\" 2>\"${err}\"; then\n",
	"              if [ \"${n}\" -ge 10 ] || ! grep -Eqi 'rate limit|HTTP 429' \"${err}\"; then\n",
	"              reset=\"$(timeout -k 5 20 gh api rate_limit --jq '[.resources[] | select(.remaining == 0) | .reset] | min // empty' 2>/dev/null)\" || reset=\"\"\n",
	"              if [ $((now + pause)) -gt \"${deadline}\" ]; then\n",
	"              sleep \"${pause}\"\n",
}

// tagJobWaitsInline: line is one of the tag job's two inline gh api calls,
// and the job checks out nothing and has the whole inline wait. Nothing
// else, in that file or any other, is let off bounded.sh.
func tagJobWaitsInline(tagJob, line string) bool {
	if tagJob == "" || strings.Contains(tagJob, "actions/checkout") {
		return false
	}
	for _, w := range tagInlineWait {
		if !strings.Contains(tagJob, w) {
			return false
		}
	}
	return line+"\n" == tagInlineWait[0] || line+"\n" == tagInlineWait[2]
}

// scheduled-release.yml's tag job, which can write, checks out nothing and
// waits out the rate limit inline, for both its calls.
func TestTagJobWaitsOutTheRateLimitInline(t *testing.T) {
	_, js := workflowJobs(t, "scheduled-release.yml")
	j := js["tag"]
	if j == "" {
		t.Fatal("scheduled-release.yml has no job tag")
	}
	if strings.Contains(j, "actions/checkout") {
		t.Error("scheduled-release.yml's tag checks out the source tree; it can write, so it must run nothing from it")
	}
	for _, w := range tagInlineWait {
		if !strings.Contains(j, w) {
			t.Errorf("scheduled-release.yml's tag lacks %q: it no longer waits out GitHub's rate limit inline (#2816)", strings.TrimSpace(w))
		}
	}
	for _, call := range []string{`object="$(api "creating the tag object ${TAG}" `, `api "creating the ref refs/tags/${TAG}" `} {
		if !strings.Contains(j, call) {
			t.Errorf("scheduled-release.yml's tag does not make %q through its inline wait", call)
		}
	}
}

// The check finds a bare or timeout-bounded gh, and passes bounded.sh's.
func TestGhCallsWaitOutTheRateLimitCheck(t *testing.T) {
	for _, c := range []struct {
		line string
		ok   bool
	}{
		{`  timeout 60 gh issue close "$n" --repo "$REPO" || { echo "::error::x"; exit 1; }`, false},
		{`  if ! gh release download "$tag" --repo "$repo" --pattern "$archive"; then`, false},
		{`  n=$(.github/scripts/bounded.sh -m 60 -t 3 "the issues" -- gh issue list --repo "$REPO")`, true},
		{`  bounded -m 60 "a new issue" -- gh issue create --repo "$repo" --title "$title"`, true},
		{`  _r=$(gh_api_bounded 20 gh api rate_limit --jq .resources)`, true},
	} {
		m := otherCall.FindStringSubmatchIndex(c.line)
		if m == nil {
			t.Errorf("otherCall did not match %q", c.line)
			continue
		}
		if got := ghWaitsOut.MatchString(c.line[:m[2]]); got != c.ok {
			t.Errorf("ghWaitsOut(%q) = %v, want %v", c.line, got, c.ok)
		}
	}
}

// Each job that gained a checkout for bounded.sh checks out bounded.sh and
// gh-api.sh alone, pinned, and leaves no token in it: promote, with
// contents: write, gains nothing else from it. release.yml's are the tag's
// own copies (RELEASE_REF), so a release never runs main's scripts.
func TestRateLimitCheckoutsAreSparse(t *testing.T) {
	pin := regexp.MustCompile(`(?m)^\s+- uses: (actions/checkout@[0-9a-f]{40} # v[0-9.]+)$`).FindStringSubmatch(readWorkflow(t, "ci.yml"))
	if pin == nil {
		t.Fatal("ci.yml has no pinned actions/checkout")
	}
	sparse := func(ref string) string {
		return `      - uses: ` + pin[1] + `
        with:
` + ref + `          sparse-checkout: |
            .github/scripts/bounded.sh
            .github/scripts/gh-api.sh
          sparse-checkout-cone-mode: false
          filter: blob:limit=1g
          persist-credentials: false
      - `
	}
	for file, c := range map[string]struct {
		ref  string
		jobs []string
	}{
		"action-selftest.yml": {"", []string{"verify-cleanup"}},
		"release.yml":         {"          ref: ${{ env.RELEASE_REF }}\n", []string{"runtime-image-publish", "promote", "tap"}},
	} {
		file, jobs, sparse := file, c.jobs, sparse(c.ref)
		_, js := workflowJobs(t, file)
		for _, name := range jobs {
			j, ok := js[name]
			if !ok {
				t.Errorf("%s has no job %s", file, name)
				continue
			}
			if !strings.Contains(j, sparse) {
				t.Errorf("%s's %s does not check out bounded.sh and gh-api.sh alone:\n%s", file, name, sparse)
			}
			if !strings.Contains(j, ".github/scripts/bounded.sh ") {
				t.Errorf("%s's %s does not call bounded.sh", file, name)
			}
		}
	}
}

// compat-coverage and nightly-coverage download the parts' compat-log-*
// with actions/download-artifact and no more permissions than the
// workflow's: fetch-artifact.sh would spend about 340 GitHub API calls a
// run against the same installation rate limit #2816 is about, which the
// action's artifact service does not.
func TestCoverageJobsDownloadLogsWithDownloadArtifact(t *testing.T) {
	for file, job := range map[string]string{"ci.yml": "compat-coverage", "nightly-sql-ephemeral.yml": "nightly-coverage"} {
		_, js := workflowJobs(t, file)
		j := js[job]
		if j == "" {
			t.Fatalf("%s has no job %s", file, job)
		}
		if !strings.Contains(j, "uses: actions/download-artifact@") || !strings.Contains(j, "pattern: compat-log-*\n          path: logs\n") {
			t.Errorf("%s's %s no longer downloads compat-log-* into logs with actions/download-artifact", file, job)
		}
		for _, bad := range []string{"fetch-artifact.sh", "permissions:", "GH_TOKEN"} {
			if strings.Contains(j, bad) {
				t.Errorf("%s's %s has %q: it downloads its logs with actions/download-artifact, which spends none of the API rate limit (#2816)", file, job, bad)
			}
		}
	}
}

// osv-mirror.sh's upload, refused once by the rate limit with its reset
// 2 s away, waits and uploads (release.yml's osv-mirror job).
func TestOSVMirrorUploadWaitsOutTheRateLimit(t *testing.T) {
	requireTools(t, "sh", "bash", "jq")
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "osv-mirror.sh"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "osv-mirror-SHA256SUMS"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin, data := ghFake(t, map[string]string{"reset-in": "2", "refuse": "release upload\n", "answer": ""})
	code, out, took := runWithGh(t, bin, data, []string{"GITHUB_REPOSITORY=o/r", "RUNNER_TEMP=" + t.TempDir()}, "sh", script, "upload", "v9.9.9", dir)
	if code != 0 || !strings.Contains(out, "uploaded 1 mirror files to v9.9.9") || !strings.Contains(out, "waiting ") {
		t.Fatalf("osv-mirror.sh upload: exit %d:\n%s", code, out)
	}
	if took < 2*time.Second {
		t.Errorf("took %s: the reset 2 s away was not waited for\n%s", took, out)
	}
	calls, _ := os.ReadFile(filepath.Join(data, "calls"))
	if n := strings.Count(string(calls), "release upload v9.9.9"); n != 2 {
		t.Errorf("gh release upload ran %d times, want 2 (refused, then after the wait):\n%s", n, calls)
	}
}

// gh said "release not found" of a release that was there when the rate
// limit refused its lookup (main run 49109352314's build jobs failed on
// spanner-emulator-1.5.58-cb.57392b206887). bounded.sh -q takes a "not
// found" for an answer only while `gh api rate_limit` gives no resource
// spent: with one spent it waits for the reset and asks again.
func TestBoundedRateLimitedReleaseViewIsNotNotFound(t *testing.T) {
	requireTools(t, "bash", "jq")
	bin, data := ghFake(t, map[string]string{"reset-in": "2", "notfound": "release view\n", "answer": "v0.16.0\n"})
	err, out, took := runCIScript(t, "bounded.sh", []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "FAKE_GH=" + data},
		"-q", "-m", "20", "the release", "--", "gh", "release", "view", "spanner-emulator-1.5.58-cb.57392b206887")
	if err != nil || !strings.HasSuffix(out, "v0.16.0\n") || !strings.Contains(out, "GitHub's rate limit") {
		t.Fatalf("bounded.sh -q took a rate-limited \"release not found\" for an answer: %v\n%s", err, out)
	}
	if took < 2*time.Second {
		t.Errorf("took %s: the reset 2 s away was not waited for\n%s", took, out)
	}

	// With nothing spent, "release not found" is the answer: -q returns it
	// at once, with no ::error and no wait.
	bin, data = ghFake(t, map[string]string{"notfound": "release view\n", "answer": "v0.16.0\n"})
	err, out, took = runCIScript(t, "bounded.sh", []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "FAKE_GH=" + data},
		"-q", "-m", "20", "the release", "--", "gh", "release", "view", "no-such")
	if err == nil || strings.Contains(out, "::error") || strings.Contains(out, "waiting") || took > 5*time.Second {
		t.Errorf("bounded.sh -q on a true \"release not found\": %v in %s\n%s", err, took, out)
	}
}
