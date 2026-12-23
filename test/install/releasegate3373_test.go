package install

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The release gate (#3373, #3378). v1.0.1, v1.0.2 and v1.0.3 shipped while
// every nightly run of the Upgrade test failed, so the upgrade promise in
// their notes was never checked; and the check that the promise is current
// (scripts/upgrade-policy.sh) ran in release.yml, after the tag was pushed,
// so a refused release left a stale tag behind. Now scheduled-release.yml
// checks the promise and runs the Upgrade test (upgrade.yml, called) for
// the commit before its tag job, a dry run and force included, and
// release.yml runs the Upgrade test for a tag pushed by hand.

func scheduledReleaseJobs(t *testing.T) map[string]string {
	t.Helper()
	return workflowJobs(t, filepath.Join("..", "..", ".github", "workflows", "scheduled-release.yml"))
}

// jobIf returns a job's `if:` expression: on its line, or the folded lines
// under `if: >-`, joined with spaces, with ${{ }} taken off.
func jobIf(t *testing.T, j string) string {
	t.Helper()
	lines := strings.Split(j, "\n")
	for i, line := range lines {
		rest, ok := strings.CutPrefix(line, "    if: ")
		if !ok {
			continue
		}
		expr := rest
		if rest == ">-" || rest == ">" {
			var parts []string
			for _, l := range lines[i+1:] {
				if !strings.HasPrefix(l, "      ") {
					break
				}
				parts = append(parts, strings.TrimSpace(l))
			}
			expr = strings.Join(parts, " ")
		}
		expr = strings.TrimSpace(expr)
		if inner, ok := strings.CutPrefix(expr, "${{"); ok {
			expr = strings.TrimSpace(strings.TrimSuffix(inner, "}}"))
		}
		return expr
	}
	return ""
}

// conjuncts splits an expression at its top-level &&s (outside every
// parenthesis and quoted string), each term trimmed. An expression with a
// top-level || is one term.
func conjuncts(expr string) []string {
	var out []string
	depth, quoted, start := 0, false, 0
	for i := 0; i < len(expr); i++ {
		switch c := expr[i]; {
		case c == '\'':
			quoted = !quoted
		case quoted:
		case c == '(':
			depth++
		case c == ')':
			depth--
		case depth == 0 && strings.HasPrefix(expr[i:], "||"):
			return []string{strings.TrimSpace(expr)}
		case depth == 0 && strings.HasPrefix(expr[i:], "&&"):
			out = append(out, strings.TrimSpace(expr[start:i]))
			start = i + 2
			i++
		}
	}
	return append(out, strings.TrimSpace(expr[start:]))
}

// requires reports whether expr is a conjunction with every one of terms
// among its top-level terms, so that it is false whenever any is.
func requires(expr string, terms ...string) []string {
	have := conjuncts(expr)
	var missing []string
	for _, term := range terms {
		if !contains(have, term) {
			missing = append(missing, term)
		}
	}
	return missing
}

func TestConjuncts(t *testing.T) {
	for _, c := range []struct {
		expr string
		want []string
	}{
		{"a == 'x' && b", []string{"a == 'x'", "b"}},
		{"!cancelled() && (c || d) && e == 'a && b'", []string{"!cancelled()", "(c || d)", "e == 'a && b'"}},
		{"a && b || c", []string{"a && b || c"}},
	} {
		if got := conjuncts(c.expr); strings.Join(got, "|") != strings.Join(c.want, "|") {
			t.Errorf("conjuncts(%q) = %q, want %q", c.expr, got, c.want)
		}
	}
}

// TestScheduledReleaseTagNeedsTheUpgradeGate: the tag job, the only one that
// writes before the release, cannot run unless the upgrade promise check
// and the Upgrade test both succeeded for the commit; nor can the release
// job, which for a retry runs with no tag job.
func TestScheduledReleaseTagNeedsTheUpgradeGate(t *testing.T) {
	jobs := scheduledReleaseJobs(t)

	promise := job(t, jobs, "promise")
	for _, want := range []string{
		"    needs: plan\n",
		"          ref: ${{ needs.plan.outputs.sha }}\n",
		"TAG: ${{ needs.plan.outputs.tag }}\n",
		"gh release list --repo \"${GITHUB_REPOSITORY}\" --exclude-drafts --exclude-pre-releases",
		"export PUBLISHED_RELEASES\n",
		"sh scripts/upgrade-policy.sh \"${TAG}\"",
		"            exit 1\n",
	} {
		if !strings.Contains(promise, want) {
			t.Errorf("promise job lacks %q", want)
		}
	}
	if strings.Contains(promise, ": write") || strings.Contains(promise, "continue-on-error") || strings.Contains(promise, "|| true") {
		t.Error("promise job writes, or lets a refusal pass")
	}

	up := job(t, jobs, "upgrade")
	for _, want := range []string{
		"    needs: [plan, promise]\n",
		"    uses: ./.github/workflows/upgrade.yml\n",
		"    with:\n      ref: ${{ needs.plan.outputs.sha }}\n",
		"    permissions:\n      contents: read\n",
	} {
		if !strings.Contains(up, want) {
			t.Errorf("upgrade job lacks %q", want)
		}
	}
	// Every release in the promise, every part: the caller passes the
	// commit and nothing that could narrow the test.
	if w := regexp.MustCompile(`(?m)^      [a-z_]+:`).FindAllString(up[strings.Index(up, "    with:\n"):], -1); len(w) != 1 {
		t.Errorf("upgrade job passes %q to upgrade.yml; want ref alone", w)
	}

	for _, name := range []string{"tag", "release"} {
		j := job(t, jobs, name)
		for _, n := range []string{"plan", "promise", "upgrade"} {
			if !contains(needs(t, j), n) {
				t.Errorf("%s needs %v, not %s", name, needs(t, j), n)
			}
		}
		if m := requires(jobIf(t, j), "needs.promise.result == 'success'", "needs.upgrade.result == 'success'"); len(m) > 0 {
			t.Errorf("%s runs without %q: if: %s", name, m, jobIf(t, j))
		}
		// force skips neither gate.
		if strings.Contains(jobIf(t, j), "force") {
			t.Errorf("%s's condition reads force: %s", name, jobIf(t, j))
		}
	}
	// The tag job's `if` has no status function, so a need that failed, was
	// cancelled or was skipped skips it on top of the result checks.
	if e := jobIf(t, job(t, jobs, "tag")); regexp.MustCompile(`always\(\)|cancelled\(\)|failure\(\)`).MatchString(e) {
		t.Errorf("tag's condition has a status function: %s", e)
	}
	// And nothing else writes before the tag job: the checks are read-only.
	for name, j := range jobs {
		if name != "tag" && name != "release" && strings.Contains(j, ": write") {
			t.Errorf("job %s asks for write access", name)
		}
	}
}

// TestScheduledReleaseDryRunRunsTheUpgradeGate: a dry run (the dispatch's
// default) runs the promise check and the Upgrade test exactly as a real
// release would, and only the tag and release jobs skip it; force does
// not skip them either.
func TestScheduledReleaseDryRunRunsTheUpgradeGate(t *testing.T) {
	jobs := scheduledReleaseJobs(t)
	for _, name := range []string{"promise", "upgrade"} {
		if e := jobIf(t, job(t, jobs, name)); e != "needs.plan.outputs.release == 'true'" {
			t.Errorf("%s runs on %q; want every release the plan decides on, a dry run included", name, e)
		}
	}
	for _, name := range []string{"tag", "release"} {
		if m := requires(jobIf(t, job(t, jobs, name)), "!(github.event_name == 'workflow_dispatch' && inputs.dry_run)"); len(m) > 0 {
			t.Errorf("%s does not skip a dry run: %s", name, jobIf(t, job(t, jobs, name)))
		}
	}
	// The dry-run summary says the gate decides.
	if !strings.Contains(job(t, jobs, "plan"), "nothing is tagged or released unless both pass, a dry run's result included (#3373)") {
		t.Error("plan's summary does not say the upgrade gate runs first")
	}
}

// TestReleaseRequiresTheUpgradeTest: release.yml, for a tag pushed by hand,
// refuses in its first job unless a full upgrade.yml run passed for the
// commit (scripts/require-upgrade-green.sh); a manual dispatch says whether
// it would, as a warning. Called by the scheduled release it does not ask:
// the caller ran the Upgrade test for the commit before tagging, and every
// workflow that calls release.yml does so from a job that needs the Upgrade
// test's success. release.yml calls no upgrade.yml itself: a called job it
// skipped for the scheduled release would, skipped before verify, skip
// every job after it with no status function in its if (publish, promote).
func TestReleaseRequiresTheUpgradeTest(t *testing.T) {
	jobs := releaseJobs(t)
	gate := job(t, jobs, "require-ci-green")
	step := regexp.MustCompile(`(?s)      - name: Require a passing Upgrade test run for a tag pushed by hand\n        if: \$\{\{ !inputs\.release_tag \}\}\n.*?          SHA: \$\{\{ steps\.gate\.outputs\.sha \}\}\n.*?          if \[ -n "\$\{RELEASE_TAG\}" \]; then\n            sh scripts/require-upgrade-green\.sh "\$\{SHA\}"\n          elif ! UPGRADE_GREEN_LEVEL=warning sh scripts/require-upgrade-green\.sh "\$\{SHA\}"; then\n`)
	if !step.MatchString(gate) {
		t.Errorf("release.yml's require-ci-green job does not require a passing Upgrade test run for a tag pushed by hand:\n%s", gate)
	}
	if strings.Index(gate, "id: gate") > strings.Index(gate, "Require a passing Upgrade test run") {
		t.Error("the Upgrade test check runs before the CI gate's step that names the commit")
	}
	if strings.Contains(readWorkflow(t, "release.yml"), "uses: ./.github/workflows/upgrade.yml") {
		t.Error("release.yml calls upgrade.yml; a job it skips when called would skip publish and promote")
	}

	// Every caller of release.yml gates it on the Upgrade test.
	dir := filepath.Join("..", "..", ".github", "workflows")
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	callers := 0
	for _, f := range files {
		if !strings.HasSuffix(f.Name(), ".yml") {
			continue
		}
		all := workflowJobs(t, filepath.Join(dir, f.Name()))
		for name, j := range all {
			if !strings.Contains(j, "    uses: ./.github/workflows/release.yml\n") {
				continue
			}
			callers++
			if !contains(needs(t, j), "upgrade") {
				t.Errorf("%s's %s calls release.yml without needing upgrade", f.Name(), name)
			}
			if m := requires(jobIf(t, j), "needs.upgrade.result == 'success'"); len(m) > 0 {
				t.Errorf("%s's %s calls release.yml without the Upgrade test's success: if: %s", f.Name(), name, jobIf(t, j))
			}
			if u := job(t, all, "upgrade"); !strings.Contains(u, "    uses: ./.github/workflows/upgrade.yml\n") {
				t.Errorf("%s's upgrade job does not call upgrade.yml", f.Name())
			}
		}
	}
	if callers != 1 {
		t.Errorf("%d jobs call release.yml; want scheduled-release.yml's release job", callers)
	}
}

const upgradeSHA = "89abcdef0123456789abcdef0123456789abcdef"

// fakeUpgradeGH answers what require-upgrade-green.sh asks: the published
// releases (gh release list, for upgrade-releases.sh), upgrade.yml's runs
// of the commit (runs.json) and each run's jobs (jobs-<id>.json), filtered
// through jq as gh would.
const fakeUpgradeGH = `#!/bin/sh
dir="$(dirname "$0")"
echo "$*" >> "$dir/calls"
case " $* " in
*" release list "*) printf '%s\n' $FAKE_RELEASES; exit 0 ;;
esac
path=""; expr=""
while [ $# -gt 0 ]; do
	case "$1" in
	--jq) expr="$2"; shift 2 ;;
	--paginate|api) shift ;;
	*) path="$1"; shift ;;
	esac
done
case "$path" in
*/actions/workflows/upgrade.yml/runs\?*) f="$dir/runs.json" ;;
*/actions/runs/*/jobs\?*) id="${path#*/actions/runs/}"; f="$dir/jobs-${id%%/*}.json" ;;
*) echo "fake gh: unexpected path $path" >&2; exit 2 ;;
esac
[ -f "$f" ] || { echo "fake gh: HTTP 404 $path" >&2; exit 1; }
jq -r "$expr" < "$f"
`

// upgradeRun is one run of upgrade.yml as the API lists it.
func upgradeRun(id int, sha, conclusion string) string {
	return fmt.Sprintf(`{"id":%d,"path":".github/workflows/upgrade.yml","head_sha":%q,"status":"completed","conclusion":%q}`, id, sha, conclusion)
}

// upgradeJobsJSON is a run's jobs: the given upgrade jobs with conclusion,
// and the build job.
func upgradeJobsJSON(conclusion string, names ...string) string {
	js := []string{`{"name":"build the CLI","conclusion":"success"}`}
	for _, n := range names {
		js = append(js, fmt.Sprintf(`{"name":%q,"conclusion":%q}`, n, conclusion))
	}
	return `{"jobs":[` + strings.Join(js, ",") + `]}`
}

// fullUpgrade is every job a full run has with CIReleases "v1.0.3 v1.0.2
// v1.0.1", CIParts "core infra alloydb" and v1.0.3 the newest published.
func fullUpgrade() []string {
	var out []string
	for _, r := range []string{"v1.0.3", "v1.0.2", "v1.0.1"} {
		for _, p := range []string{"core", "infra", "alloydb"} {
			out = append(out, "upgrade from "+r+" ("+p+")")
		}
	}
	return out
}

// requireUpgradeGreen runs scripts/require-upgrade-green.sh for upgradeSHA
// with the fake gh answering runs and jobs (by run id), and env added.
func requireUpgradeGreen(t *testing.T, runs []string, jobs map[int]string, env ...string) (string, error) {
	t.Helper()
	for _, tool := range []string{"sh", "bash", "jq", "sort"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found", tool)
		}
	}
	dir := t.TempDir()
	write := func(name, content string, mode os.FileMode) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("gh", fakeUpgradeGH, 0o755)
	write("runs.json", `{"workflow_runs":[`+strings.Join(runs, ",")+`]}`, 0o644)
	for id, j := range jobs {
		write(fmt.Sprintf("jobs-%d.json", id), j, 0o644)
	}
	src := filepath.Join(dir, "upgrade_test.go")
	write("upgrade_test.go", "package upgrade\n\nconst CIReleases = \"v1.0.3 v1.0.2 v1.0.1\"\n\nconst CIParts = \"core infra alloydb\"\n", 0o644)
	cmd := exec.Command("sh", filepath.Join("..", "..", "scripts", "require-upgrade-green.sh"), upgradeSHA)
	cmd.Env = append([]string{
		"PATH=" + dir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"GITHUB_REPOSITORY=cloudburrow/cloudburrow",
		"FAKE_RELEASES=v1.0.3 v1.0.2 v1.0.1 v1.0.0 v0.15.0",
		"UPGRADE_TEST_SRC=" + src,
		"TMPDIR=" + dir,
		"RUNNER_TEMP=" + dir,
	}, env...)
	out, err := cmd.CombinedOutput()
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if !strings.Contains(string(calls), "repos/cloudburrow/cloudburrow/actions/workflows/upgrade.yml/runs?head_sha="+upgradeSHA+"&status=success") {
		t.Errorf("gh was not asked for upgrade.yml's successful runs of the commit:\n%s", calls)
	}
	return string(out), err
}

