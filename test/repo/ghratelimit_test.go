package repo

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// GitHub's rate limit in CI's API calls (#2816). Landing 206's ci-green
// (run 49104290315) failed its 15-minute check on "API rate limit exceeded
// for installation" five times in 100 s, every job it checks having
// passed. The calls now go through .github/scripts/gh-api.sh, which waits
// as long as GitHub asks (Retry-After, X-RateLimit-Reset, or for gh the
// reset `gh api rate_limit` gives) within the caller's bound, and fails,
// saying why, when the bound runs out first: never a pass unchecked.

// fakeRateLimitedGh is a gh that answers `api rate_limit --jq <filter>`
// with the core resource spent until $FAKE_GH/reset-in seconds from now
// (none spent when that file is missing: a secondary limit), refuses a
// call matching a line of $FAKE_GH/refuse with GitHub's rate-limit message
// (each line once; the line "always" refuses every other call), answers
// a call matching a line of $FAKE_GH/notfound "release not found" (each
// line once), and
// otherwise answers `api <path>` with $FAKE_GH/page-<n>.json for the
// path's page=<n>, or $FAKE_GH/answer, and any other command with
// $FAKE_GH/answer. Every call is appended to $FAKE_GH/calls.
const fakeRateLimitedGh = `#!/bin/sh
echo "$*" >>"$FAKE_GH/calls"
if [ "$1 $2" = "api rate_limit" ]; then
  now=$(date +%s)
  if [ -f "$FAKE_GH/reset-in" ]; then
    reset=$((now + $(cat "$FAKE_GH/reset-in"))) rem=0
  else
    reset=$((now + 3600)) rem=10
  fi
  printf '{"resources":{"core":{"remaining":%s,"reset":%s},"graphql":{"remaining":4000,"reset":%s}}}' "$rem" "$reset" $((now + 3600)) | jq -r "$4"
  exit
fi
if [ -f "$FAKE_GH/refuse" ]; then
  if grep -qx always "$FAKE_GH/refuse"; then
    echo "gh: API rate limit exceeded for installation ID 1. (HTTP 403)" >&2
    exit 1
  fi
  while read -r pat; do
    case "$*" in *"$pat"*)
      grep -vxF -- "$pat" "$FAKE_GH/refuse" >"$FAKE_GH/refuse.new" || true
      mv "$FAKE_GH/refuse.new" "$FAKE_GH/refuse"
      echo "gh: API rate limit exceeded for installation ID 1. (HTTP 403)" >&2
      exit 1
      ;;
    esac
  done <"$FAKE_GH/refuse"
fi
if [ -f "$FAKE_GH/notfound" ]; then
  while read -r pat; do
    case "$*" in *"$pat"*)
      grep -vxF -- "$pat" "$FAKE_GH/notfound" >"$FAKE_GH/notfound.new" || true
      mv "$FAKE_GH/notfound.new" "$FAKE_GH/notfound"
      echo "release not found" >&2
      exit 1
      ;;
    esac
  done <"$FAKE_GH/notfound"
fi
case "$*" in
  *page=*) a="$*" p=${a##*page=}; cat "$FAKE_GH/page-${p%% *}.json" ;;
  *) cat "$FAKE_GH/answer" 2>/dev/null ;;
esac
`

// ghFake writes the fake gh to a new bin directory and the given files to
// a new data directory, and returns both.
func ghFake(t *testing.T, files map[string]string) (bin, data string) {
	t.Helper()
	bin, data = t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(fakeRateLimitedGh), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(data, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return bin, data
}

// runWithGh runs the command with the fake gh first on PATH, and returns
// its exit code, output and time.
func runWithGh(t *testing.T, bin, data string, env []string, name string, args ...string) (int, string, time.Duration) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Env = append(append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "FAKE_GH="+data), env...)
	start := time.Now()
	out, err := cmd.CombinedOutput()
	took := time.Since(start)
	code := 0
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatal(err)
		}
		code = ee.ExitCode()
	}
	return code, string(out), took
}

// durationsPages: 31 jobs of 5 minutes, on two pages of 30.
func durationsPages() map[string]string {
	var jobs []string
	for i := 0; i < 31; i++ {
		jobs = append(jobs, fmt.Sprintf(`{"name":"job %d","status":"completed","conclusion":"success","started_at":"2026-12-13T10:00:00Z","completed_at":"2026-12-13T10:05:00Z"}`, i))
	}
	return map[string]string{
		"page-1.json": `{"total_count":31,"jobs":[` + strings.Join(jobs[:30], ",") + `]}`,
		"page-2.json": `{"total_count":31,"jobs":[` + jobs[30] + `]}`,
	}
}

