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

	"github.com/cloudburrow/cloudburrow/internal/beamrun"
)

// The Cloud SQL ephemeral nightly (#1752) runs ci.yml's sql compat shard on
// an instance in --mode ephemeral, so the per-server volume of #1740 stays
// tested without slowing PR CI, and the nightly spark and dataflow shards.
// It can only really run on GitHub; what is checked here is its shape:
// nightly and by hand only, the shards from scripts/compat-shards.sh split
// into parts of 15 minutes or less (#2276), a skip of the tests #1740 fixed
// does not pass it, and nothing in it is unbounded, unpinned or more than
// read-only.

const nightlySQLWorkflow = "nightly-sql-ephemeral.yml"

// Every job of the nightly has a timeout of 15 minutes or less, as every
// ci.yml job (docs/ci.md, "No job over 15 minutes").
func TestNightlySQLEphemeralRunsNightlyAndByHandOnly(t *testing.T) {
	on, jobs := workflowJobs(t, nightlySQLWorkflow)
	for _, want := range []string{"schedule:", "cron:", "workflow_dispatch:"} {
		if !strings.Contains(on, want) {
			t.Errorf("%s's triggers have no %s:\n%s", nightlySQLWorkflow, want, on)
		}
	}
	// PR CI must not change, and a runner per landing is not worth it.
	for _, never := range []string{"pull_request", "merge_group", "push"} {
		if strings.Contains(on, never) {
			t.Errorf("%s runs on %s; it is nightly and by hand only", nightlySQLWorkflow, never)
		}
	}
	if len(jobs) == 0 {
		t.Fatalf("%s has no jobs", nightlySQLWorkflow)
	}
	timeout := regexp.MustCompile(`(?m)^    timeout-minutes: (.*)$`)
	goTimeout := regexp.MustCompile(`-timeout ([0-9]+)m`)
	for name, j := range jobs {
		m := timeout.FindAllStringSubmatch(j, -1)
		if len(m) != 1 {
			t.Errorf("job %s has %d timeout-minutes lines, want one", name, len(m))
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(m[0][1]))
		if err != nil || n < 1 || n > 15 {
			t.Errorf("job %s's timeout-minutes is %q, want 1 to 15", name, m[0][1])
			continue
		}
		// A go test's own deadline is the part's (PART_DEADLINE), never a
		// fixed one at or past the job's.
		for _, g := range goTimeout.FindAllStringSubmatch(j, -1) {
			if v, _ := strconv.Atoi(g[1]); v >= n {
				t.Errorf("job %s: -timeout %sm is not below timeout-minutes %d", name, g[1], n)
			}
		}
		// Never past the job's JOB_DEADLINE (#2620,
		// TestTestStepsEndBeforeTheJobTimeout2620).
		if strings.Contains(j, "PART_DEADLINE=") && !strings.Contains(j, "d=$(( $(date +%s) + 13 * 60 ))\n            [ \"$d\" -le \"$JOB_DEADLINE\" ] || d=$JOB_DEADLINE\n            echo \"PART_DEADLINE=$d\"") {
			t.Errorf("job %s's PART_DEADLINE is not 13 minutes after its tests are chosen, capped at JOB_DEADLINE", name)
		}
	}
}

