package install

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The scheduled release (#1898): scheduled-release.yml decides with
// scripts/scheduled-release.sh, pushes an annotated tag whose message holds
// generated notes, and calls release.yml with it. A release needs the
// commit's own push run of ci.yml on main to have passed in full
// (scripts/require-ci-green.sh --main-push), never only a pull request's
// ci-green.

// releaseOnly is the condition of every release.yml job that publishes: a
// pushed tag, or the tag the scheduled release passes.
const releaseOnly = "startsWith(github.ref, 'refs/tags/v') || startsWith(inputs.release_tag, 'v')"

func readWorkflow(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// uncommented drops comment lines, so only what runs is checked.
func uncommented(s string) string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// TestReleaseIsCallableWithATag: release.yml still runs on a pushed tag, and
// can be called with one. Called, GITHUB_REF and GITHUB_SHA are the caller's
// (main's head when the schedule fired), so no job may read them: the tag is
// RELEASE_TAG and every checkout checks out RELEASE_REF.
func TestReleaseIsCallableWithATag(t *testing.T) {
	raw := readWorkflow(t, "release.yml")
	code := uncommented(raw)
	for _, want := range []string{
		"  push:\n    tags: [\"v*\"]\n",
		"  workflow_call:\n    inputs:\n      release_tag:\n",
		"  RELEASE_TAG: ${{ inputs.release_tag || (startsWith(github.ref, 'refs/tags/v') && github.ref_name) || '' }}\n",
		"  RELEASE_REF: ${{ inputs.release_tag && format('refs/tags/{0}', inputs.release_tag) || '' }}\n",
	} {
		if !strings.Contains(code, want) {
			t.Errorf("release.yml lacks %q", want)
		}
	}
	for _, banned := range []string{"GITHUB_SHA", "GITHUB_REF_NAME", "GITHUB_REF_TYPE", "github.sha"} {
		if strings.Contains(code, banned) {
			t.Errorf("release.yml reads %s, which is the caller's when the scheduled release calls it", banned)
		}
	}
	checkout := regexp.MustCompile(`(?m)^      - uses: actions/checkout@[0-9a-f]{40} # .*\n        with:\n          ref: \$\{\{ env\.RELEASE_REF \}\}\n`)
	if all, ok := strings.Count(code, "actions/checkout@"), len(checkout.FindAllString(code, -1)); all == 0 || all != ok {
		t.Errorf("%d of release.yml's %d checkouts check out ${{ env.RELEASE_REF }}", ok, all)
	}
	jobs := releaseJobs(t)
	for _, name := range []string{"runtime-image", "publish", "smoke", "action-selftest", "promote", "tap"} {
		if !strings.Contains(job(t, jobs, name), "    if: "+releaseOnly+"\n") {
			t.Errorf("%s does not run exactly for a pushed or a passed tag (%s)", name, releaseOnly)
		}
	}
	if !strings.Contains(job(t, jobs, "action-selftest"), "      ref: ${{ inputs.release_tag && format('refs/tags/{0}', inputs.release_tag) || '' }}\n") {
		t.Error("action-selftest is not given the tag's ref, so a called release would test the action at main's head")
	}
}

// TestScheduledReleaseWorkflow: the schedule, a manual dispatch that is a
// dry run unless told otherwise, one job that writes (the tag), and the real
// release through release.yml.
func TestScheduledReleaseWorkflow(t *testing.T) {
	code := uncommented(readWorkflow(t, "scheduled-release.yml"))
	for _, want := range []string{
		"  schedule:\n    - cron: ",
		"      dry_run:\n", "        type: boolean\n        required: false\n        default: true\n",
		"  group: scheduled-release\n  cancel-in-progress: false\n",
		"run: sh scripts/scheduled-release.sh ",
	} {
		if !strings.Contains(code, want) {
			t.Errorf("scheduled-release.yml lacks %q", want)
		}
	}
	jobs := workflowJobs(t, filepath.Join("..", "..", ".github", "workflows", "scheduled-release.yml"))
	for name, j := range jobs {
		if strings.Contains(j, "contents: write") && name != "tag" && name != "release" {
			t.Errorf("job %s asks for contents: write; only tag and the called release write", name)
		}
	}
	plan := job(t, jobs, "plan")
	if strings.Contains(plan, ": write") {
		t.Error("plan asks for write access")
	}
	tag := job(t, jobs, "tag")
	if strings.Contains(tag, "actions/checkout") {
		t.Error("tag checks out the source tree; it must run nothing from it")
	}
	if !strings.Contains(tag, "!(github.event_name == 'workflow_dispatch' && inputs.dry_run)") {
		t.Error("tag does not skip a dry run")
	}
	rel := job(t, jobs, "release")
	for _, want := range []string{
		"    needs: [plan, promise, upgrade, tag]\n",
		"    uses: ./.github/workflows/release.yml\n",
		"      release_tag: ${{ needs.plan.outputs.tag }}\n",
		"    secrets: inherit\n",
		"      id-token: write\n", "      attestations: write\n", "      packages: write\n",
	} {
		if !strings.Contains(rel, want) {
			t.Errorf("release job lacks %q", want)
		}
	}
}

// fakeGHMain answers the API calls of --main-push and scheduled-release.sh
// from files in its directory: main.json for main's successful push runs,
// push-<sha>.json for one commit's push runs, jobs-<id>.json for a run's
// jobs, release-runs.json and scheduled-runs.json for release.yml's and
// scheduled-release.yml's runs, and empty.json for anything it has no file
// for. A tag's release is published unless unreleased-<tag> exists (gh's
// 404) or release-error-<tag> does (another failure). `gh release list`
// prints the file releases (tag names, one a line), if any.
const fakeGHMain = `#!/bin/sh
dir="$(dirname "$0")"
echo "$*" >> "$dir/calls"
if [ "$1" = release ] && [ "$2" = list ]; then
	[ ! -f "$dir/releases" ] || cat "$dir/releases"
	exit 0
fi
path=""; expr=""
while [ $# -gt 0 ]; do
	case "$1" in
	--jq) expr="$2"; shift 2 ;;
	--paginate|api) shift ;;
	*) path="$1"; shift ;;
	esac
done
case "$path" in
*/actions/workflows/ci.yml/runs\?head_sha=*) sha="${path#*head_sha=}"; f="$dir/push-${sha%%&*}.json" ;;
*/actions/workflows/ci.yml/runs\?*) f="$dir/main.json" ;;
*/actions/workflows/release.yml/runs\?*) f="$dir/release-runs.json" ;;
*/actions/workflows/scheduled-release.yml/runs\?*) f="$dir/scheduled-runs.json" ;;
*/actions/runs/*/jobs\?*) id="${path#*/actions/runs/}"; f="$dir/jobs-${id%%/*}.json" ;;
*/releases/tags/*)
	tag="${path##*/}"
	[ ! -f "$dir/unreleased-$tag" ] || { echo "gh: Not Found (HTTP 404)" >&2; exit 1; }
	[ ! -f "$dir/release-error-$tag" ] || { echo "gh: Bad credentials (HTTP 401)" >&2; exit 1; }
	echo "$tag"; exit 0 ;;
*) echo "fake gh: unexpected path $path" >&2; exit 2 ;;
esac
[ -f "$f" ] || f="$dir/empty.json"
jq -r "$expr" < "$f"
`

// fakeOSVMirror stands in for tools/osvmirror (OSVMIRROR) in
// scripts/osv-mirror.sh check: it logs its arguments to osvmirror-calls and
// copies the pins it was given to pins-checked; with a file osv-missing it
// answers as the tool does when pins are served by none (its content on a
// last "missing:" line, exit 1), with osv-broken it fails naming none, and
// otherwise every pin is served.
const fakeOSVMirror = `#!/bin/sh
dir="$(dirname "$0")"
echo "$*" >> "$dir/osvmirror-calls"
while [ $# -gt 0 ]; do
	case "$1" in
	-pins) cp "$2" "$dir/pins-checked"; shift 2 ;;
	*) shift ;;
	esac
done
if [ -f "$dir/osv-broken" ]; then
	echo "osvmirror: something broke" >&2
	exit 3
fi
if [ -f "$dir/osv-missing" ]; then
	echo "Debian generation 1797109413407479: NOT SERVED (osv-db-Debian-fa23ca39632300ed.zip, 91961741 bytes): 404 Not Found"
	echo "missing: $(cat "$dir/osv-missing")"
	exit 1
fi
echo "all 6 mirrored OSV pins are served"
`

// ciJobs is a main push run's jobs, all passed unless overridden by name.
func ciJobs(override map[string]string) string {
	names := []string{
		"detect changes", "build the BigQuery emulator", "check (ubuntu-latest, go 1.27)",
		"integration (cluster)", "official SDK compatibility (storage)",
		"official SDK compatibility (sql)", "every compat test ran in a shard",
		"report main recovered", "report main failure", "ci-green",
	}
	type j struct {
		Name       string  `json:"name"`
		Conclusion *string `json:"conclusion"`
	}
	var js []j
	for _, n := range names {
		c := "success"
		if n == "report main failure" {
			c = "skipped"
		}
		if o, ok := override[n]; ok {
			c = o
		}
		cc := c
		js = append(js, j{n, &cc})
	}
	b, _ := json.Marshal(map[string]any{"jobs": js})
	return string(b)
}

// pushRun is one ci.yml run of a push to main.
func pushRun(id int, sha, status, conclusion string) map[string]any {
	r := map[string]any{
		"id": id, "head_sha": sha, "status": status, "event": "push", "head_branch": "main",
		"path": ".github/workflows/ci.yml", "html_url": fmt.Sprintf("https://github.com/o/r/actions/runs/%d", id),
	}
	if conclusion != "" {
		r["conclusion"] = conclusion
	}
	return r
}

func runsJSON(runs ...map[string]any) string {
	if runs == nil {
		runs = []map[string]any{}
	}
	b, _ := json.Marshal(map[string]any{"workflow_runs": runs})
	return string(b)
}

// fakeAPI writes the fake gh and its answers into a new directory.
func fakeAPI(t *testing.T, files map[string]string) string {
	t.Helper()
	for _, tool := range []string{"sh", "jq", "git"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found", tool)
		}
	}
	dir := t.TempDir()
	files["gh"] = fakeGHMain
	files["osvmirror"] = fakeOSVMirror
	files["empty.json"] = `{"workflow_runs":[],"jobs":[]}`
	for name, content := range files {
		mode := os.FileMode(0o644)
		if name == "gh" || name == "osvmirror" {
			mode = 0o755
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func runMainGate(t *testing.T, files map[string]string) (string, error) {
	t.Helper()
	dir := fakeAPI(t, files)
	cmd := exec.Command("sh", filepath.Join("..", "..", "scripts", "require-ci-green.sh"), "--main-push", gateSHA)
	cmd.Env = []string{
		"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"GITHUB_REPOSITORY=o/r", "CI_GREEN_INTERVAL=1", "CI_GREEN_TIMEOUT=2",
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestMainPushGatePassesOnAFullMainRun(t *testing.T) {
	out, err := runMainGate(t, map[string]string{
		"push-" + gateSHA + ".json": runsJSON(pushRun(7, gateSHA, "completed", "cancelled"), pushRun(8, gateSHA, "completed", "success")),
		"jobs-8.json":               ciJobs(nil),
	})
	if err != nil || !strings.Contains(out, "actions/runs/8") {
		t.Fatalf("the gate refused a commit whose main push run passed in full: %v\n%s", err, out)
	}
}

// A pull request's ci-green does not count, and a push run cancelled by the
// next push, or one whose compat shards were skipped, proves nothing.
func TestMainPushGateRefuses(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"no push run (only a PR's ci-green)": {},
		"push run cancelled": {
			"push-" + gateSHA + ".json": runsJSON(pushRun(7, gateSHA, "completed", "cancelled")),
		},
		"compat shards skipped": {
			"push-" + gateSHA + ".json": runsJSON(pushRun(8, gateSHA, "completed", "success")),
			"jobs-8.json": ciJobs(map[string]string{
				"official SDK compatibility (storage)": "skipped", "official SDK compatibility (sql)": "skipped",
				"every compat test ran in a shard": "skipped",
			}),
		},
		"a job failed in a run marked success": {
			"push-" + gateSHA + ".json": runsJSON(pushRun(8, gateSHA, "completed", "success")),
			"jobs-8.json":               ciJobs(map[string]string{"check (ubuntu-latest, go 1.27)": "failure"}),
		},
		"still running at the timeout": {
			"push-" + gateSHA + ".json": runsJSON(pushRun(8, gateSHA, "in_progress", "")),
		},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runMainGate(t, files)
			if err == nil {
				t.Fatalf("the gate passed:\n%s", out)
			}
			if !strings.Contains(out, "::error::") || !strings.Contains(out, gateSHA) {
				t.Errorf("the error does not name the SHA:\n%s", out)
			}
		})
	}
}

// A small repository shaped like main: v0.3.0, then landing 1 (a feat/ and
// a fix/ branch, and a feat/ branch merged with git's own "Merge branch"
// message), then landing 2 (a fix/ branch only), then pull requests that fix
// CI or a flaky test, one for users, and a squashed commit whose subject
// carries two pull request references. feat/11-thing and fix/21-other add
// CHANGELOG.md entries under Unreleased.
type schedRepo struct {
	dir                  string
	t0                   int64
	base, landing1, head string
}

// schedPins stands for internal/osvscan/pins.go at v0.3.0.
const schedPins = "package osvscan // v0.3.0's pins\n"

const schedChangelog = "# Changelog\n\n## [Unreleased]\n\n## [0.3.0] - 2026-11-18\n\n- old\n\n[Unreleased]: https://example.com\n"

func gitIn(t *testing.T, dir string, env []string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1"), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newSchedRepo(t *testing.T) schedRepo {
	t.Helper()
	r := schedRepo{dir: t.TempDir(), t0: 1795000000}
	g := func(args ...string) string { return gitIn(t, r.dir, nil, args...) }
	write := func(file, body string) {
		if err := os.WriteFile(filepath.Join(r.dir, file), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		g("add", file)
	}
	commit := func(file string) {
		write(file, file)
		g("commit", "-q", "-m", "add "+file)
	}
	// The CHANGELOG.md each branch leaves, when it adds an entry.
	entries := map[string]string{
		"feat/11-thing": strings.Replace(schedChangelog, "## [Unreleased]\n\n",
			"## [Unreleased]\n\n### Added\n\n- The thing, for users, across two\n  wrapped lines and a third (#11).\n\n", 1),
		"fix/21-other": strings.Replace(schedChangelog, "## [Unreleased]\n\n",
			"## [Unreleased]\n\n### Added\n\n- The thing, for users, across two\n  wrapped lines and a third (#11).\n\n### Fixed\n\n- The other bug,\n  wrapped too (#21).\n\n", 1),
	}
	g("init", "-q", "-b", "main")
	write("CHANGELOG.md", schedChangelog)
	if err := os.MkdirAll(filepath.Join(r.dir, "internal", "osvscan"), 0o755); err != nil {
		t.Fatal(err)
	}
	write("internal/osvscan/pins.go", schedPins)
	commit("base")
	r.base = g("rev-parse", "HEAD")
	gitIn(t, r.dir, []string{"GIT_COMMITTER_DATE=@" + strconv.FormatInt(r.t0, 10) + " +0000"}, "tag", "-a", "v0.3.0", "-m", "v0.3.0")
	landing := func(n int, branches ...string) string {
		for _, b := range branches {
			g("checkout", "-q", "-b", b, "main")
			if e, ok := entries[b]; ok {
				write("CHANGELOG.md", e)
			}
			commit(strings.ReplaceAll(b, "/", "-"))
		}
		g("checkout", "-q", "-b", fmt.Sprintf("land/%d", n), "main")
		for i, b := range branches {
			if strings.HasSuffix(b, "-lb-a") {
				g("merge", "-q", "--no-ff", "--no-edit", b)
				continue
			}
			g("merge", "-q", "--no-ff", b, "-m", fmt.Sprintf("Merge %s (#%d%d: change %s) into Landing %d", b, n, i, b, n))
		}
		g("checkout", "-q", "main")
		g("merge", "-q", "--no-ff", fmt.Sprintf("land/%d", n),
			"-m", fmt.Sprintf("Merge pull request #%d from o/land/%d", 100+n, n), "-m", fmt.Sprintf("Landing %d: things", n))
		return g("rev-parse", "HEAD")
	}
	pr := func(n int, branch, title string) {
		g("checkout", "-q", "-b", branch, "main")
		commit(strings.ReplaceAll(branch, "/", "-"))
		g("checkout", "-q", "main")
		g("merge", "-q", "--no-ff", branch, "-m", fmt.Sprintf("Merge pull request #%d from o/%s", n, branch), "-m", title)
	}
	r.landing1 = landing(1, "feat/11-thing", "fix/12-bug", "feat/13-lb-a")
	landing(2, "fix/21-other")
	pr(200, "fix/main-ci-after-2", "Fix main CI after Landing 2 (round 3)")
	pr(201, "fix/flaky-x", "Fix flaky TestX and TestY")
	pr(202, "fix/ci-shards", "CI: account for the compat tests that run in no shard")
	pr(203, "fix/two-tests", "Fix two tests main run 45512599402 failed on")
	pr(204, "docs/logo", "README: a new logo")
	write("README", "readme")
	g("commit", "-q", "-m", "docs: refresh README branding (#2202) (#2203)")
	r.head = g("rev-parse", "HEAD")
	return r
}

// plan runs scripts/scheduled-release.sh in the repository, hours after
// v0.3.0, against the fake API and OSV pin check, and returns its outputs
// and the notes.
func (r schedRepo) plan(t *testing.T, hours int, files map[string]string, env ...string) (map[string]string, string) {
	t.Helper()
	got, notes, _ := r.planIn(t, fakeAPI(t, files), hours, env...)
	return got, notes
}

// planIn is plan with the fake API's directory given, and the script's
// output returned too.
func (r schedRepo) planIn(t *testing.T, api string, hours int, env ...string) (map[string]string, string, string) {
	t.Helper()
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "scheduled-release.sh"))
	if err != nil {
		t.Fatal(err)
	}
	notes := filepath.Join(t.TempDir(), "notes.md")
	output := filepath.Join(t.TempDir(), "output")
	cmd := exec.Command("sh", script, notes)
	cmd.Dir = r.dir
	cmd.Env = append([]string{
		"PATH=" + api + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + t.TempDir(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GITHUB_REPOSITORY=o/r", "MAIN_REF=main", "GITHUB_OUTPUT=" + output,
		"NOW=" + strconv.FormatInt(r.t0+int64(hours)*3600, 10),
		"OSVMIRROR=" + filepath.Join(api, "osvmirror"),
	}, env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("scheduled-release.sh: %v\n%s", err, out)
	}
	got := map[string]string{}
	b, _ := os.ReadFile(output)
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			got[k] = v
		}
	}
	n, _ := os.ReadFile(notes)
	return got, string(n), string(out)
}

// green makes these commits' push runs pass in full, newest first.
func green(shas ...string) map[string]string {
	files := map[string]string{}
	var main []map[string]any
	for i, sha := range shas {
		id := 100 + i
		main = append(main, pushRun(id, sha, "completed", "success"))
		files["push-"+sha+".json"] = runsJSON(pushRun(id, sha, "completed", "success"))
		files[fmt.Sprintf("jobs-%d.json", id)] = ciJobs(nil)
	}
	files["main.json"] = runsJSON(main...)
	return files
}

func TestScheduledReleaseReleasesMainsHeadAfter24Hours(t *testing.T) {
	r := newSchedRepo(t)
	got, notes := r.plan(t, 30, green(r.head, r.landing1))
	if got["release"] != "true" || got["sha"] != r.head || got["tag"] != "v0.4.0" || got["bump"] != "minor" {
		t.Fatalf("want v0.4.0 (a feat/ branch landed) at main's head, got %v", got)
	}
	if first, _, _ := strings.Cut(notes, "\n"); first != "<!-- cloudburrow-release-notes: generated -->" {
		t.Errorf("the notes do not start with the marker release-notes.sh looks for:\n%s", notes)
	}
	short := gitIn(t, r.dir, nil, "rev-parse", "--short", r.head)
	want := "<!-- cloudburrow-release-notes: generated -->\n" +
		"Built from [`" + short + "`](https://github.com/o/r/commit/" + r.head + ") on main after its full CI run passed, " +
		"compatibility shards included. Changes since [v0.3.0](https://github.com/o/r/releases/tag/v0.3.0): " +
		"[full diff](https://github.com/o/r/compare/v0.3.0...v0.4.0). Only a row marked Verified in " +
		"[docs/compatibility.md](docs/compatibility.md) is a support claim. Upgrading: state from the two releases " +
		"before this one comes up on it, and downgrading is not supported ([docs/install.md](docs/install.md#upgrading)).\n\n" +
		"### Added\n\n- The thing, for users, across two wrapped lines and a third (#11).\n\n" +
		"### Fixed\n\n- The other bug, wrapped too (#21).\n"
	if notes != want {
		t.Errorf("got:\n%s\nwant:\n%s", notes, want)
	}
}

// TestScheduledReleaseNotesUnwrapped: CHANGELOG.md is wrapped at about 100
// columns and a GitHub release body shows every newline as a line break, so
// v0.8.0's notes broke mid-sentence. Every paragraph and list item is one
// line; only blank lines, headings and code fences separate them. And no
// Pull requests section: for v0.8.0 it named only the two last-minute fixes
// and left out the landings that carried the work.
func TestScheduledReleaseNotesUnwrapped(t *testing.T) {
	r := newSchedRepo(t)
	_, notes := r.plan(t, 30, green(r.head))
	if notes == "" {
		t.Fatal("no notes")
	}
	for _, banned := range []string{"Pull requests", "<details>", "</details>", "<summary>"} {
		if strings.Contains(notes, banned) {
			t.Errorf("the notes hold %q:\n%s", banned, notes)
		}
	}
	lines := strings.Split(strings.TrimSuffix(notes, "\n"), "\n")
	fence := false
	for i, line := range lines {
		if strings.HasPrefix(line, "```") {
			fence = !fence
			continue
		}
		if fence || i == 0 {
			continue
		}
		prev := lines[i-1]
		if line == "" || prev == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(prev, "#") ||
			strings.HasPrefix(prev, "```") || strings.HasPrefix(prev, "<!--") {
			continue
		}
		if !strings.HasPrefix(line, "- ") {
			t.Errorf("line %d continues the paragraph or list item before it (a line break inside it): %q after %q", i+1, line, prev)
		}
	}
	if fence {
		t.Error("a code fence is left open")
	}
}

// unwrap runs scripts/unwrap-markdown.sh on s.
func unwrap(t *testing.T, s string) string {
	t.Helper()
	cmd := exec.Command("sh", filepath.Join("..", "..", "scripts", "unwrap-markdown.sh"))
	cmd.Stdin = strings.NewReader(s)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("unwrap-markdown.sh: %v\n%s", err, out)
	}
	return string(out)
}