// TestRequireUpgradeGreen: only a passing run of upgrade.yml on exactly the
// commit, from every release of the default list in every part, counts; a
// run by hand from one release (the older input), a run with a failed
// upgrade, a run of another commit, or none, refuses, naming the commit.
func TestRequireUpgradeGreen(t *testing.T) {
	full := fullUpgrade()
	if out, err := requireUpgradeGreen(t, []string{upgradeRun(7, upgradeSHA, "success")}, map[int]string{7: upgradeJobsJSON("success", full...)}); err != nil ||
		!strings.Contains(out, "upgrade.yml run 7 passed for "+upgradeSHA) {
		t.Errorf("a full passing run: err=%v\n%s", err, out)
	}
	// The newest run was by hand from v1.0.1 alone; an older one was full.
	if out, err := requireUpgradeGreen(t, []string{upgradeRun(9, upgradeSHA, "success"), upgradeRun(7, upgradeSHA, "success")},
		map[int]string{9: upgradeJobsJSON("success", full[6:]...), 7: upgradeJobsJSON("success", full...)}); err != nil ||
		!strings.Contains(out, "upgrade.yml run 9 passed but did not run every upgrade") || !strings.Contains(out, "upgrade.yml run 7 passed for") {
		t.Errorf("a narrowed run, then a full one: err=%v\n%s", err, out)
	}
	for _, c := range []struct {
		name string
		runs []string
		jobs map[int]string
	}{
		{"no run", nil, nil},
		{"only a run from one release", []string{upgradeRun(9, upgradeSHA, "success")}, map[int]string{9: upgradeJobsJSON("success", full[:3]...)}},
		{"a part missing", []string{upgradeRun(9, upgradeSHA, "success")}, map[int]string{9: upgradeJobsJSON("success", full[:8]...)}},
		{"an upgrade failed", []string{upgradeRun(9, upgradeSHA, "success")}, map[int]string{9: upgradeJobsJSON("failure", full...)}},
		{"another commit's run", []string{upgradeRun(9, gateSHA, "success")}, map[int]string{9: upgradeJobsJSON("success", full...)}},
		{"a failed run", []string{upgradeRun(9, upgradeSHA, "failure")}, map[int]string{9: upgradeJobsJSON("success", full...)}},
	} {
		out, err := requireUpgradeGreen(t, c.runs, c.jobs)
		if err == nil || !strings.Contains(out, "::error title=no passing Upgrade test::no successful upgrade.yml run of "+upgradeSHA+" upgraded from each of v1.0.3, v1.0.2, v1.0.1 in every part (core, infra, alloydb)") {
			t.Errorf("%s: want a refusal naming the commit, the releases and the parts, got err=%v:\n%s", c.name, err, out)
		}
	}
	if out, err := requireUpgradeGreen(t, nil, nil, "UPGRADE_GREEN_LEVEL=warning"); err == nil || !strings.Contains(out, "::warning title=no passing Upgrade test::") {
		t.Errorf("UPGRADE_GREEN_LEVEL=warning: err=%v\n%s", err, out)
	}
}