func durationsScript(t *testing.T) string {
	t.Helper()
	requireTools(t, "sh", "jq")
	s, err := filepath.Abs(filepath.Join("..", "..", "scripts", "ci-job-durations.sh"))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// The installation's limit is spent until 2 s from now: the second page's
// refusal is waited out until the reset rate_limit gives, that page alone
// is asked again, and the check runs and passes on all 31 jobs.
func TestCIJobDurationsWaitsOutTheRateLimit(t *testing.T) {
	script := durationsScript(t)
	files := durationsPages()
	files["reset-in"] = "2"
	files["refuse"] = "page=2\n"
	bin, data := ghFake(t, files)
	out := filepath.Join(data, "durations.tsv")
	code, output, took := runWithGh(t, bin, data, []string{"CI_JOB_DURATIONS_OUT=" + out, "CI_JOB_DURATIONS_SECONDS=60"},
		"sh", script, "cloudburrow/cloudburrow", "123", "2", "15")
	if code != 0 {
		t.Fatalf("exit %d, want 0:\n%s", code, output)
	}
	for _, want := range []string{
		"ci-job-durations.sh: page 2 of the jobs of run 123 (attempt 2): try 1 of 10 failed: exit status 1 (gh: API rate limit exceeded for installation ID 1. (HTTP 403))",
		"GitHub's rate limit (Retry-After none, X-RateLimit-Remaining 0, X-RateLimit-Reset ",
		"waiting ",
		"== the 31 completed jobs of run 123 (attempt 2)",
		"== every job took 15 minutes or less",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("output lacks %q:\n%s", want, output)
		}
	}
	if took < 2*time.Second {
		t.Errorf("took %s: the reset 2 s away was not waited for\n%s", took, output)
	}
	calls, _ := os.ReadFile(filepath.Join(data, "calls"))
	if n := strings.Count(string(calls), "&page=1"); n != 1 {
		t.Errorf("page 1 was asked %d times, want once (one listing, a failed page alone asked again):\n%s", n, calls)
	}
	if n := strings.Count(string(calls), "&page=2"); n != 2 {
		t.Errorf("page 2 was asked %d times, want twice:\n%s", n, calls)
	}
	if n := strings.Count(string(calls), "api rate_limit"); n != 1 {
		t.Errorf("rate_limit was asked %d times, want once:\n%s", n, calls)
	}
	if b, _ := os.ReadFile(out); strings.Count(string(b), "\n") != 31 {
		t.Errorf("CI_JOB_DURATIONS_OUT has %q, want the 31 jobs", b)
	}
}

// The limit outlasts the bound: the check fails at once, with an ::error
// saying it could not run, and passes nothing; with a secondary limit
// (no reset given) it waits GH_API_RATE_WAIT, doubling, until its bound.
func TestCIJobDurationsFailsWhenTheRateLimitOutlastsItsBound(t *testing.T) {
	script := durationsScript(t)
	for _, tc := range []struct {
		name    string
		resetIn string
		within  time.Duration
		want    string
	}{
		{"reset in an hour", "3600", 5 * time.Second, "then no time was left before its 30 s bound (the next try was due in 36"},
		{"secondary", "", 25 * time.Second, "no time was left before its 8 s bound"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := durationsPages()
			files["refuse"] = "always\n"
			if tc.resetIn != "" {
				files["reset-in"] = tc.resetIn
			}
			bin, data := ghFake(t, files)
			bound := "30"
			if tc.resetIn == "" {
				bound = "8"
			}
			out := filepath.Join(data, "durations.tsv")
			for _, args := range [][]string{{"cloudburrow/cloudburrow", "123", "2", "15"}, {"-t", "cloudburrow/cloudburrow", "123", "2"}} {
				code, output, took := runWithGh(t, bin, data,
					[]string{"CI_JOB_DURATIONS_OUT=" + out, "CI_JOB_DURATIONS_SECONDS=" + bound, "GH_API_RATE_WAIT=1"},
					"sh", append([]string{script}, args...)...)
				if code != 1 {
					t.Fatalf("%v: exit %d, want 1:\n%s", args, code, output)
				}
				for _, want := range []string{
					"::error title=ci-job-durations.sh::page 1 of the jobs of run 123 (attempt 2): the GitHub API call failed:",
					tc.want,
				} {
					if !strings.Contains(output, want) {
						t.Errorf("%v: output lacks %q:\n%s", args, want, output)
					}
				}
				final := "::error title=15-minute check not run::could not list the jobs of run 123 (attempt 2) within " + bound + " s"
				if args[0] == "-t" {
					// ci-job-trend.sh's read of an earlier run: it leaves the run out.
					final = "ci-job-durations.sh: could not list the jobs of run 123 (attempt 2) within " + bound + " s"
				}
				if !strings.Contains(output, final) {
					t.Errorf("%v: output lacks %q:\n%s", args, final, output)
				}
				if strings.Contains(output, "every job took") || strings.Contains(output, "completed jobs of run") || strings.Contains(output, "\njob ") {
					t.Errorf("%v: output reports jobs it never read:\n%s", args, output)
				}
				if _, err := os.Stat(out); err == nil {
					t.Errorf("%v: CI_JOB_DURATIONS_OUT was written", args)
				}
				if took > tc.within {
					t.Errorf("%v: took %s, past %s", args, took, tc.within)
				}
			}
		})
	}
}