// TestUnwrapMarkdown: what joins and what is left alone, and that a second
// pass changes nothing.
func TestUnwrapMarkdown(t *testing.T) {
	in := "## [1.0.0]\n\n### Added\n\n" +
		"- One item\n  wrapped twice\n  here (#1).\n- Two (#2).\n  - Nested\n    item.\n" +
		"1. Numbered\n   item.\n\n" +
		"A paragraph\nover two lines.\n\n" +
		"```sh\nkeep\n  this\n```\n\n" +
		"<details>\n| a | b |\n> quoted\n> twice\n"
	want := "## [1.0.0]\n\n### Added\n\n" +
		"- One item wrapped twice here (#1).\n- Two (#2).\n  - Nested item.\n" +
		"1. Numbered item.\n\n" +
		"A paragraph over two lines.\n\n" +
		"```sh\nkeep\n  this\n```\n\n" +
		"<details>\n| a | b |\n> quoted\n> twice\n"
	got := unwrap(t, in)
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if again := unwrap(t, got); again != got {
		t.Errorf("a second pass changed the text:\n%s", again)
	}
}

// TestReleaseTemplateUnwrapped: the prose release.yml adds after the notes
// is one echo per paragraph, and the notes themselves go through
// unwrap-markdown.sh (a hand-written ## [X.Y.Z] section is wrapped too).
func TestReleaseTemplateUnwrapped(t *testing.T) {
	publish := job(t, releaseJobs(t), "publish")
	for _, want := range []string{
		"sh scripts/unwrap-markdown.sh < section.md > section.unwrapped.md\n",
		"cat section.unwrapped.md\n",
		"docs/status.md) before installing — it is explicit about what does not.\"\n",
		"`dependencies.json\\`, included in every archive.\"\n",
		"index digest \\`${LOCAL_AI_DIGEST}\\`. This release's CLI defaults \\`--local-ai-image\\` to exactly that digest",
		"is created) are unmodified copies of OSV-Scanner and of the OSV database snapshots this release pins, which ",
		"echo \"${gatekeeper} See [Gatekeeper](",
	} {
		if !strings.Contains(publish, want) {
			t.Errorf("release.yml's publish job lacks %q", want)
		}
	}
	// Every echo of prose in the notes ends a sentence, a heading or a code line.
	notes := publish[strings.Index(publish, "echo \"## CloudBurrow ${VERSION}\""):strings.Index(publish, "} > notes.md")]
	echo := regexp.MustCompile(`(?m)^\s*(?:echo|[a-z]+=)\s*"(.*)"\s*$`)
	for _, m := range echo.FindAllStringSubmatch(notes, -1) {
		text := m[1]
		if text == "" || strings.HasPrefix(text, "#") || strings.HasPrefix(text, "brew ") || strings.HasPrefix(text, "curl ") ||
			strings.HasPrefix(text, "gh ") || strings.HasPrefix(text, "sha256sum ") {
			continue
		}
		if !strings.HasSuffix(text, ".") {
			t.Errorf("release.yml's notes wrap a paragraph: %q does not end it", text)
		}
	}
	if strings.Contains(notes, "Pull requests") {
		t.Error("release.yml's notes add a Pull requests section")
	}
}