// It runs the sql, sqlreplicas and alloydb shards as scripts/compat-shards.sh
// defines them, in ci.yml's parts, each part on an ephemeral instance, and
// the tests #1740 fixed must pass, not skip. Without sql's COMPAT_SKIP the
// replica tests ran in it too and the suite passed its 60m deadline
// (#1813): the parts run what compat_part_items gives them, which applies
// COMPAT_RUN and COMPAT_SKIP.
func TestNightlySQLEphemeralRunsTheSQLShardEphemeral(t *testing.T) {
	_, jobs := workflowJobs(t, nightlySQLWorkflow)
	j := jobs["sql-ephemeral"]
	for _, want := range []string{
		"matrix: ${{ fromJSON(needs.matrix.outputs.sql) }}",
		"SHARD: ${{ matrix.shard }}",
		". scripts/compat-shards.sh",
		`compat_part_items "$SHARD" "$PART" "$PARTS" "$RUNNER_TEMP/test-binaries/compat.list" "$RUNNER_TEMP/test-binaries/browser.list"`,
		`compat_shard "$SHARD"`,
		"--mode ephemeral",
		"grep -qE ' mode: +ephemeral$'",
		"scripts/compat-env.sh --strict",
		`test_bin "$COMPAT_TEST" test/compat -timeout "$(left)" -v -run "^($(paste -sd'|' "$PART_DIR/c"))\$"`,
		"retry_flaky compat.log",
		"TestCloudSQLExternalMySQLPhysical",
		"TestCloudSQLInstanceWrites",
		"TestCloudSQLDemoteSkipReplicationSetup",
		"TestCloudSQLDemotePostgres",
		"TestCloudSQLExternalPostgresPrimary",
		`grep -q -- "^--- PASS: $t (" compat.log`,
		"name: compat-log-${{ matrix.shard }}-ephemeral-${{ matrix.part }}",
		"part-items.tsv",
		"kind delete cluster",
	} {
		if !strings.Contains(j, want) {
			t.Errorf("%s's sql-ephemeral job does not contain %q", nightlySQLWorkflow, want)
		}
	}
	if !strings.Contains(jobs["matrix"], `echo "sql=$(compat_matrix sql sqlreplicas alloydb)"`) {
		t.Errorf("%s's matrix job does not split sql, sqlreplicas and alloydb with compat_matrix", nightlySQLWorkflow)
	}
	all := ""
	for _, j := range jobs {
		all += j
	}
	if regexp.MustCompile(`(?m)^\s*(SERVICES|TEST_VARS)\+?=`).MatchString(all) {
		t.Errorf("%s sets the shard's services or variables itself; they belong in scripts/compat-shards.sh", nightlySQLWorkflow)
	}
}

// Every action is pinned by SHA, by the SHA ci.yml pins, and the workflow
// asks for nothing beyond reading the repository, but job-durations, which
// reads the run's jobs (actions: read) as ci.yml's ci-green does.
func TestNightlySQLEphemeralIsPinnedAndReadOnly(t *testing.T) {
	uses := regexp.MustCompile(`(?m)^\s+- uses: ([^@\s]+)@(\S+)`)
	ci := map[string]string{}
	for _, m := range uses.FindAllStringSubmatch(readWorkflow(t, "ci.yml"), -1) {
		ci[m[1]] = m[2]
	}
	body := readWorkflow(t, nightlySQLWorkflow)
	sha := regexp.MustCompile(`^[0-9a-f]{40}$`)
	for _, m := range uses.FindAllStringSubmatch(body, -1) {
		if !sha.MatchString(m[2]) {
			t.Errorf("%s is not pinned by SHA: %s", m[1], m[2])
		}
		if want, ok := ci[m[1]]; ok && want != m[2] {
			t.Errorf("%s is pinned at %s; ci.yml pins %s", m[1], m[2], want)
		}
	}
	if !strings.Contains(body, "\npermissions:\n  contents: read\n\n") {
		t.Errorf("%s does not set top-level permissions to contents: read", nightlySQLWorkflow)
	}
	_, jobs := workflowJobs(t, nightlySQLWorkflow)
	for name, j := range jobs {
		n := strings.Count(j, "permissions:")
		switch {
		// job-durations reads the run's jobs; sql-ephemeral's kindblock
		// watch downloads the run's node-images-<group> artifacts (#2390);
		// the prebuild jobs fetch an earlier night's artifact
		// (fetch-artifact.sh --from-main); the dataflow parts fetch their
		// modules' template builds with fetch-artifact.sh while the
		// instance starts (#2276); the parts (sql-ephemeral, spark,
		// dataflow) download the run's instance-images-<shard>, and the
		// spark parts' kindblock watch node-images-dataprocgke and -gke; test-images
		// and instance-images fetch an earlier main run's Maven downloads
		// and Kafka Connect plugins (fetch-artifact.sh --from-main, #2907),
		// maven-fixtures the dataflow tests' poms' (#2918), and apache-downloads
		// their Apache releases (#2922); kind-node-image an earlier main
		// run's node image, and node-images a group's carried copy
		// (fetch-artifact.sh --from-main, #3244).
		case name == "job-durations" || name == "kind-node-image" || name == "node-images" || name == "sql-ephemeral" || name == "spark" || name == "dataflow" || nightlyCarried[name] ||
			name == "test-images" || name == "instance-images" || name == "maven-fixtures" || name == "apache-downloads":
			if n != 1 || !strings.Contains(j, "    permissions:\n      contents: read\n      actions: read\n") {
				t.Errorf("%s's %s does not ask for exactly contents: read and actions: read", nightlySQLWorkflow, name)
			}
		case n != 0:
			t.Errorf("%s's %s job sets permissions; only job-durations, the parts and the prebuild jobs read more than the repository", nightlySQLWorkflow, name)
		}
	}
	if strings.Contains(body, "secrets.") {
		t.Errorf("%s reads a secret; it needs only the run's token", nightlySQLWorkflow)
	}
}

