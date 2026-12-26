package repo

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/dockergc"
)

// The Upgrade test workflow (#1714, #2624) runs test/upgrade nightly, once
// per release it upgrades from: two instances and that release's published
// binary per job. It
// can only really run on GitHub. What can be checked here is its shape: when
// it runs, where the older release comes from, that a skipped test cannot
// pass it, and that nothing in it can run unbounded, unpinned or with more
// than read access.

const upgradeWorkflow = "upgrade.yml"

func upgradeJobs(t *testing.T) (string, string) {
	t.Helper()
	on, jobs := workflowJobs(t, upgradeWorkflow)
	all := ""
	for _, j := range jobs {
		all += j
	}
	return on, all
}

func TestUpgradeWorkflowRunsNightlyAndByHandOnly(t *testing.T) {
	on, jobs := workflowJobs(t, upgradeWorkflow)
	for _, want := range []string{"schedule:", "cron:", "workflow_dispatch:", "workflow_call:"} {
		if !strings.Contains(on, want) {
			t.Errorf("%s's triggers have no %s:\n%s", upgradeWorkflow, want, on)
		}
	}
	// PR CI runs fast jobs only, and a runner per landing on main is not
	// worth it: nightly and by hand.
	for _, never := range []string{"pull_request", "merge_group", "push"} {
		if strings.Contains(on, never) {
			t.Errorf("%s runs on %s; it is nightly and by hand only", upgradeWorkflow, never)
		}
	}
	if len(jobs) == 0 {
		t.Fatalf("%s has no jobs", upgradeWorkflow)
	}
	runsOn := regexp.MustCompile(`(?m)^    runs-on: ubuntu-latest$`)
	timeout := regexp.MustCompile(`(?m)^    timeout-minutes: ([1-9][0-9]*)$`)
	goTimeout := regexp.MustCompile(`go test [^\n]*-timeout ([0-9]+)m`)
	for name, j := range jobs {
		if !runsOn.MatchString(j) {
			t.Errorf("job %s does not run on ubuntu-latest", name)
		}
		m := timeout.FindStringSubmatch(j)
		if m == nil {
			t.Errorf("job %s has no timeout-minutes", name)
			continue
		}
		// go test's own deadline must fire first, so a hung test ends with
		// its goroutine dump and the test's cleanup, not a cancelled job.
		job, _ := strconv.Atoi(m[1])
		// No job of it over 12 minutes (#2624).
		if job > 12 {
			t.Errorf("job %s: timeout-minutes %d, over 12", name, job)
		}
		for _, g := range goTimeout.FindAllStringSubmatch(j, -1) {
			if n, _ := strconv.Atoi(g[1]); n >= job {
				t.Errorf("job %s: go test -timeout %sm is not below timeout-minutes %s", name, g[1], m[1])
			}
		}
	}
	// Per ref, but a called run (a release's gate) in its caller's run's
	// own group, so a nightly never cancels a release's, nor it a
	// nightly (#3373).
	if !strings.Contains(readWorkflow(t, upgradeWorkflow), "\nconcurrency:\n  group: upgrade-${{ inputs.ref && github.run_id || github.ref }}\n  cancel-in-progress: true\n") {
		t.Errorf("%s has no per-ref concurrency group, or a called run's is not its own", upgradeWorkflow)
	}
}