// TestScheduledReleaseNotesNameNoBranches: v0.7.0's Added listed
// `feat/2160-lb-4-e` and the like, from "Merge branch '...'" subjects.
// No branch name, landing or CI fix reaches the notes, and no pull request
// reference is doubled.
func TestScheduledReleaseNotesNameNoBranches(t *testing.T) {
	r := newSchedRepo(t)
	_, notes := r.plan(t, 30, green(r.head))
	for _, banned := range []string{
		"feat/", "fix/", "Merge", "Landing", "round 3", "flaky", "CI: ", "main run", "(#2202)",
		"#10", "#11:", "#12", "#13", "change ",
	} {
		if strings.Contains(notes, banned) {
			t.Errorf("the notes hold %q:\n%s", banned, notes)
		}
	}
}

// TestScheduledReleaseBlockedByAnEmptyUnreleased: with no CHANGELOG.md entry
// added since the last tag there is no release and no notes file, and the
// reason, which the dry run's summary shows and scheduled-release.yml fails
// on, says "CHANGELOG Unreleased is empty". A ## [X.Y.Z] section written for
// the version instead is enough.
func TestScheduledReleaseBlockedByAnEmptyUnreleased(t *testing.T) {
	r := newSchedRepo(t)
	// v0.4.0 at main's head: no entry since. A later commit adds none.
	gitIn(t, r.dir, []string{"GIT_COMMITTER_DATE=@" + strconv.FormatInt(r.t0, 10) + " +0000"}, "tag", "-a", "v0.4.0", "-m", "v0.4.0", r.head)
	if err := os.WriteFile(filepath.Join(r.dir, "later"), []byte("later"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, r.dir, nil, "add", "later")
	gitIn(t, r.dir, nil, "commit", "-q", "-m", "add later")
	head := gitIn(t, r.dir, nil, "rev-parse", "HEAD")
	got, notes := r.plan(t, 50, green(head))
	if got["release"] != "false" || got["blocked"] != "true" || got["tag"] != "v0.4.1" {
		t.Errorf("an empty Unreleased was not blocked: %v", got)
	}
	if !strings.HasPrefix(got["reason"], "CHANGELOG Unreleased is empty") {
		t.Errorf("the reason does not say the Unreleased section is empty: %q", got["reason"])
	}
	if notes != "" {
		t.Errorf("notes were written for a blocked release:\n%s", notes)
	}

	// A ## [0.4.1] section written for the version is used instead.
	cl := strings.Replace(schedChangelog, "## [0.3.0]", "## [0.4.1] - 2026-11-26\n\n### Fixed\n\n- Written by hand (#400).\n\n## [0.3.0]", 1)
	if err := os.WriteFile(filepath.Join(r.dir, "CHANGELOG.md"), []byte(cl), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, r.dir, nil, "commit", "-q", "-am", "changelog for 0.4.1")
	head = gitIn(t, r.dir, nil, "rev-parse", "HEAD")
	got, notes = r.plan(t, 50, green(head))
	if got["release"] != "true" || got["blocked"] == "true" || !strings.Contains(notes, "\n### Fixed\n\n- Written by hand (#400).\n") {
		t.Errorf("the version's own section did not make the notes: %v\n%s", got, notes)
	}
}

// TestScheduledReleaseWorkflowFailsWhenBlocked: the plan job shows a
// blocked release in the summary, dry run or not, and then fails, so the
// tag job (which needs release == 'true') never runs.
func TestScheduledReleaseWorkflowFailsWhenBlocked(t *testing.T) {
	plan := job(t, workflowJobs(t, filepath.Join("..", "..", ".github", "workflows", "scheduled-release.yml")), "plan")
	for _, want := range []string{
		"          BLOCKED: ${{ steps.plan.outputs.blocked }}\n",
		"            if [ \"${BLOCKED}\" = true ]; then\n              echo \"**Blocked**: ",
		"          if [ \"${BLOCKED}\" = true ]; then\n            echo \"::error::${REASON}\"\n            exit 1\n          fi\n",
	} {
		if !strings.Contains(plan, want) {
			t.Errorf("scheduled-release.yml's plan job lacks %q", want)
		}
	}
	if strings.Index(plan, "exit 1\n") < strings.Index(plan, "GITHUB_STEP_SUMMARY") {
		t.Error("the plan job fails before it writes the summary, so a dry run would not show why")
	}
}

func TestScheduledReleaseTiming(t *testing.T) {
	r := newSchedRepo(t)
	// Main's head has no full run (a PR's ci-green only); landing 1 has one.
	onlyLanding1 := green(r.landing1)
	for _, c := range []struct {
		name    string
		hours   int
		files   map[string]string
		env     []string
		release bool
		sha     string
	}{
		{"under 24 hours", 10, green(r.head), nil, false, ""},
		{"under 24 hours, forced", 10, green(r.head), []string{"FORCE=true"}, true, r.head},
		{"24 to 48 hours, head not green yet", 30, onlyLanding1, nil, false, ""},
		{"48 hours, newest green commit", 50, onlyLanding1, nil, true, r.landing1},
		{"nothing green", 50, map[string]string{"main.json": runsJSON()}, nil, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, _ := r.plan(t, c.hours, c.files, c.env...)
			if (got["release"] == "true") != c.release || (c.release && got["sha"] != c.sha) {
				t.Errorf("got %v, want release=%v sha=%s", got, c.release, c.sha)
			}
		})
	}
}