// The console tests only the nightly spark shard's instance serves
// (COMPAT_BROWSER_NIGHTLY_SHARDS, #2234) run in the spark parts' browser
// step, each part those compat_part_items gives it (from
// compat_browser_select's patterns, as ci.yml's), and every test it was
// given must pass, not skip; and so must the part's compat tests and its
// steps' (the HDFS restart and the DOCKER refusal).
func TestNightlySparkRunsItsBrowserTests(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	out, err := exec.Command(bash, "-c", `set -eu; . "$1"; echo "$COMPAT_BROWSER_NIGHTLY_SHARDS"`, "bash",
		filepath.Join("..", "..", "scripts", "compat-shards.sh")).CombinedOutput()
	if err != nil {
		t.Fatalf("compat-shards.sh: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "spark" {
		t.Fatalf("COMPAT_BROWSER_NIGHTLY_SHARDS = %q; the spark job's browser step runs %q", got, "spark")
	}
	_, jobs := workflowJobs(t, nightlySQLWorkflow)
	j := jobs["spark"]
	for _, want := range []string{
		"SHARD: spark",
		"matrix: ${{ fromJSON(needs.matrix.outputs.spark) }}",
		`compat_part_items "$SHARD" "$PART" "$PARTS"`,
		`[ "${CLOUDBURROW_TEST_SPARK-}" = 1 ]`,
		`printf '%s\n' "${CB[@]}" > "$RUNNER_TEMP/cb-args"`,
		`passed compat.log "${want[@]}"`,
		"CLOUDBURROW_TEST_DATAPROC_HDFS_SETUP=1",
		"CLOUDBURROW_TEST_DATAPROC_HDFS_EXPECT=present",
		"passed hdfs-restart.log TestDataprocHDFSRestartSetup TestDataprocHDFSAcrossRestart",
		"passed docker-off.log TestDataprocDockerComponentOff",
		"- name: Console in a headless browser",
		`mapfile -t CB < "$RUNNER_TEMP/cb-args"`,
		`compat_browser_prepare "$SHARD"`,
		`test_bin "$BROWSER_TEST" test/browser -count=1 -timeout "$(left)" -v -run "^($(paste -sd'|' "$PART_DIR/b"))\$"`,
		`grep -q -- "^--- PASS: $t (" browser.log`,
		"name: compat-log-spark-${{ matrix.part }}",
	} {
		if !strings.Contains(j, want) {
			t.Errorf("%s's spark job does not contain %q", nightlySQLWorkflow, want)
		}
	}
	if m := regexp.MustCompile(`\$COMPAT_BROWSER_[A-Z_]+_TESTS`).FindString(j); m != "" {
		t.Errorf("%s's spark job reads %s itself; compat_browser_select picks the shard's browser tests", nightlySQLWorkflow, m)
	}
	d := jobs["dataflow"]
	for _, want := range []string{
		"SHARD: dataflow",
		"matrix: ${{ fromJSON(needs.matrix.outputs.dataflow) }}",
		`compat_part_items "$SHARD" "$PART" "$PARTS"`,
		`grep -q -- "^--- PASS: $t (" compat.log`,
		"name: compat-log-dataflow-${{ matrix.part }}",
	} {
		if !strings.Contains(d, want) {
			t.Errorf("%s's dataflow job does not contain %q", nightlySQLWorkflow, want)
		}
	}
}

// The parts' matrices come from compat_matrix, nightly-coverage checks
// every part's log against compat_part_items and every shard's tests, and
// job-durations, which needs every other job, fails a run with a job over
// 15 minutes, as ci.yml's ci-green does.
func TestNightlyPartsAreCheckedAndTimed(t *testing.T) {
	_, jobs := workflowJobs(t, nightlySQLWorkflow)
	for _, want := range []string{`echo "spark=$(compat_matrix spark)"`, `echo "dataflow=$(compat_matrix dataflow)"`} {
		if !strings.Contains(jobs["matrix"], want) {
			t.Errorf("%s's matrix job does not contain %q", nightlySQLWorkflow, want)
		}
	}
	cov := jobs["nightly-coverage"]
	for _, want := range []string{
		"needs: [sql-ephemeral, spark, dataflow, test-binaries]",
		"if: always()",
		"for shard in sql sqlreplicas alloydb $COMPAT_NIGHTLY_SHARDS; do",
		`compat_part_items "$shard" "$part" "$parts" "$lists/compat.list" "$lists/browser.list"`,
		"ran another split than compat_part_items gives",
		"tests run in more than one part of",
		`grep -E "$COMPAT_SPARK_TESTS" "$lists/compat.list"`,
		`grep -E "$COMPAT_DATAFLOW_TESTS" "$lists/compat.list"`,
		"must sql TestCloudSQLInstanceWrites",
	} {
		if !strings.Contains(cov, want) {
			t.Errorf("%s's nightly-coverage does not contain %q", nightlySQLWorkflow, want)
		}
	}
	dur := jobs["job-durations"]
	if !strings.Contains(dur, `sh scripts/ci-job-durations.sh "$GITHUB_REPOSITORY" "$GITHUB_RUN_ID" "$GITHUB_RUN_ATTEMPT" 15 scripts/ci-job-budgets.tsv`) ||
		!strings.Contains(dur, "            scripts/ci-job-budgets.tsv\n") || !strings.Contains(dur, "if: always()") {
		t.Errorf("%s's job-durations does not run scripts/ci-job-durations.sh on its own run, always, with a limit of 15 and scripts/ci-job-budgets.tsv's budgets", nightlySQLWorkflow)
	}
	m := regexp.MustCompile(`(?m)^    needs: \[([^\]]*)\]`).FindStringSubmatch(dur)
	if m == nil {
		t.Fatalf("%s's job-durations has no needs list", nightlySQLWorkflow)
	}
	needs := map[string]bool{}
	for _, n := range strings.Split(m[1], ",") {
		needs[strings.TrimSpace(n)] = true
	}
	for id := range jobs {
		if id != "job-durations" && !needs[id] {
			t.Errorf("%s's job-durations does not need its %s job", nightlySQLWorkflow, id)
		}
	}
}

// nightlyCarried are the nightly's prebuild jobs, which carry their builds
// from night to night as artifacts (fetch-artifact.sh --from-main).
var nightlyCarried = map[string]bool{
	"dataflow-templates-1": true, "dataflow-templates-2": true, "dataflow-templates": true,
	"ranger-image": true, "spark-jars": true,
}

// What the instance builds on a test's first use is built once, in jobs
// of their own, carried from night to night as artifacts named by their
// pins (fetch-artifact.sh --from-main; never the Actions cache, whose
// 10 GB has no room for them: docs/ci.md, "The Actions cache budget"),
// and given to the parts: one dataflow-templates job
// per module of beamrun.ProvidedModules, whose builds the dataflow parts
// that launch a provided template are given, and the Ranger Admin image,
// which the spark parts that run a Ranger test load.
func TestNightlyPrebuildsAreCachedAndShared(t *testing.T) {
	_, jobs := workflowJobs(t, nightlySQLWorkflow)
	dt := jobs["dataflow-templates"]
	mods := matrixModules(dt)
	if mods == nil {
		t.Fatalf("%s's dataflow-templates job has no module matrix", nightlySQLWorkflow)
	}
	if want := beamrun.ProvidedModules(); !slices.Equal(mods, want) {
		t.Errorf("%s's dataflow-templates modules are %v; beamrun.ProvidedModules is %v", nightlySQLWorkflow, mods, want)
	}
	for _, want := range []string{
		`bash .github/scripts/fetch-artifact.sh --from-main "$RUNNER_TEMP" "$KEY"`,
		"KEY: ${{ steps.key.outputs.key }}", "actions: read",
		`run: sh .github/scripts/dataflow-stage.sh key "$MODULE" | tee -a "$GITHUB_OUTPUT"`,
		`go run ./tools/prebuild dataflow-templates -cache "$RUNNER_TEMP/cb" -module "$MODULE"` + "\n",
		"--exclude=./m2",
		"name: ${{ steps.key.outputs.key }}\n          path: ${{ runner.temp }}/dataflow-templates-${{ steps.key.outputs.slug }}.tar\n          retention-days: 4\n",
		"needs: [dataflow-templates-2]",
		"pattern: dataflow-stage-[0-9]-${{ steps.key.outputs.slug }}",
		`sh .github/scripts/dataflow-stage.sh unpack "$RUNNER_TEMP/cb/dataflow-templates" "$RUNNER_TEMP/stages"`,
	} {
		if !strings.Contains(dt, want) {
			t.Errorf("%s's dataflow-templates job does not contain %q", nightlySQLWorkflow, want)
		}
	}
	// A module's cold build is longer than a job may take (#2256), so two
	// stages before dataflow-templates, one job a module, each stop Maven
	// after 6 minutes, keeping what it fetched, and hand what they added
	// to the next as an artifact of the run; each does nothing when the
	// build is cached.
	if _, ok := jobs["dataflow-libraries-1"]; ok {
		t.Errorf("%s still has the dataflow-libraries stages; the build stages fetch the libraries", nightlySQLWorkflow)
	}
	for n := 1; n <= 2; n++ {
		st := jobs[fmt.Sprintf("dataflow-templates-%d", n)]
		if st == "" {
			t.Fatalf("%s has no dataflow-templates-%d stage", nightlySQLWorkflow, n)
		}
		if got := matrixModules(st); !slices.Equal(got, mods) {
			t.Errorf("%s's dataflow-templates-%d modules are %v; want dataflow-templates' %v", nightlySQLWorkflow, n, got, mods)
		}
		for _, want := range []string{
			"MODULE: ${{ matrix.module }}", `bash .github/scripts/fetch-artifact.sh --from-main --lookup "$KEY" | tee -a "$GITHUB_OUTPUT"`,
			"KEY: ${{ steps.key.outputs.key }}", "if: steps.built.outputs.found != 'true'", "actions: read",
			`run: sh .github/scripts/dataflow-stage.sh key "$MODULE" | tee -a "$GITHUB_OUTPUT"`,
			`go run ./tools/prebuild dataflow-templates -cache "$RUNNER_TEMP/cb" -module "$MODULE" -for 6m` + "\n",
			fmt.Sprintf(`sh .github/scripts/dataflow-stage.sh pack "$RUNNER_TEMP/cb/dataflow-templates" "$RUNNER_TEMP/stage-%d.tar"`, n),
			fmt.Sprintf("name: dataflow-stage-%d-${{ steps.key.outputs.slug }}", n),
		} {
			if !strings.Contains(st, want) {
				t.Errorf("%s's dataflow-templates-%d job does not contain %q", nightlySQLWorkflow, n, want)
			}
		}
		if n > 1 && (!strings.Contains(st, fmt.Sprintf("needs: [dataflow-templates-%d]", n-1)) ||
			!strings.Contains(st, "pattern: dataflow-stage-[0-9]-${{ steps.key.outputs.slug }}")) {
			t.Errorf("%s's dataflow-templates-%d job does not go on from stage %d", nightlySQLWorkflow, n, n-1)
		}
		if strings.Contains(st, "actions/cache/save@") {
			t.Errorf("%s's dataflow-templates-%d stage saves to actions/cache; its files go on as artifacts", nightlySQLWorkflow, n)
		}
	}
	if strings.Contains(dt, "-for ") {
		t.Errorf("%s's dataflow-templates job stops early; as the last stage it must finish the build", nightlySQLWorkflow)
	}
	if !strings.Contains(jobs["dataflow"], "needs: [matrix, build, test-binaries, dataflow-templates, node-images, vm-images, instance-images]") ||
		!strings.Contains(jobs["dataflow"], `compat_dataflow_modules "$d/c"`) ||
		!strings.Contains(jobs["dataflow"], "bash .github/scripts/dataflow-part-templates.sh") {
		t.Errorf("%s's dataflow parts are not given the dataflow-templates jobs' builds", nightlySQLWorkflow)
	}
	ri := jobs["ranger-image"]
	for _, want := range []string{
		"KEY: dataproc-ranger-${{ hashFiles('internal/sparkproc/ranger/**') }}",
		`bash .github/scripts/fetch-artifact.sh --from-main "$RUNNER_TEMP" "$KEY"`,
		"name: dataproc-ranger-${{ hashFiles('internal/sparkproc/ranger/**') }}\n          path: ${{ runner.temp }}/ranger-image.tar\n          retention-days: 4\n",
		"tag=$(go run ./tools/prebuild ranger -timeout 12m)",
		`docker save -o "$RUNNER_TEMP/ranger-image.tar" "$tag"`,
	} {
		if !strings.Contains(ri, want) {
			t.Errorf("%s's ranger-image job does not contain %q", nightlySQLWorkflow, want)
		}
	}
	if !strings.Contains(jobs["spark"], "needs: [matrix, build, test-binaries, ranger-image, spark-jars, node-images, instance-images]") ||
		!strings.Contains(jobs["spark"], "pattern: dataproc-ranger-*\n          path: ${{ runner.temp }}/ranger-image\n") ||
		!strings.Contains(jobs["spark"], `docker load -i "$RUNNER_TEMP/ranger-image/ranger-image.tar"`) {
		t.Errorf("%s's spark parts are not given the ranger-image job's image", nightlySQLWorkflow)
	}
	// The jars the Spark runner fetches from Maven Central on first use
	// are fetched once (#2254: the parts each fetching them drew 429s),
	// from dependencies.json's pins, into the CLI's layout under
	// <state-dir>/models/spark, and every spark part is given them.
	sj := jobs["spark-jars"]
	for _, want := range []string{
		"dependencies.json", `then "."`, `then "dataproc"`, `then "dataproc/lake"`,
		"KEY: spark-jars-${{ steps.key.outputs.hash }}", `sha256sum -c -`, "name: spark-jars-${{ steps.key.outputs.hash }}",
		`bash .github/scripts/fetch-artifact.sh --from-main "$RUNNER_TEMP/spark-jars" "$KEY"`,
	} {
		if !strings.Contains(sj, want) {
			t.Errorf("%s's spark-jars job does not contain %q", nightlySQLWorkflow, want)
		}
	}
	if !strings.Contains(jobs["spark"], "pattern: spark-jars-*\n          path: ${{ runner.temp }}/cb/models/spark\n          merge-multiple: true") ||
		strings.Contains(jobs["spark"], "actions/cache/save@") {
		t.Errorf("%s's spark parts are not given the spark-jars job's jars in <state-dir>/models/spark, or save a cache of their own", nightlySQLWorkflow)
	}
	// The tests that pattern names are the ones that launch provided
	// templates, and every Dataflow test is one of the dataflow shard's.
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	out, err := exec.Command(bash, "-c", `set -eu; . "$1"; printf '%s\n%s\n' "$COMPAT_DATAFLOW_TEMPLATE_TESTS" "$COMPAT_DATAFLOW_TESTS"`, "bash",
		filepath.Join("..", "..", "scripts", "compat-shards.sh")).Output()
	if err != nil {
		t.Fatal(err)
	}
	pats := strings.Split(strings.TrimSpace(string(out)), "\n")
	tmpl, shard := regexp.MustCompile(pats[0]), regexp.MustCompile(pats[1])
	n := 0
	for name := range compatTestNames(t) {
		if tmpl.MatchString(name) {
			n++
			if !shard.MatchString(name) {
				t.Errorf("%s launches provided templates but is not one of the dataflow shard's tests", name)
			}
		}
	}
	if n == 0 {
		t.Error("COMPAT_DATAFLOW_TEMPLATE_TESTS names no compat test")
	}
}

// TestNightlyRangerPartsGetTheImage: COMPAT_RANGER_TESTS, which picks the
// spark parts given ranger-image's Admin image, names exactly the compat
// and browser tests whose functions name the RANGER component. A part
// that runs such a test without the image builds it, which takes longer
// than the part may run (TestDataprocYARNHighAvailability in run
// 46218672887).
func TestNightlyRangerPartsGetTheImage(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	out, err := exec.Command(bash, "-c", `set -eu; . "$1"; printf '%s\n' "$COMPAT_RANGER_TESTS"`, "bash",
		filepath.Join("..", "..", "scripts", "compat-shards.sh")).Output()
	if err != nil {
		t.Fatal(err)
	}
	pat := regexp.MustCompile(strings.TrimSpace(string(out)))
	decl := regexp.MustCompile(`(?m)^func (Test[A-Za-z0-9_]+)\(t \*testing\.T\)`)
	names := map[string]bool{}
	var ranger []string
	for _, dir := range []string{"compat", "browser"} {
		files, err := filepath.Glob(filepath.Join("..", dir, "*_test.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			src := string(b)
			locs := decl.FindAllStringSubmatchIndex(src, -1)
			for _, l := range locs {
				end := len(src)
				if next := strings.Index(src[l[1]:], "\nfunc "); next >= 0 {
					end = l[1] + next
				}
				name := src[l[2]:l[3]]
				names[name] = true
				body := src[l[1]:end]
				if strings.Contains(body, "Component_RANGER") || strings.Contains(body, `"RANGER"`) {
					ranger = append(ranger, name)
				}
			}
		}
	}
	if len(ranger) == 0 {
		t.Fatal("no test names the RANGER component")
	}
	for _, n := range ranger {
		if !pat.MatchString(n) {
			t.Errorf("%s makes a cluster with RANGER, which COMPAT_RANGER_TESTS (%s) does not name", n, pat)
		}
	}
	for n := range names {
		if pat.MatchString(n) && !slices.Contains(ranger, n) {
			t.Errorf("COMPAT_RANGER_TESTS names %s, which does not name the RANGER component", n)
		}
	}
	if !strings.Contains(nightlyJob(t, "spark"), `grep -qE "$COMPAT_RANGER_TESTS"`) {
		t.Errorf("%s's spark parts do not choose the Ranger image by COMPAT_RANGER_TESTS", nightlySQLWorkflow)
	}
}

func nightlyJob(t *testing.T, name string) string {
	t.Helper()
	_, jobs := workflowJobs(t, nightlySQLWorkflow)
	return jobs[name]
}

// matrixModules answers the modules of a job's `module: [...]` matrix, or
// nil when it has none.
func matrixModules(job string) []string {
	m := regexp.MustCompile(`(?m)^        module: \[([^\]]*)\]$`).FindStringSubmatch(job)
	if m == nil {
		return nil
	}
	var mods []string
	for _, s := range strings.Split(m[1], ",") {
		mods = append(mods, strings.TrimSpace(s))
	}
	return mods
}

// TestNightlyPartsRestoreTheInstanceImages: the nightly's parts start
// their instances behind kindblock's block as ci.yml's do, so, as there,
// each shard's instance images are prefetched once a run (instance-images)
// and every part restores its shard's copy before the block (nightly run
// 47539155241: each part's own prefetch took about three minutes of its
// thirteen). The spark parts prefetch before any `up`, the browser step's
// included (spark 12 of that run started with nothing cached, and Pub/Sub's
// image was asked of gcr.io behind the block), and sql-ephemeral's
// instance gets the shard's UP_FLAGS as ci.yml's does (its AlloyDB key
// checks, TestAlloyDBCMEK).
func TestNightlyPartsRestoreTheInstanceImages(t *testing.T) {
	_, jobs := workflowJobs(t, nightlySQLWorkflow)
	ii := jobs["instance-images"]
	if !strings.Contains(ii, "shard: [sql, sqlreplicas, alloydb, spark, dataflow]") ||
		!strings.Contains(ii, "name: instance-images-${{ matrix.shard }}") ||
		!strings.Contains(ii, `./bin/cloudburrow prefetch "${CB[@]}"`) {
		t.Errorf("%s's instance-images job does not prefetch and upload every shard's instance images", nightlySQLWorkflow)
	}
	for _, name := range []string{"sql-ephemeral", "spark", "dataflow"} {
		j := jobs[name]
		restore := strings.Index(j, "- name: Restore the shard's instance images")
		block := strings.Index(j, "- name: Block the instance's kind nodes' egress")
		if restore < 0 || block < 0 || restore > block ||
			!strings.Contains(j[restore:block], `.github/scripts/fetch-artifact.sh "$RUNNER_TEMP/cb/cache" "instance-images-$SHARD"`) {
			t.Errorf("%s's %s parts do not restore instance-images-<shard> into $RUNNER_TEMP/cb/cache before the block", nightlySQLWorkflow, name)
		}
		if !strings.Contains(j, "needs.instance-images.result == 'success' || needs.instance-images.result == 'failure'") {
			t.Errorf("%s's %s parts do not run whatever instance-images' result", nightlySQLWorkflow, name)
		}
	}
	sp := jobs["spark"]
	pre := strings.Index(sp, `./bin/cloudburrow prefetch "${CB[@]}"`)
	up := strings.Index(sp, "./bin/cloudburrow up ")
	gate := strings.Index(sp, `if [ -s "$PART_DIR/c" ] || grep -qx hdfsrestart "$PART_DIR/x"; then`)
	if pre < 0 || up < 0 || gate < 0 || pre > up || pre > gate ||
		strings.Contains(sp[:pre], `grep -qx -e hdfsrestart -e dockeroff "$PART_DIR/x"; then`) {
		t.Errorf("%s's spark parts do not prefetch before every `up` (a part with only browser tests too)", nightlySQLWorkflow)
	}
	if !strings.Contains(jobs["sql-ephemeral"], `--mode ephemeral "${FIXTURES[@]}" ${UP_FLAGS[@]+"${UP_FLAGS[@]}"}`) {
		t.Errorf("%s's sql-ephemeral instance is not given the shard's UP_FLAGS", nightlySQLWorkflow)
	}
	for _, name := range []string{"sql-ephemeral", "spark"} {
		if !strings.Contains(jobs[name], "bash .github/scripts/tools-image.sh build > tools-build.log 2>&1 &") {
			t.Errorf("%s's %s parts do not build the tools image while the instance starts", nightlySQLWorkflow, name)
		}
	}
}

// TestNightlySQLPartsLoadTheCloudSQLMLImages (#3291): the Cloud SQL
// ephemeral nightly builds Cloud SQL's google_ml_integration images once a
// run, the versions ci.yml's cloudsql-ml-images job builds, and its parts
// load their versions' before `up`, as ci.yml's compat parts do. Without
// them each part's instance built MySQL 8.0's and 8.4's on its first
// server of each, about a minute apiece, and
// TestCloudSQLPasswordAuthentication's MYSQL_8_0 and MYSQL_8_4 ran out of
// their minute (nightly runs 50304808949, 50489361596 and 50627798866).
func TestNightlySQLPartsLoadTheCloudSQLMLImages(t *testing.T) {
	_, ci := workflowJobs(t, "ci.yml")
	_, jobs := workflowJobs(t, nightlySQLWorkflow)
	job, ok := jobs["cloudsql-ml-images"]
	if !ok {
		t.Fatalf("%s has no cloudsql-ml-images job", nightlySQLWorkflow)
	}
	majorsRE := regexp.MustCompile(`major: (\[[^\]]*\])`)
	ciM, nM := majorsRE.FindStringSubmatch(ci["cloudsql-ml-images"]), majorsRE.FindStringSubmatch(job)
	if ciM == nil || nM == nil || ciM[1] != nM[1] {
		t.Errorf("%s's cloudsql-ml-images builds %v, ci.yml's %v", nightlySQLWorkflow, nM, ciM)
	}
	if !regexp.MustCompile(`- uses: \./\.github/actions/cloudsql-ml-images\n\s+with:\n\s+major: \$\{\{ matrix\.major \}\}\n`).MatchString(job) {
		t.Errorf("%s's cloudsql-ml-images does not run .github/actions/cloudsql-ml-images for its matrix.major", nightlySQLWorkflow)
	}
	sql := jobs["sql-ephemeral"]
	for _, want := range []string{
		"needs.cloudsql-ml-images.result == 'success' || needs.cloudsql-ml-images.result == 'failure'",
		`cloudsql_majors=$(compat_part_cloudsql_majors "$d/items" "$SERVICES")`,
		"uses: ./.github/actions/load-cloudsql-ml-images",
		"majors: ${{ steps.part.outputs.cloudsql_majors }}",
	} {
		if !strings.Contains(sql, want) {
			t.Errorf("%s's sql-ephemeral job has no %q", nightlySQLWorkflow, want)
		}
	}
	if !regexp.MustCompile(`needs: \[[^\]]*\bcloudsql-ml-images\b`).MatchString(sql) {
		t.Errorf("%s's sql-ephemeral job does not need cloudsql-ml-images", nightlySQLWorkflow)
	}
	load, up := strings.Index(sql, "- name: Load Cloud SQL's google_ml_integration images"), strings.Index(sql, "./bin/cloudburrow up ")
	if load < 0 || up < 0 || load > up {
		t.Errorf("%s's sql-ephemeral parts do not load the ML images before `up`", nightlySQLWorkflow)
	}
	if !regexp.MustCompile(`needs: \[[^\]]*\bcloudsql-ml-images\b`).MatchString(jobs["job-durations"]) {
		t.Errorf("%s's job-durations does not wait for cloudsql-ml-images", nightlySQLWorkflow)
	}
}