// A release requires the Upgrade test (#3373): scheduled-release.yml calls
// this workflow with the commit it releases, before it pushes the tag. Called,
// every checkout checks out that commit, so the CLI, the test and the
// CIReleases are the release's, and the caller has nothing to narrow the
// releases or the parts with: the `older` input is the dispatch's alone.
// The nightly and a run by hand still check out their own ref (an empty
// `ref` input is the event's).
func TestUpgradeWorkflowIsCallableForARelease(t *testing.T) {
	on, jobs := workflowJobs(t, upgradeWorkflow)
	call := regexp.MustCompile(`(?s)  workflow_call:\n    inputs:\n      ref:\n(?:        .*\n)*?        type: string\n        required: true\n`)
	if !call.MatchString(on + "\n") {
		t.Errorf("%s is not callable with a required ref input:\n%s", upgradeWorkflow, on)
	}
	_, callBlock, _ := strings.Cut(on, "  workflow_call:\n")
	if strings.Contains(callBlock, "older:") {
		t.Errorf("%s's workflow_call takes older; a release tests every release in the promise", upgradeWorkflow)
	}
	checkout := regexp.MustCompile(`(?m)^      - uses: actions/checkout@[0-9a-f]{40} # .*\n        with:\n          ref: \$\{\{ inputs\.ref \}\}\n`)
	all, ok := 0, 0
	for name, j := range jobs {
		n, k := strings.Count(j, "actions/checkout@"), len(checkout.FindAllString(j, -1))
		if n != k {
			t.Errorf("%s's %s job has %d checkouts, %d of the ref input", upgradeWorkflow, name, n, k)
		}
		all, ok = all+n, ok+k
	}
	if all == 0 || all != ok {
		t.Errorf("%d of %s's %d checkouts check out ${{ inputs.ref }}", ok, upgradeWorkflow, all)
	}
	// Its jobs never read the event's commit, the caller's when called.
	body := readWorkflow(t, upgradeWorkflow)
	for _, banned := range []string{"github.sha", "GITHUB_SHA"} {
		if strings.Contains(body, banned) {
			t.Errorf("%s reads %s, the caller's commit when a release calls it", upgradeWorkflow, banned)
		}
	}
	// The caller passes the commit it releases, and nothing else; a tag
	// pushed by hand needs a passing run of this workflow on the commit
	// instead (scripts/require-upgrade-green.sh, test/install).
	if want := "    uses: ./.github/workflows/upgrade.yml\n    with:\n      ref: ${{ needs.plan.outputs.sha }}\n"; !strings.Contains(readWorkflow(t, "scheduled-release.yml"), want) {
		t.Errorf("scheduled-release.yml does not call %s with the commit it releases (%q)", upgradeWorkflow, want)
	}
}