func TestScheduledReleaseVersions(t *testing.T) {
	r := newSchedRepo(t)
	if got, _ := r.plan(t, 50, green(r.head), "VERSION=v1.0.0"); got["tag"] != "v1.0.0" {
		t.Errorf("VERSION=v1.0.0: got %v", got)
	}
	// Only a fix/ branch since v0.4.0: a patch.
	gitIn(t, r.dir, []string{"GIT_COMMITTER_DATE=@" + strconv.FormatInt(r.t0, 10) + " +0000"}, "tag", "-a", "v0.4.0", "-m", "v0.4.0", r.landing1)
	if got, _ := r.plan(t, 50, green(r.head)); got["tag"] != "v0.4.1" || got["bump"] != "patch" {
		t.Errorf("fix only since v0.4.0: got %v, want v0.4.1", got)
	}
	// Already released.
	gitIn(t, r.dir, nil, "tag", "-a", "v0.4.1", "-m", "v0.4.1", r.head)
	if got, _ := r.plan(t, 50, green(r.head)); got["release"] != "false" {
		t.Errorf("an already tagged commit was released again: %v", got)
	}
}

// release-notes.sh takes a scheduled release's notes from its annotated tag
// when CHANGELOG.md has no section, verbatim, and only when the message
// carries the marker; a CHANGELOG.md section still wins.
func TestReleaseNotesFromAGeneratedTag(t *testing.T) {
	r := newSchedRepo(t)
	msg := filepath.Join(t.TempDir(), "msg")
	body := "CloudBurrow v0.4.0\n\n<!-- cloudburrow-release-notes: generated -->\nBuilt from main.\n\n### Added\n\n- a thing, see [docs](docs/x.md)\n"
	if err := os.WriteFile(msg, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	// The API stores the message verbatim; git tag needs --cleanup=verbatim
	// to keep the "#" of a heading.
	gitIn(t, r.dir, nil, "tag", "-a", "--cleanup=verbatim", "-F", msg, "v0.4.0", r.head)
	gitIn(t, r.dir, nil, "tag", "-a", "-m", "v0.4.1", "v0.4.1", r.head)
	script, _ := filepath.Abs(filepath.Join("..", "..", "scripts", "release-notes.sh"))
	run := func(tag string) (string, error) {
		cmd := exec.Command("sh", script, tag)
		cmd.Dir = r.dir
		cmd.Env = append(os.Environ(), "RELEASE_NOTES_LINK_BASE=https://github.com/o/r/blob/"+tag)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	out, err := run("v0.4.0")
	if err != nil {
		t.Fatalf("release-notes.sh v0.4.0: %v\n%s", err, out)
	}
	if want := "Built from main.\n\n### Added\n\n- a thing, see [docs](https://github.com/o/r/blob/v0.4.0/docs/x.md)\n"; out != want {
		t.Errorf("got:\n%s\nwant:\n%s", out, want)
	}
	if out, err := run("v0.4.1"); err == nil {
		t.Errorf("a tag without the marker gave notes:\n%s", out)
	}
	if out, err := run("v0.3.0"); err != nil || out != "- old\n" {
		t.Errorf("the CHANGELOG.md section no longer wins: %v\n%s", err, out)
	}
}

// TestScheduledReleaseRetriesAnUnpublishedTag: v0.16.0's run was cancelled
// after its tag was pushed, and no later run published it (#2625). A last
// tag with no release, once it is four hours old, is released again: the
// same tag and commit, its own notes, and no new tag.
func TestScheduledReleaseRetriesAnUnpublishedTag(t *testing.T) {
	r := newSchedRepo(t)
	files := green(r.head)
	files["unreleased-v0.3.0"] = ""
	got, notes := r.plan(t, 5, files)
	if got["release"] != "true" || got["retry"] != "true" || got["tag"] != "v0.3.0" || got["sha"] != r.base {
		t.Fatalf("want a retry of v0.3.0 at %s, got %v", r.base, got)
	}
	if first, _, _ := strings.Cut(notes, "\n"); first != "<!-- cloudburrow-release-notes: generated -->" {
		t.Errorf("the notes do not start with the marker:\n%s", notes)
	}

	// Under four hours old, the release may still be running: no retry, and
	// the usual rules apply (here, under 24 hours: nothing).
	got, _ = r.plan(t, 3, files)
	if got["retry"] == "true" || got["release"] != "false" {
		t.Errorf("a 3-hour-old tag with no release: want no retry and no release, got %v", got)
	}

	// Published: the usual rules.
	got, _ = r.plan(t, 30, green(r.head))
	if got["retry"] == "true" || got["tag"] != "v0.4.0" {
		t.Errorf("a published v0.3.0: want v0.4.0 and no retry, got %v", got)
	}
}

// skipRepo is newSchedRepo with v0.2.0, published, tagged before v0.3.0 at
// the same commit, and v0.3.0 never released: v0.16.0's case (#3062).
func skipRepo(t *testing.T) schedRepo {
	t.Helper()
	r := newSchedRepo(t)
	gitIn(t, r.dir, []string{"GIT_COMMITTER_DATE=@" + strconv.FormatInt(r.t0-86400, 10) + " +0000"}, "tag", "-a", "v0.2.0", "-m", "v0.2.0", r.base)
	return r
}

// TestScheduledReleaseSkipsAStaleUnreleasedTag: a tag with no release, a
// day old or more, with no release run going and a newer commit that passed
// main's full CI run, is skipped and left in place; that commit is released
// as the next version, and its notes carry the skipped tag's entries and
// count the changes from the last published release.
func TestScheduledReleaseSkipsAStaleUnreleasedTag(t *testing.T) {
	r := skipRepo(t)
	files := green(r.head)
	files["unreleased-v0.3.0"] = ""
	got, notes := r.plan(t, 50, files)
	if got["release"] != "true" || got["retry"] == "true" || got["skipped"] != "v0.3.0" ||
		got["tag"] != "v0.4.0" || got["sha"] != r.head || got["bump"] != "minor" {
		t.Fatalf("want v0.4.0 at main's head with v0.3.0 skipped, got %v", got)
	}
	if !strings.Contains(got["reason"], "v0.3.0") || !strings.Contains(got["reason"], "never released") {
		t.Errorf("the reason does not say which tag was skipped and why: %q", got["reason"])
	}
	if out := gitIn(t, r.dir, nil, "tag", "-l", "v0.3.0"); out != "v0.3.0" {
		t.Errorf("the skipped tag is gone: %q", out)
	}
	for _, want := range []string{
		"Changes since [v0.2.0](https://github.com/o/r/releases/tag/v0.2.0): [full diff](https://github.com/o/r/compare/v0.2.0...v0.4.0).",
		"\n\nv0.3.0 was tagged at [`" + gitIn(t, r.dir, nil, "rev-parse", "--short", r.base) + "`](https://github.com/o/r/commit/" + r.base + ") but never released",
		"### Added\n\n- The thing, for users, across two wrapped lines and a third (#11).\n",
		"### Fixed\n\n- The other bug, wrapped too (#21).\n",
		"\n### From v0.3.0 (tagged, never released)\n\n- old\n",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("the notes lack %q:\n%s", want, notes)
		}
	}

	// Between 24 and 48 hours the usual rule holds: main's head, green.
	if got, _ := r.plan(t, 30, files); got["release"] != "true" || got["skipped"] != "v0.3.0" || got["tag"] != "v0.4.0" {
		t.Errorf("30 hours, head green: want v0.4.0 with v0.3.0 skipped, got %v", got)
	}

	// A skipped tag's ### headings go one level down under its own.
	cl := strings.Replace(schedChangelog, "## [0.3.0] - 2026-11-18\n\n- old\n", "## [0.3.0] - 2026-11-18\n\n### Fixed\n\n- old\n", 1)
	if err := os.WriteFile(filepath.Join(r.dir, "CHANGELOG.md"), []byte(cl), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, r.dir, nil, "commit", "-q", "-am", "headings")
	head := gitIn(t, r.dir, nil, "rev-parse", "HEAD")
	files = green(head)
	files["unreleased-v0.3.0"] = ""
	if _, notes := r.plan(t, 50, files); !strings.Contains(notes, "### From v0.3.0 (tagged, never released)\n\n#### Fixed\n\n- old\n") {
		t.Errorf("the skipped tag's headings are not under its own:\n%s", notes)
	}
}

// TestScheduledReleaseNotesFitARelease: notes over NOTES_MAX keep the
// entries that fit, say how many more there are and link CHANGELOG.md at the
// commit; a skipped tag's entries are always kept (#3062: a week of entries
// came to 152 KB, over a GitHub release's 125,000 characters).
func TestScheduledReleaseNotesFitARelease(t *testing.T) {
	r := skipRepo(t)
	files := green(r.head)
	files["unreleased-v0.3.0"] = ""
	_, full := r.plan(t, 50, files)
	if strings.Contains(full, "more entries") {
		t.Fatalf("notes under NOTES_MAX were cut:\n%s", full)
	}
	got, notes := r.plan(t, 50, files, "NOTES_MAX=1")
	if got["release"] != "true" || got["tag"] != "v0.4.0" {
		t.Fatalf("want v0.4.0, got %v", got)
	}
	for _, want := range []string{
		"This release has 2 more entries than fit in a GitHub release's notes; [CHANGELOG.md](https://github.com/o/r/blob/" + r.head + "/CHANGELOG.md) at this release's commit has them all.",
		"### From v0.3.0 (tagged, never released)\n\n- old\n",
	} {
		if !strings.Contains(notes, want) {
			t.Errorf("the cut notes lack %q:\n%s", want, notes)
		}
	}
	for _, banned := range []string{"### Added", "### Fixed", "(#11)"} {
		if strings.Contains(notes, banned) {
			t.Errorf("the cut notes still hold %q:\n%s", banned, notes)
		}
	}
}

// TestScheduledReleaseWaitsForAReleaseInProgress: a stale tag with no
// release is neither skipped nor released again while a release run has not
// finished; this run itself and a queued scheduled run do not count.
func TestScheduledReleaseWaitsForAReleaseInProgress(t *testing.T) {
	r := skipRepo(t)
	run := func(id int, status string) map[string]any {
		return map[string]any{"id": id, "status": status, "head_branch": "v0.3.0", "html_url": fmt.Sprintf("https://github.com/o/r/actions/runs/%d", id)}
	}
	for _, c := range []struct {
		name  string
		files map[string]string
	}{
		{"release.yml in progress", map[string]string{"release-runs.json": runsJSON(run(7, "in_progress"))}},
		{"release.yml queued", map[string]string{"release-runs.json": runsJSON(run(7, "queued"))}},
		{"another scheduled run in progress", map[string]string{"scheduled-runs.json": runsJSON(run(8, "in_progress"))}},
	} {
		t.Run(c.name, func(t *testing.T) {
			files := green(r.head)
			files["unreleased-v0.3.0"] = ""
			for k, v := range c.files {
				files[k] = v
			}
			for _, hours := range []int{5, 50} {
				got, _ := r.plan(t, hours, files, "GITHUB_RUN_ID=9")
				if got["release"] != "false" || got["retry"] == "true" || got["skipped"] != "" ||
					!strings.Contains(got["reason"], "waiting") || !strings.Contains(got["reason"], "actions/runs/") {
					t.Errorf("%d hours: want a wait naming the run, got %v", hours, got)
				}
			}
		})
	}

	// This run (GITHUB_RUN_ID), a scheduled run queued behind it and a
	// finished release run do not count.
	files := green(r.head)
	files["unreleased-v0.3.0"] = ""
	files["scheduled-runs.json"] = runsJSON(run(9, "in_progress"), run(10, "pending"))
	files["release-runs.json"] = runsJSON(run(7, "completed"))
	if got, _ := r.plan(t, 50, files, "GITHUB_RUN_ID=9"); got["skipped"] != "v0.3.0" || got["tag"] != "v0.4.0" {
		t.Errorf("only this run going: want v0.4.0 with v0.3.0 skipped, got %v", got)
	}
}

// TestScheduledReleaseRetriesAStaleTagWithNothingNewer: with no newer
// commit through main's full CI run, a stale unreleased tag is released
// again, as before.
func TestScheduledReleaseRetriesAStaleTagWithNothingNewer(t *testing.T) {
	r := skipRepo(t)
	for name, files := range map[string]map[string]string{
		"nothing green":               {"main.json": runsJSON()},
		"only the tag's commit green": green(r.base),
	} {
		t.Run(name, func(t *testing.T) {
			files["unreleased-v0.3.0"] = ""
			got, _ := r.plan(t, 50, files)
			if got["release"] != "true" || got["retry"] != "true" || got["tag"] != "v0.3.0" || got["sha"] != r.base || got["skipped"] != "" {
				t.Errorf("want a retry of v0.3.0 at %s, got %v", r.base, got)
			}
		})
	}
}

// TestScheduledReleaseStopsWhenTheReleaseCannotBeRead: an API failure other
// than "not found" is not taken to mean the release is missing.
func TestScheduledReleaseStopsWhenTheReleaseCannotBeRead(t *testing.T) {
	r := newSchedRepo(t)
	files := green(r.head)
	files["release-error-v0.3.0"] = ""
	api := fakeAPI(t, files)
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "scheduled-release.sh"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", script, filepath.Join(t.TempDir(), "notes.md"))
	cmd.Dir = r.dir
	cmd.Env = []string{
		"PATH=" + api + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + t.TempDir(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GITHUB_REPOSITORY=o/r", "MAIN_REF=main",
		"NOW=" + strconv.FormatInt(r.t0+30*3600, 10),
	}
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "could not read the release of v0.3.0") {
		t.Fatalf("want a failure naming the release it could not read, got err=%v:\n%s", err, out)
	}
}

// TestScheduledReleaseWorkflowRetries: a retry pushes no tag, and the
// release job still runs release.yml for it; a dry run releases nothing.
func TestScheduledReleaseWorkflowRetries(t *testing.T) {
	jobs := workflowJobs(t, filepath.Join("..", "..", ".github", "workflows", "scheduled-release.yml"))
	if !strings.Contains(job(t, jobs, "plan"), "retry: ${{ steps.plan.outputs.retry }}") {
		t.Error("plan does not pass retry on")
	}
	if !strings.Contains(job(t, jobs, "tag"), "needs.plan.outputs.retry != 'true'") {
		t.Error("tag runs for a retry; the tag is already there")
	}
	rel := job(t, jobs, "release")
	for _, want := range []string{
		"!(github.event_name == 'workflow_dispatch' && inputs.dry_run)",
		"needs.tag.result == 'success'",
		"(needs.tag.result == 'skipped' && needs.plan.outputs.retry == 'true')",
	} {
		if !strings.Contains(rel, want) {
			t.Errorf("release job lacks %q", want)
		}
	}
}

// osvRepo is newSchedRepo with fresher OSV pins committed at main's head.
func osvRepo(t *testing.T) (schedRepo, string) {
	t.Helper()
	r := newSchedRepo(t)
	const fresh = "package osvscan // fresh pins\n"
	if err := os.WriteFile(filepath.Join(r.dir, "internal", "osvscan", "pins.go"), []byte(fresh), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, r.dir, nil, "commit", "-q", "-am", "osvscan: move the pins")
	r.head = gitIn(t, r.dir, nil, "rev-parse", "HEAD")
	return r, fresh
}

func readIn(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return string(b)
}

// TestScheduledReleaseChecksTheOSVPins (#3262): v1.0.0 was tagged and built
// with a Debian pin OSV no longer served and no earlier release held, and
// its osv-mirror job failed. The commit's own pins are checked, from the
// sources osv-mirror.sh stage would try for the tag (upstream, then the
// newest earlier releases), before anything is tagged; a pin served by
// none blocks the release, naming it, forced or not.
func TestScheduledReleaseChecksTheOSVPins(t *testing.T) {
	r, fresh := osvRepo(t)
	files := green(r.head)
	files["releases"] = "v0.4.0\nv0.3.0\nspanner-emulator-1\nv0.2.0\n"
	api := fakeAPI(t, files)
	got, notes, out := r.planIn(t, api, 30)
	if got["release"] != "true" || got["tag"] != "v0.4.0" || got["sha"] != r.head || got["blocked"] == "true" {
		t.Fatalf("every pin served: want v0.4.0 at main's head, got %v\n%s", got, out)
	}
	if notes == "" {
		t.Error("no notes")
	}
	if p := readIn(t, api, "pins-checked"); p != fresh {
		t.Errorf("checked the pins %q, want the commit's %q", p, fresh)
	}
	calls := readIn(t, api, "osvmirror-calls")
	if want := " -mirror https://github.com/o/r/releases/download/v0.3.0,https://github.com/o/r/releases/download/v0.2.0\n"; !strings.HasPrefix(calls, "check -pins ") || !strings.HasSuffix(calls, want) {
		t.Errorf("the checker was run as %q, want check -pins ... with stage's bases%q", calls, want)
	}

	for name, env := range map[string][]string{"scheduled": nil, "forced": {"FORCE=true"}} {
		t.Run("one pin gone, "+name, func(t *testing.T) {
			files := green(r.head)
			files["osv-missing"] = "Debian generation 1797109413407479"
			got, notes, out := r.planIn(t, fakeAPI(t, files), 30, env...)
			if got["release"] != "false" || got["blocked"] != "true" || got["tag"] != "v0.4.0" || got["sha"] != r.head {
				t.Fatalf("want v0.4.0 blocked, got %v\n%s", got, out)
			}
			for _, want := range []string{"Debian generation 1797109413407479", "OSV no longer serves", "auto/osv-pins-", "#3262"} {
				if !strings.Contains(got["reason"], want) {
					t.Errorf("the reason lacks %q: %q", want, got["reason"])
				}
			}
			if !strings.Contains(out, "::error::OSV no longer serves the OSV database pins at "+r.head) || !strings.Contains(out, "Debian generation 1797109413407479. ") {
				t.Errorf("no ::error naming the pin:\n%s", out)
			}
			if notes != "" {
				t.Errorf("notes were written for a blocked release:\n%s", notes)
			}
		})
	}

	t.Run("the check fails", func(t *testing.T) {
		files := green(r.head)
		files["osv-broken"] = ""
		got, _, out := r.planIn(t, fakeAPI(t, files), 30)
		if got["release"] != "false" || got["blocked"] != "true" || !strings.Contains(got["reason"], "could not be checked") {
			t.Errorf("a check that failed without an answer did not block: %v\n%s", got, out)
		}
	})
}

// TestScheduledReleaseRefusesToRetryATagWithDeadPins (#3262): a tag that
// was pushed but never released is not released again when its own pins
// are gone (release.yml would build it for an hour and fail in
// osv-mirror); once it is stale and a newer commit with served pins passed
// main's full CI run, that commit is released and the tag skipped, as for
// any stale tag.
func TestScheduledReleaseRefusesToRetryATagWithDeadPins(t *testing.T) {
	r, fresh := osvRepo(t)
	files := green(r.head)
	files["unreleased-v0.3.0"] = ""
	files["osv-missing"] = "Debian generation 1797109413407479"
	files["releases"] = "v0.2.0\n"
	api := fakeAPI(t, files)
	got, notes, out := r.planIn(t, api, 5)
	if got["release"] != "false" || got["blocked"] != "true" || got["tag"] != "v0.3.0" || got["sha"] != r.base {
		t.Fatalf("want the retry of v0.3.0 at %s blocked, got %v\n%s", r.base, got, out)
	}
	for _, want := range []string{"Debian generation 1797109413407479", "v0.3.0 is skipped instead once it is 24 hours old"} {
		if !strings.Contains(got["reason"], want) {
			t.Errorf("the reason lacks %q: %q", want, got["reason"])
		}
	}
	if !strings.Contains(out, "::error::") {
		t.Errorf("no ::error:\n%s", out)
	}
	if notes != "" {
		t.Errorf("notes were written for a refused retry:\n%s", notes)
	}
	if p := readIn(t, api, "pins-checked"); p != schedPins {
		t.Errorf("checked the pins %q, want the tag's %q", p, schedPins)
	}
	if calls := readIn(t, api, "osvmirror-calls"); !strings.HasSuffix(calls, " -mirror https://github.com/o/r/releases/download/v0.2.0\n") {
		t.Errorf("the checker was run as %q", calls)
	}

	// Stale, with main's head green and its pins served: released instead.
	files = green(r.head)
	files["unreleased-v0.3.0"] = ""
	r2 := skipRepoFrom(t, r)
	api = fakeAPI(t, files)
	got, _, out = r2.planIn(t, api, 50)
	if got["release"] != "true" || got["skipped"] != "v0.3.0" || got["tag"] != "v0.4.0" || got["sha"] != r.head {
		t.Fatalf("want v0.4.0 at main's head with v0.3.0 skipped, got %v\n%s", got, out)
	}
	if p := readIn(t, api, "pins-checked"); p != fresh {
		t.Errorf("checked the pins %q, want main's head's %q", p, fresh)
	}
}

// skipRepoFrom tags v0.2.0, published, before v0.3.0, as skipRepo does.
func skipRepoFrom(t *testing.T, r schedRepo) schedRepo {
	t.Helper()
	gitIn(t, r.dir, []string{"GIT_COMMITTER_DATE=@" + strconv.FormatInt(r.t0-86400, 10) + " +0000"}, "tag", "-a", "v0.2.0", "-m", "v0.2.0", r.base)
	return r
}

// TestScheduledReleaseWorkflowChecksTheOSVPins: the plan job builds the
// checker before it decides, and passes it to scheduled-release.sh.
func TestScheduledReleaseWorkflowChecksTheOSVPins(t *testing.T) {
	plan := job(t, workflowJobs(t, filepath.Join("..", "..", ".github", "workflows", "scheduled-release.yml")), "plan")
	build := strings.Index(plan, `go build -o "${RUNNER_TEMP}/osvmirror" ./tools/osvmirror`)
	decide := strings.Index(plan, "run: sh scripts/scheduled-release.sh ")
	if build < 0 || decide < 0 || build > decide {
		t.Error("the plan job does not build tools/osvmirror before it decides")
	}
	if !strings.Contains(plan, "          OSVMIRROR: ${{ runner.temp }}/osvmirror\n") {
		t.Error("the plan job does not pass the checker it built (OSVMIRROR)")
	}
	if !strings.Contains(plan, "actions/setup-go@") {
		t.Error("the plan job sets up no Go to build the checker with")
	}
}