// fetch-artifact.sh, the other gh-api.sh caller, on the installation's
// primary limit: a 403 with X-RateLimit-Remaining 0 and no Retry-After is
// tried again once X-RateLimit-Reset has passed.
func TestFetchArtifactWaitsForTheRateLimitReset(t *testing.T) {
	requireTools(t, "bash", "curl", "jq", "unzip", "sha256sum")
	f := fakeRunArtifacts(t)
	var mu sync.Mutex
	var until int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if until == 0 {
			until = time.Now().Unix() + 2
		}
		u := until
		mu.Unlock()
		if time.Now().Unix() < u {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(u, 10))
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"message":"API rate limit exceeded for installation ID 1."}`)
			return
		}
		f.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	err, out, took := runCIScript(t, "fetch-artifact.sh", []string{
		"GH_TOKEN=fake", "GITHUB_REPOSITORY=o/r", "GITHUB_RUN_ID=7", "GITHUB_API_URL=" + srv.URL, "FETCH_ARTIFACT_SECONDS=60",
	}, t.TempDir(), "test-binaries")
	if err != nil {
		t.Fatalf("fetch-artifact.sh: %v\n%s", err, out)
	}
	for _, want := range []string{"try 1 of 10 failed: HTTP error", "X-RateLimit-Remaining 0, X-RateLimit-Reset ", "test-binaries: 0 MB in"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if took < time.Second {
		t.Errorf("took %s: the reset was not waited for\n%s", took, out)
	}
}

// bounded.sh, which the workflows' gh calls go through (release view and
// download, the main-broken and workflow-red issues): a gh refused by the
// rate limit is no answer, with -q too. It is tried again once the reset
// rate_limit gives has passed; one that would wait past
// BOUNDED_RATE_SECONDS gives up at once with an ::error.
func TestBoundedWaitsOutTheRateLimit(t *testing.T) {
	requireTools(t, "bash", "jq")
	bin, data := ghFake(t, map[string]string{"reset-in": "2", "refuse": "release view\n", "answer": "v0.16.0\n"})
	err, out, took := runCIScript(t, "bounded.sh", []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "FAKE_GH=" + data},
		"-q", "-m", "20", "the latest release", "--", "gh", "release", "view", "--json", "tagName")
	if err != nil {
		t.Fatalf("bounded.sh: %v\n%s", err, out)
	}
	for _, want := range []string{
		"bounded.sh: the latest release: try 1 of 10 failed: exit status 1, GitHub's rate limit (Retry-After none, X-RateLimit-Remaining 0",
		"waiting ", "v0.16.0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if took < 2*time.Second {
		t.Errorf("took %s: the reset 2 s away was not waited for\n%s", took, out)
	}

	bin, data = ghFake(t, map[string]string{"reset-in": "3600", "refuse": "always\n"})
	err, out, took = runCIScript(t, "bounded.sh", []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "FAKE_GH=" + data, "BOUNDED_RATE_SECONDS=60"},
		"-q", "-m", "20", "the latest release", "--", "gh", "release", "view")
	if err == nil {
		t.Fatalf("bounded.sh passed with every call refused:\n%s", out)
	}
	want := "::error title=network call failed::the latest release: exit status 1, GitHub's rate limit (Retry-After none, X-RateLimit-Remaining 0, X-RateLimit-Reset "
	if !strings.Contains(out, want) || !strings.Contains(out, "then no time was left before its 60 s for GitHub's rate limit (BOUNDED_RATE_SECONDS) (the next try was due in 36") {
		t.Errorf("output lacks the ::error naming the rate limit and the bound:\n%s", out)
	}
	if took > 10*time.Second {
		t.Errorf("took %s: a wait past the bound was begun\n%s", took, out)
	}
}

// gh-api.sh under sh alone (dash where there is one): the sh scripts
// source it, so it must hold no bash.
func TestGhAPIIsPOSIX(t *testing.T) {
	requireTools(t, "jq")
	shell := "sh"
	if _, err := exec.LookPath("dash"); err == nil {
		shell = "dash"
	}
	lib, err := filepath.Abs(filepath.Join("..", "..", ".github", "scripts", "gh-api.sh"))
	if err != nil {
		t.Fatal(err)
	}
	bin, data := ghFake(t, map[string]string{"reset-in": "1", "refuse": "issue list\n", "answer": "[]\n"})
	code, out, _ := runWithGh(t, bin, data, nil, shell, "-c", `set -eu; . "$1"; gh_api_init t 30; gh_api_gh "the issues" issue list`, "t", lib)
	if code != 0 || !strings.Contains(out, "t: the issues: try 1 of 10 failed") || !strings.HasSuffix(out, "[]\n") {
		t.Errorf("%s: exit %d:\n%s", shell, code, out)
	}
}