// The older release is the one test/upgrade names, downloaded from this
// repository's own GitHub release with the run's token and checked against
// the release's checksums, never fetched from anywhere else.
func TestUpgradeWorkflowDownloadsTheReleaseTheTestNames(t *testing.T) {
	_, all := upgradeJobs(t)
	for _, want := range []string{
		"GH_TOKEN: ${{ github.token }}",
		`gh release download "$OLDER" --repo "$GITHUB_REPOSITORY" --pattern "$ARCHIVE" --pattern checksums.txt`,
		`ARCHIVE="cloudburrow_${OLDER}_linux_amd64.tar.gz"`,
		"sha256sum -c -",
		`CLOUDBURROW_UPGRADE_OLD_BIN=`,
	} {
		if !strings.Contains(all, want) {
			t.Errorf("%s does not contain %q", upgradeWorkflow, want)
		}
	}
	// By hand, the `older` input picks another release: through the
	// environment, never spliced into the script, and only a release tag.
	for _, want := range []string{
		"OLDER_INPUT: ${{ inputs.older }}",
		`[[ "$OLDER_INPUT" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]`,
		`echo "CLOUDBURROW_UPGRADE_OLDER=$OLDER" >> "$GITHUB_ENV"`,
	} {
		if !strings.Contains(all, want) {
			t.Errorf("%s does not contain %q", upgradeWorkflow, want)
		}
	}
	if n := strings.Count(readWorkflow(t, upgradeWorkflow), "${{ inputs.older }}"); n != 1 {
		t.Errorf("%s reads inputs.older %d times; want once, into OLDER_INPUT", upgradeWorkflow, n)
	}
	if strings.Contains(all, "releases/download") {
		t.Errorf("%s downloads a release by URL; use gh release download", upgradeWorkflow)
	}
	// The checksum is checked before the archive is unpacked.
	if c, x := strings.Index(all, "sha256sum -c -"), strings.Index(all, `tar -xzf "$ARCHIVE"`); x < 0 || c > x {
		t.Errorf("%s does not check the archive's checksum before unpacking it", upgradeWorkflow)
	}

	// One upgrade job per release (#2624), from the build job's list.
	for _, want := range []string{
		"releases: ${{ steps.releases.outputs.releases }}",
		"older: ${{ fromJSON(needs.build.outputs.releases) }}",
		"OLDER: ${{ matrix.older }}",
		"fail-fast: false",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("%s does not contain %q", upgradeWorkflow, want)
		}
	}

	// The build job's list comes from upgrade-releases.sh, which reads the
	// test's CIReleases and the repository's published releases (#2624).
	if !strings.Contains(all, `JSON=$(.github/scripts/upgrade-releases.sh "${OLDER_INPUT:-}")`) {
		t.Errorf("%s does not choose its releases with .github/scripts/upgrade-releases.sh", upgradeWorkflow)
	}
	src, err := os.ReadFile(filepath.Join("..", "upgrade", "upgrade_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	want := regexp.MustCompile(`(?m)^const CIReleases = "(v[^"]+)"$`).FindStringSubmatch(string(src))
	if want == nil {
		t.Fatal("test/upgrade/upgrade_test.go declares no CIReleases")
	}
	// The latest release, the one a run by hand upgrades from, is among
	// them, and so is every release the test has expectations for.
	latest := regexp.MustCompile(`(?m)^const OlderRelease = "(v[^"]+)"$`).FindStringSubmatch(string(src))
	if latest == nil || !strings.Contains(" "+want[1]+" ", " "+latest[1]+" ") {
		t.Errorf("CIReleases %q does not include OlderRelease %v", want[1], latest)
	}
	for _, r := range strings.Fields(want[1]) {
		if !strings.Contains(string(src), "\t\""+r+"\": ") {
			t.Errorf("CIReleases names %s, which olderReleases has no expectations for", r)
		}
	}
	// The upgrade promise covers the latest release and the two before it
	// (#2624), newest first, the first of them OlderRelease; a release
	// refuses until they are the ones before it (scripts/upgrade-policy.sh,
	// #3368). The 1.0 releases are among them from v1.0.3 on: CIReleases
	// named v0.16.0, v0.15.0 and v0.14.0 through v1.0.3.
	ci := strings.Fields(want[1])
	if len(ci) != 3 || latest == nil || ci[0] != latest[1] {
		t.Errorf("CIReleases %q: want three releases, OlderRelease %v first", want[1], latest)
	}
	for i := 1; i < len(ci); i++ {
		var a, b [3]int
		if _, err := fmt.Sscanf(ci[i-1], "v%d.%d.%d", &a[0], &a[1], &a[2]); err != nil {
			t.Fatalf("CIReleases %q: %v", want[1], err)
		}
		if _, err := fmt.Sscanf(ci[i], "v%d.%d.%d", &b[0], &b[1], &b[2]); err != nil {
			t.Fatalf("CIReleases %q: %v", want[1], err)
		}
		if slices.Compare(a[:], b[:]) <= 0 {
			t.Errorf("CIReleases %q is not newest first", want[1])
		}
	}
	for _, r := range []string{"v1.0.4", "v1.0.3", "v1.0.2", "v1.0.1"} {
		if !strings.Contains(string(src), "\t\""+r+"\": ") {
			t.Errorf("olderReleases has no expectations for %s, a published 1.0 release (#3368)", r)
		}
	}
	if slices.Contains(ci, "v0.16.0") {
		t.Errorf("CIReleases %q names v0.16.0, which was tagged but never published", want[1])
	}

	// And one job per part of the test for each, the parts read from the
	// test's CIParts the same way (#2624).
	for _, w := range []string{
		"parts: ${{ steps.releases.outputs.parts }}",
		"part: ${{ fromJSON(needs.build.outputs.parts) }}",
		`echo "CLOUDBURROW_UPGRADE_PART=$PART" >> "$GITHUB_ENV"`,
	} {
		if !strings.Contains(all, w) {
			t.Errorf("%s does not contain %q", upgradeWorkflow, w)
		}
	}
	pline := regexp.MustCompile(`(?m)^\s*(PARTS=\$\(sed .+\))$`).FindStringSubmatch(all)
	wantParts := regexp.MustCompile(`(?m)^const CIParts = "([a-z ]+)"$`).FindStringSubmatch(string(src))
	if pline == nil || wantParts == nil {
		t.Fatalf("%s reads no PARTS, or test/upgrade declares no CIParts", upgradeWorkflow)
	}
	for _, p := range strings.Fields(wantParts[1]) {
		if !strings.Contains(string(src), "\t\""+p+"\": ") {
			t.Errorf("CIParts names %s, which parts does not define", p)
		}
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not found")
	}
	cmd := exec.Command("bash", "-c", pline[1]+`; printf %s "$PARTS"`)
	cmd.Dir = filepath.Join("..", "..")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v", pline[1], err)
	}
	if string(out) != wantParts[1] {
		t.Errorf("the workflow reads PARTS=%q from test/upgrade; the test names %s", out, wantParts[1])
	}
}

// upgradeReleases runs .github/scripts/upgrade-releases.sh with a gh that
// lists published as the repository's releases, CIReleases set to ci (the
// test's own line when empty), and args; it returns its stdout, stderr and
// whether it succeeded.
func upgradeReleases(t *testing.T, published, ci string, args ...string) (string, string, bool) {
	t.Helper()
	for _, tool := range []string{"bash", "jq", "sort"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found", tool)
		}
	}
	dir := t.TempDir()
	// The fake gh fails unless it is asked for published releases only.
	gh := `#!/usr/bin/env bash
case " $* " in *" release list "*) ;; *) echo "gh $*: not a release list" >&2; exit 3 ;; esac
for f in --exclude-drafts --exclude-pre-releases "--repo cloudburrow/cloudburrow"; do
  case " $* " in *" $f "*) ;; *) echo "gh $*: no $f" >&2; exit 3 ;; esac
done
printf '%s\n' $FAKE_RELEASES
`
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(gh), 0o755); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(),
		"PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_RELEASES="+published,
		"GITHUB_REPOSITORY=cloudburrow/cloudburrow",
		"TMPDIR="+dir,
		"RUNNER_TEMP="+dir,
	)
	if ci != "" {
		f := filepath.Join(dir, "upgrade_test.go")
		if err := os.WriteFile(f, []byte("package upgrade\n\nconst CIReleases = \""+ci+"\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		env = append(env, "UPGRADE_TEST_SRC="+f)
	}
	cmd := exec.Command("bash", append([]string{filepath.Join("..", "..", ".github", "scripts", "upgrade-releases.sh")}, args...)...)
	cmd.Env = env
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	return strings.TrimSpace(stdout.String()), stderr.String(), err == nil
}

// The workflow upgrades only from releases this repository has published
// (#2624): run 49055763289 asked for v0.16.0, tagged but never published,
// and both its jobs failed downloading it. The newest published release
// joins the list by itself; CIReleases' entries are kept to published ones.
func TestUpgradeReleasesAreOnlyPublishedOnes(t *testing.T) {
	// Today: the 1.0 releases are published; v0.16.0 is tagged, and has a
	// CHANGELOG section, but no release, and CIReleases no longer names it
	// (#3368: scheduled runs failed on it from v1.0.0 on).
	published := "v1.0.4 v1.0.3 v1.0.2 v1.0.1 v1.0.0 v0.15.0 v0.14.0 v0.13.0 v0.2.0 v0.1.0"
	if out, errs, ok := upgradeReleases(t, published, ""); !ok || out != `["v1.0.4","v1.0.3","v1.0.2"]` {
		t.Errorf("with test/upgrade's CIReleases and %s published: %s (ok %v)\n%s", published, out, ok, errs)
	}
	// Before v1.0.4 was published, it is left out with a warning.
	if out, errs, ok := upgradeReleases(t, "v1.0.3 v1.0.2 v1.0.1 v1.0.0", ""); !ok || out != `["v1.0.3","v1.0.2"]` || !strings.Contains(errs, "::warning::CIReleases names v1.0.4") {
		t.Errorf("with test/upgrade's CIReleases and v1.0.3 the newest: %s (ok %v)\n%s", out, ok, errs)
	}
	published = "v0.15.0 v0.14.0 v0.13.0 v0.2.0 v0.1.0"
	// A CIReleases naming the next release before it is published leaves
	// it out, with a warning, instead of failing the run.
	out, errs, ok := upgradeReleases(t, published, "v0.16.0 v0.15.0 v0.14.0")
	if !ok || out != `["v0.15.0","v0.14.0"]` || !strings.Contains(errs, "::warning::CIReleases names v0.16.0, which is not published yet") {
		t.Errorf("CIReleases naming unpublished v0.16.0: %s (ok %v)\n%s", out, ok, errs)
	}
	// Once it is published it is the newest, and upgraded from, whether
	// CIReleases names it yet or not; a version sorts as one (v0.16.0 after
	// v0.9.0), and a tag that is not a release's (v1.0.0-rc.1) is ignored.
	published = "v1.0.0-rc.1 v0.9.0 v0.16.0 v0.15.0 v0.14.0"
	for _, ci := range []string{"v0.15.0 v0.14.0", "v0.16.0 v0.15.0 v0.14.0"} {
		if out, errs, ok := upgradeReleases(t, published, ci); !ok || out != `["v0.16.0","v0.15.0","v0.14.0"]` {
			t.Errorf("CIReleases %q with %s published: %s (ok %v)\n%s", ci, published, out, ok, errs)
		}
	}
	// An older release CIReleases names that is not published is an error.
	if out, errs, ok := upgradeReleases(t, "v0.16.0 v0.14.0", "v0.15.0 v0.14.0"); ok || !strings.Contains(errs, "::error::CIReleases names v0.15.0, which is not a published release") {
		t.Errorf("CIReleases naming v0.15.0, not published but older than v0.16.0: %s (ok %v)\n%s", out, ok, errs)
	}
	// By hand, the `older` input must be a published release too.
	if out, errs, ok := upgradeReleases(t, "v0.15.0 v0.14.0 v0.2.0", "", "v0.2.0"); !ok || out != `["v0.2.0"]` {
		t.Errorf("older v0.2.0: %s (ok %v)\n%s", out, ok, errs)
	}
	if out, errs, ok := upgradeReleases(t, "v0.15.0 v0.14.0", "", "v0.16.0"); ok || !strings.Contains(errs, "v0.16.0 is not a published release") {
		t.Errorf("older v0.16.0, not published: %s (ok %v)\n%s", out, ok, errs)
	}
	if out, errs, ok := upgradeReleases(t, "", ""); ok {
		t.Errorf("no published release: %s (ok %v)\n%s", out, ok, errs)
	}
}

// It runs the one end-to-end test, and a skip (the test skips without its
// binary) does not pass it.
func TestUpgradeWorkflowRunsTheTestAndRequiresItToPass(t *testing.T) {
	_, all := upgradeJobs(t)
	for _, want := range []string{
		// The CLI by make build, its embedded storage server and logging
		// agent from the embedded job, a job an architecture (#3368).
		"make -o storage-binaries -o logging-agent-binaries build",
		"make storage-binaries logging-agent-binaries EMBEDDED_ARCHES=${{ matrix.arch }}",
		"arch: [amd64, arm64]",
		"needs: [bigquery-emulator, embedded, build-warm]",
		"pattern: cloudburrow-embedded-*",
		// Its dependencies' build cache from the build-warm jobs, as
		// ci.yml's build-macos takes build-warm-macos's, built by the one
		// Go patch release the build job then sets up (#3368, #3098).
		"part: [1, 2, 3]",
		"scripts/race-warm.sh pkgs ${{ matrix.part }}",
		"xargs go build -trimpath < \"$RUNNER_TEMP/build-warm.txt\"",
		`go env GOVERSION > "$RUNNER_TEMP/build-warm.goversion"`,
		"name: build-warm-ubuntu-latest-go1.27-${{ matrix.part }}",
		"pattern: build-warm-ubuntu-latest-go1.27-*",
		`v=$(cat "$RUNNER_TEMP/build-warm/build-warm-ubuntu-latest-go1.27-1/build-warm.goversion")`,
		"go-version: ${{ steps.warm-go.outputs.version }}",
		`if [ "$built" != "$(go env GOVERSION)" ]; then`,
		`[ "$n" = 3 ] || { echo "merged $n build-warm caches; want 3"; exit 1; }`,
		`CLOUDBURROW_UPGRADE_BIN="$PWD/bin/cloudburrow"`,
		"go test -tags upgrade -count=1",
		"-run '^TestUpgradeFromOlderRelease$' ./test/upgrade/",
		"grep -q -- '^--- PASS: TestUpgradeFromOlderRelease (' upgrade.log",
		"CLOUDBURROW_UPGRADE_LOGS:",
		// Diagnostics on failure, and no cluster left behind.
		"name: upgrade-diagnostics",
		"kind export logs",
		"kind delete cluster",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("%s does not contain %q", upgradeWorkflow, want)
		}
	}
	// In the build job, in this order: the Go the warm jobs recorded, its
	// setup, their caches merged, then make build; and the warm jobs wait
	// for no other job, so they start with the run.
	_, jobs := workflowJobs(t, upgradeWorkflow)
	at := -1
	for _, s := range []string{"pattern: build-warm-ubuntu-latest-go1.27-*", "id: warm-go", "uses: actions/setup-go@", "name: Merge the build-warm build caches", "- run: make -o storage-binaries -o logging-agent-binaries build\n"} {
		i := strings.Index(jobs["build"], s)
		if i < at {
			t.Errorf("%s's build job has no %q after the step before it", upgradeWorkflow, s)
		}
		at = i
	}
	if w := jobs["build-warm"]; w == "" || strings.Contains(w, "    needs:") || !strings.Contains(w, "          check-latest: true\n") {
		t.Errorf("%s's build-warm job is missing, waits for another job, or does not set up the newest Go patch", upgradeWorkflow)
	}
	src, err := os.ReadFile(filepath.Join("..", "upgrade", "upgrade_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"func TestUpgradeFromOlderRelease(t *testing.T)",
		`os.Getenv("CLOUDBURROW_UPGRADE_BIN")`,
		`os.Getenv("CLOUDBURROW_UPGRADE_OLD_BIN")`,
		`os.Getenv("CLOUDBURROW_UPGRADE_LOGS")`,
	} {
		if !strings.Contains(string(src), want) {
			t.Errorf("test/upgrade/upgrade_test.go no longer has %s, which %s relies on", want, upgradeWorkflow)
		}
	}
}

// Every action is pinned by SHA, by the SHA ci.yml pins, and the workflow
// asks for nothing beyond reading the repository.
func TestUpgradeWorkflowIsPinnedAndReadOnly(t *testing.T) {
	uses := regexp.MustCompile(`(?m)^\s+- uses: ([^@\s]+)@(\S+)`)
	ci := map[string]string{}
	for _, m := range uses.FindAllStringSubmatch(readWorkflow(t, "ci.yml"), -1) {
		ci[m[1]] = m[2]
	}
	body := readWorkflow(t, upgradeWorkflow)
	sha := regexp.MustCompile(`^[0-9a-f]{40}$`)
	found := uses.FindAllStringSubmatch(body, -1)
	if len(found) == 0 {
		t.Fatalf("%s uses no actions", upgradeWorkflow)
	}
	for _, m := range found {
		if !sha.MatchString(m[2]) {
			t.Errorf("%s is not pinned by SHA: %s", m[1], m[2])
		}
		if want, ok := ci[m[1]]; ok && want != m[2] {
			t.Errorf("%s is pinned at %s; ci.yml pins %s", m[1], m[2], want)
		}
	}
	if !strings.Contains(body, "\npermissions:\n  contents: read\n\n") {
		t.Errorf("%s does not set top-level permissions to contents: read", upgradeWorkflow)
	}
	if n := strings.Count(body, "permissions:"); n != 1 {
		t.Errorf("%s has %d permissions blocks; want the one top-level contents: read", upgradeWorkflow, n)
	}
	if strings.Contains(body, "secrets.") {
		t.Errorf("%s reads a secret; it needs only the run's token", upgradeWorkflow)
	}
}

// The test's alloydb part runs AlloyDB on the server images the workflow
// builds and the part loads (#3368): an instance that finds none builds
// them when its first server starts, about 7.5 minutes on a runner, and no
// job that seeded AlloyDB finished within its 12 minutes (runs 50617118551
// and 51250945708 timed out in seedAlloyDB). The images are built by the
// same shared actions as ci.yml's, for PostgreSQL 18, the version
// seedAlloyDB names; only the alloydb part loads them, and it fails at
// once, naming alloydb-images, when that job did not succeed. No part
// serves AlloyDB but the alloydb part.
func TestUpgradeWorkflowLoadsAlloyDBImagesForTheAlloyDBPart(t *testing.T) {
	_, jobs := workflowJobs(t, upgradeWorkflow)
	for _, c := range []struct{ job, want string }{
		{"alloydb-ext-images", "- uses: ./.github/actions/alloydb-ext-images\n        with:\n          major: ${{ matrix.major }}\n"},
		{"alloydb-ext-images", `major: ["18"]`},
		{"alloydb-rdkit-1", "uses: ./.github/actions/alloydb-rdkit\n        with:\n          step: \"1\"\n"},
		{"alloydb-rdkit-2", "uses: ./.github/actions/alloydb-rdkit\n        with:\n          step: \"2\"\n"},
		{"alloydb-rdkit-3", "uses: ./.github/actions/alloydb-rdkit\n        with:\n          step: \"3\"\n"},
		{"alloydb-images", "- uses: ./.github/actions/alloydb-images\n        with:\n          major: ${{ matrix.major }}\n"},
		{"alloydb-images", `major: ["18"]`},
		{"alloydb-images", "needs: [alloydb-ext-images, alloydb-rdkit-1, alloydb-rdkit-2, alloydb-rdkit-3]"},
		{"alloydb-images", "- name: Require the extensions images"},
		{"alloydb-images", "- name: Require RDKit's libraries"},
		{"upgrade", "needs: [build, alloydb-images]"},
		{"upgrade", "if: ${{ !cancelled() && needs.build.result == 'success' }}"},
		{"upgrade", "- name: Load AlloyDB's server images\n        if: matrix.part == 'alloydb'\n        uses: ./.github/actions/load-alloydb-images\n        with:\n          majors: \"18\"\n"},
	} {
		if !strings.Contains(jobs[c.job], c.want) {
			t.Errorf("%s's %s job does not contain %q", upgradeWorkflow, c.job, c.want)
		}
	}
	for name, body := range jobs {
		if strings.Contains(body, "continue-on-error") {
			t.Errorf("%s's %s job has continue-on-error", upgradeWorkflow, name)
		}
	}
	up := jobs["upgrade"]
	req := regexp.MustCompile(`(?s)- name: Require AlloyDB's server images\n\s+if: matrix\.part == 'alloydb' && needs\.alloydb-images\.result != 'success'\n.*?::error title=alloydb-images::.*?exit 1`)
	if !req.MatchString(up) || strings.Index(up, "Require AlloyDB's server images") > strings.Index(up, "actions/checkout@") {
		t.Errorf("%s's alloydb part does not fail at once, naming alloydb-images, when that job did not succeed", upgradeWorkflow)
	}
	if load, run := strings.Index(up, "Load AlloyDB's server images"), strings.Index(up, "Run the upgrade test"); load < 0 || run < load {
		t.Errorf("%s loads the AlloyDB images after the upgrade test starts", upgradeWorkflow)
	}
	// The older release's stop removes the images its instance referenced
	// (#2152): another instance's reference keeps them for the newer one
	// (run 51372426367, #3368).
	hold := regexp.MustCompile(`(?s)- name: Hold AlloyDB's server images across the test's stops\n\s+if: matrix\.part == 'alloydb'\n.*?docker image ls dev\.local/cloudburrow-alloydb-postgres --no-trunc --format '\{\{\.ID\}\}'.*?docker tag "\$id" "cloudburrow\.local/ref/upgrade-workflow:\$\{id#sha256:\}"`)
	if !hold.MatchString(up) || strings.Index(up, "Hold AlloyDB's server images") < strings.Index(up, "Load AlloyDB's server images") ||
		strings.Index(up, "Hold AlloyDB's server images") > strings.Index(up, "Run the upgrade test") {
		t.Errorf("%s does not hold the loaded AlloyDB images with another instance's reference before the test", upgradeWorkflow)
	}
	if got := dockergc.RefTag("upgrade-workflow", "sha256:0123abcd"); got != "cloudburrow.local/ref/upgrade-workflow:0123abcd" {
		t.Errorf("dockergc's reference tag is %s now: %s's hold step must make the same", got, upgradeWorkflow)
	}

	src, err := os.ReadFile(filepath.Join("..", "upgrade", "upgrade_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	parts := regexp.MustCompile(`(?m)^\t"([a-z]+)": +\{services: "([a-z,-]+)"`).FindAllStringSubmatch(string(src), -1)
	if len(parts) == 0 {
		t.Fatal("test/upgrade/upgrade_test.go defines no parts")
	}
	for _, p := range parts {
		if serves := slices.Contains(strings.Split(p[2], ","), "alloydb"); serves != (p[1] == "alloydb") {
			t.Errorf("test/upgrade's part %s serves AlloyDB: %v; only the alloydb part, which loads the images, may", p[1], serves)
		}
	}
	infra, err := os.ReadFile(filepath.Join("..", "upgrade", "infra.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(infra), "DatabaseVersion: alloydbpb.DatabaseVersion_POSTGRES_18,") {
		t.Error("test/upgrade's seedAlloyDB does not name POSTGRES_18, the version whose images the workflow loads")
	}
}
