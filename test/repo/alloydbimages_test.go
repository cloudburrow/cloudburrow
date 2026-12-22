package repo

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
)

// alloyDBImagesWorkflows are the workflows whose instances serve AlloyDB,
// each with the job whose parts start that instance. Each has its own
// alloydb-ext-images and alloydb-images jobs, which run the shared
// .github/actions/alloydb-ext-images and alloydb-images, and its parts load
// the images with .github/actions/load-alloydb-images.
// TestEveryAlloyDBWorkflowLoadsTheImages holds this list to the workflows'
// shards.
var alloyDBImagesWorkflows = map[string]string{
	"ci.yml":                    "compat",
	"nightly-sql-ephemeral.yml": "sql-ephemeral",
}

// alloyDBAction reads .github/actions/<name>/action.yml, comment lines
// dropped.
func alloyDBAction(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "actions", name, "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

// TestAlloyDBImagesFailLoudly (#2310): the alloydb-images job builds
// AlloyDB's server images, a job a PostgreSQL version, and every part whose
// instance serves AlloyDB loads them. A part that built them itself, as a
// developer's instance does, would run past the 15 minutes a job may take
// (about 7.5 minutes a version on a runner), so a failed build must fail the
// run, not fall back quietly: the job has no continue-on-error, ci-green
// (or the nightly's job-durations) needs it, the parts whose instance serves
// AlloyDB fail at once, naming it, when it did not succeed, and the load
// requires an artifact for every version the job's matrix builds. Since
// #2311, alloydb-ext-images builds the extensions images and alloydb-images
// the PostGIS images over them. Since #2621 a part loads only the versions
// its tests start servers of (test/alloydb-versions.tsv), each of which
// must be there, and its instance builds none. Every workflow in
// alloyDBImagesWorkflows is held to this, with the steps shared in
// .github/actions.
func TestAlloyDBImagesFailLoudly(t *testing.T) {
	ext := alloyDBAction(t, "alloydb-ext-images")
	images := alloyDBAction(t, "alloydb-images")
	load := alloyDBAction(t, "load-alloydb-images")
	rdkit := alloyDBAction(t, "alloydb-rdkit")
	actions := map[string]string{"alloydb-ext-images": ext, "alloydb-rdkit": rdkit, "alloydb-images": images, "load-alloydb-images": load}
	for name, a := range actions {
		if !strings.Contains(a, "\nruns:\n  using: composite\n") {
			t.Errorf(".github/actions/%s is not a composite action", name)
		}
		if strings.Contains(a, "continue-on-error") {
			t.Errorf(".github/actions/%s has continue-on-error: a failed build or load would let the AlloyDB parts build the images past 15 minutes", name)
		}
	}
	for _, want := range []string{
		`go run ./tools/alloydbimages -stage ext -versions "POSTGRES_$MAJOR" -save "$RUNNER_TEMP/alloydb-ext-images/alloydb-ext-$MAJOR.tar"`,
		"MAJOR: ${{ inputs.major }}",
		"name: alloydb-ext-images-${{ inputs.major }}",
		"if-no-files-found: error",
	} {
		if !strings.Contains(ext, want) {
			t.Errorf(".github/actions/alloydb-ext-images does not contain %q", want)
		}
	}
	for _, want := range []string{
		"name: alloydb-ext-images-${{ inputs.major }}",
		`docker load -i "$RUNNER_TEMP/alloydb-ext-images/alloydb-ext-$MAJOR.tar"`,
		// #2315: each version's plv8 and rdkit image is built with RDKit's
		// libraries, which alloydb-rdkit-1 to 3 upload.
		"name: alloydb-rdkit\n",
		`docker load -i "$RUNNER_TEMP/alloydb-rdkit/alloydb-rdkit.tar"`,
		`go run ./tools/alloydbimages -stage postgis -versions "POSTGRES_$MAJOR" -save "$RUNNER_TEMP/alloydb-images/alloydb-$MAJOR.tar"`,
		"MAJOR: ${{ inputs.major }}",
		"name: alloydb-images-${{ inputs.major }}",
		"if-no-files-found: error",
	} {
		if !strings.Contains(images, want) {
			t.Errorf(".github/actions/alloydb-images does not contain %q", want)
		}
	}
	// #2621: a part downloads and loads the versions its tests start
	// servers of (the majors input, compat_part_alloydb_majors), each a
	// plain artifact name, which fetch-artifact.sh requires to exist, and
	// fails on a version the alloydb-images job does not build; its
	// instance then builds none (CLOUDBURROW_ALLOYDB_PREBUILT_IMAGES), set
	// before the step can end, even with nothing to load.
	if !strings.Contains(load, "\ninputs:\n  majors:\n") || !strings.Contains(load, "MAJORS: ${{ inputs.majors }}") {
		t.Error(".github/actions/load-alloydb-images does not take the part's versions (inputs.majors)")
	}
	if !strings.Contains(load, `names+=("alloydb-images-$major")`) || !strings.Contains(load, `.github/scripts/fetch-artifact.sh "$RUNNER_TEMP/alloydb-images" "${names[@]}"`) {
		t.Error(".github/actions/load-alloydb-images does not download each of the part's versions' alloydb-images-<major> artifacts by name")
	}
	if strings.Contains(load, "alloydb-images-*") {
		t.Error(".github/actions/load-alloydb-images downloads every version's artifact (alloydb-images-*), not the part's")
	}
	lm := regexp.MustCompile(`case "\$major" in\n\s+([0-9|]+)\) majors\+=\("\$major"\) ;;\n\s+\*\) echo "::error title=alloydb-images::[^\n]*"; exit 1 ;;`).FindStringSubmatch(load)
	if lm == nil {
		t.Fatal(".github/actions/load-alloydb-images does not fail, naming alloydb-images, on a version the job does not build")
	}
	loadMajors := strings.Split(lm[1], "|")
	if !regexp.MustCompile(`(?s)for major in "\$\{majors\[@\]\}"; do\n\s+if \[ ! -s "\$RUNNER_TEMP/alloydb-images/alloydb-\$major\.tar" \]; then\n\s+echo "::error title=alloydb-images::[^\n]*"\n\s+exit 1`).MatchString(load) {
		t.Error(".github/actions/load-alloydb-images does not fail, naming alloydb-images, when a version's artifact is missing")
	}
	if !strings.Contains(load, `docker load -q -i "$RUNNER_TEMP/alloydb-images/alloydb-$major.tar"`) {
		t.Error(".github/actions/load-alloydb-images does not load the images into Docker")
	}
	prebuilt := strings.Index(load, `echo "CLOUDBURROW_ALLOYDB_PREBUILT_IMAGES=1" >> "$GITHUB_ENV"`)
	if prebuilt < 0 || prebuilt > strings.Index(load, "exit 0") || prebuilt > strings.Index(load, "fetch-artifact.sh") {
		t.Error(".github/actions/load-alloydb-images does not set CLOUDBURROW_ALLOYDB_PREBUILT_IMAGES before it can end, so the instance could build a version the part did not load")
	}

	// The actions' own actions are pinned by SHA, at ci.yml's pins.
	uses := regexp.MustCompile(`(?m)^\s+- uses: ([^@\s]+)@(\S+)`)
	ci := map[string]string{}
	for _, m := range uses.FindAllStringSubmatch(readWorkflow(t, "ci.yml"), -1) {
		ci[m[1]] = m[2]
	}
	sha := regexp.MustCompile(`^[0-9a-f]{40}$`)
	for name, a := range actions {
		for _, m := range uses.FindAllStringSubmatch(a, -1) {
			if !sha.MatchString(m[2]) {
				t.Errorf(".github/actions/%s: %s is not pinned by SHA: %s", name, m[1], m[2])
			}
			if want, ok := ci[m[1]]; ok && want != m[2] {
				t.Errorf(".github/actions/%s: %s is pinned at %s; ci.yml pins %s", name, m[1], m[2], want)
			}
		}
	}

	files := make([]string, 0, len(alloyDBImagesWorkflows))
	for f := range alloyDBImagesWorkflows {
		files = append(files, f)
	}
	sort.Strings(files)
	for _, file := range files {
		t.Run(file, func(t *testing.T) {
			checkAlloyDBImagesWorkflow(t, file, alloyDBImagesWorkflows[file], loadMajors)
		})
	}

	_, jobs := workflowJobs(t, "ci.yml")
	for _, job := range []string{"alloydb-images", "alloydb-ext-images"} {
		if !regexp.MustCompile(`needs: \[[^\]]*\b` + job + `\b`).MatchString(jobs["ci-green"]) {
			t.Errorf("ci-green does not need %s", job)
		}
	}
}

// checkAlloyDBImagesWorkflow holds file's alloydb-ext-images and
// alloydb-images jobs, and its consumer job's parts, to
// TestAlloyDBImagesFailLoudly's rules.
func checkAlloyDBImagesWorkflow(t *testing.T, file, consumer string, loadMajors []string) {
	_, jobs := workflowJobs(t, file)
	images, ok := jobs["alloydb-images"]
	if !ok {
		t.Fatalf("%s has no alloydb-images job", file)
	}
	if strings.Contains(images, "continue-on-error") {
		t.Errorf("%s's alloydb-images has continue-on-error: a failed build would let the AlloyDB parts build the images past 15 minutes", file)
	}
	m := regexp.MustCompile(`major: \[([^\]]*)\]`).FindStringSubmatch(images)
	if m == nil {
		t.Fatalf("%s's alloydb-images has no matrix.major list", file)
	}
	var majors []string
	for _, v := range strings.Split(m[1], ",") {
		majors = append(majors, strings.Trim(strings.TrimSpace(v), `"`))
	}
	if !slices.Equal(loadMajors, majors) {
		t.Errorf("the load action requires versions %v; %s's alloydb-images builds %v", loadMajors, file, majors)
	}
	if !regexp.MustCompile(`- uses: \./\.github/actions/alloydb-images\n\s+with:\n\s+major: \$\{\{ matrix\.major \}\}\n`).MatchString(images) {
		t.Errorf("%s's alloydb-images does not run .github/actions/alloydb-images for its matrix.major", file)
	}

	// #2311: the extensions images are built in a job of their own, which
	// alloydb-images needs, loads and fails at once without, so each stays
	// well under 15 minutes.
	ext, ok := jobs["alloydb-ext-images"]
	if !ok {
		t.Fatalf("%s has no alloydb-ext-images job", file)
	}
	if strings.Contains(ext, "continue-on-error") {
		t.Errorf("%s's alloydb-ext-images has continue-on-error", file)
	}
	if em := regexp.MustCompile(`major: \[([^\]]*)\]`).FindStringSubmatch(ext); em == nil || em[1] != m[1] {
		t.Errorf("%s's alloydb-ext-images's matrix.major is not alloydb-images's %s", file, m[1])
	}
	if !regexp.MustCompile(`- uses: \./\.github/actions/alloydb-ext-images\n\s+with:\n\s+major: \$\{\{ matrix\.major \}\}\n`).MatchString(ext) {
		t.Errorf("%s's alloydb-ext-images does not run .github/actions/alloydb-ext-images for its matrix.major", file)
	}
	if !regexp.MustCompile(`needs: \[[^\]]*\balloydb-ext-images\b`).MatchString(images) || !strings.Contains(images, "!cancelled()") {
		t.Errorf("%s's alloydb-images does not need alloydb-ext-images, or does not run (to fail) when it failed", file)
	}
	if !regexp.MustCompile(`(?s)- name: Require the extensions images\n\s+if: needs\.alloydb-ext-images\.result != 'success'\n.*?::error.*?exit 1`).MatchString(images) ||
		strings.Index(images, "Require the extensions images") > strings.Index(images, "actions/checkout@") {
		t.Errorf("%s's alloydb-images does not fail at once, naming alloydb-ext-images, when that did not succeed", file)
	}

	compat := jobs[consumer]
	if compat == "" {
		t.Fatalf("%s has no %s job", file, consumer)
	}
	if !regexp.MustCompile(`needs: \[[^\]]*\balloydb-images\b`).MatchString(compat) {
		t.Errorf("%s's %s job does not need alloydb-images", file, consumer)
	}
	if !strings.Contains(compat, "needs.alloydb-images.result == 'failure'") || !strings.Contains(compat, "!cancelled()") {
		t.Errorf("%s's %s job does not run (to fail naming it) when alloydb-images failed", file, consumer)
	}
	req := regexp.MustCompile(`(?s)- name: Require AlloyDB's server images\n\s+if: \(([^\n]*)\) && needs\.alloydb-images\.result != 'success'\n.*?exit 1`)
	rm := req.FindStringSubmatch(compat)
	if rm == nil {
		t.Fatalf("%s's %s parts do not fail at once when alloydb-images did not succeed", file, consumer)
	}
	if step := rm[0]; !strings.Contains(step, "::error") || !strings.Contains(step, "alloydb-images") {
		t.Errorf("%s: the AlloyDB parts' failure does not name the alloydb-images job:\n%s", file, step)
	}
	if strings.Index(compat, "Require AlloyDB's server images") > strings.Index(compat, "actions/checkout@") {
		t.Errorf("%s: the AlloyDB parts check for alloydb-images after checking out, not at once", file)
	}
	// Every shard of the job whose instance serves AlloyDB loads the images,
	// and fails at once without them: sql's and sqlreplicas' instance is
	// alloydb's, and Landing 173's run 46579391478 timed out four of the
	// sql shard's AlloyDB browser tests while their instance built
	// PostgreSQL 18's images (about 7.5 minutes on a runner).
	requires := func(shard string) bool {
		for _, alt := range strings.Split(rm[1], "||") {
			alt = strings.TrimSpace(alt)
			if p, ok := strings.CutPrefix(alt, "startsWith(matrix.shard, '"); ok && strings.HasSuffix(p, "')") {
				if strings.HasPrefix(shard, strings.TrimSuffix(p, "')")) {
					return true
				}
			} else if p, ok := strings.CutPrefix(alt, "matrix.shard == '"); ok && strings.HasSuffix(p, "'") {
				if shard == strings.TrimSuffix(p, "'") {
					return true
				}
			} else {
				t.Fatalf("%s: Require AlloyDB's server images: an alternative this test does not read: %q", file, alt)
			}
		}
		return false
	}
	shards := consumerShards(t, file, jobs, consumer)
	// ci.yml's compat parts are three jobs, compat, compat-b and compat-c,
	// the others the first by alias with matrices of their own (GitHub's
	// 256-job cap).
	for _, suffix := range []string{"-b", "-c"} {
		if _, ok := jobs[consumer+suffix]; ok {
			shards = append(shards, consumerShards(t, file, jobs, consumer+suffix)...)
		}
	}
	for _, shard := range shards {
		if got, serves := requires(shard), servesAlloyDB(t, shard); got != serves {
			t.Errorf("%s: shard %s: its instance serves AlloyDB: %v; Require AlloyDB's server images covers it: %v", file, shard, serves, got)
		}
	}
	if !strings.Contains(compat, `case ",$SERVICES," in *,alloydb,*) true`) || !strings.Contains(compat, `echo "alloydb=$alloydb"`) {
		t.Errorf("%s's %s part step does not set steps.part.outputs.alloydb from the shard's SERVICES", file, consumer)
	}
	// #2621: the versions are the part's tests' (compat_part_alloydb_majors
	// over its items), not all five.
	if !regexp.MustCompile(`alloydb_majors=\$\(compat_part_alloydb_majors "\$d/[a-z-]+"\)`).MatchString(compat) || !strings.Contains(compat, `echo "alloydb_majors=$alloydb_majors"`) {
		t.Errorf("%s's %s part step does not set steps.part.outputs.alloydb_majors from compat_part_alloydb_majors over the part's items", file, consumer)
	}
	if !regexp.MustCompile(`- name: Load AlloyDB's server images\n\s+if: steps\.part\.outputs\.alloydb == 'true'(?: && env\.COMPAT_REFUSED != '1')?\n\s+uses: \./\.github/actions/load-alloydb-images\n\s+with:\n\s+majors: \$\{\{ steps\.part\.outputs\.alloydb_majors \}\}\n`).MatchString(compat) {
		t.Errorf("%s's %s parts do not load the AlloyDB images (.github/actions/load-alloydb-images) of the part's versions (steps.part.outputs.alloydb_majors), gated on steps.part.outputs.alloydb (every part whose instance serves AlloyDB)", file, consumer)
	}
	if regexp.MustCompile(`(?s)- name: Load AlloyDB's server images\n(?:\s+[a-z-]+: [^\n]*\n)*?\s+continue-on-error`).MatchString(compat) {
		t.Errorf("%s: the AlloyDB images' load has continue-on-error", file)
	}
	if up := strings.Index(compat, "cloudburrow up "); up < 0 || strings.Index(compat, "Load AlloyDB's server images") > up {
		t.Errorf("%s: the %s parts load the AlloyDB images after their instance starts", file, consumer)
	}
}

// servesAlloyDB reports whether shard's instance serves AlloyDB.
func servesAlloyDB(t *testing.T, shard string) bool {
	t.Helper()
	return slices.Contains(strings.Split(compatShard(t, shard)["SERVICES"], ","), "alloydb")
}

// consumerShards returns the shards of job's matrix: the producing job's
// compat_matrix call (every shard when it names none).
func consumerShards(t *testing.T, file string, jobs map[string]string, job string) []string {
	t.Helper()
	m := regexp.MustCompile(`matrix: \$\{\{ fromJSON\(needs\.([a-z0-9-]+)\.outputs\.([a-z0-9_-]+)\) \}\}`).FindStringSubmatch(jobs[job])
	if m == nil {
		t.Fatalf("%s's %s job's matrix is not a job's output", file, job)
	}
	producer := jobs[m[1]]
	o := regexp.MustCompile(`\b` + regexp.QuoteMeta(m[2]) + `: \$\{\{ steps\.[a-z0-9_-]+\.outputs\.([a-z0-9_-]+) \}\}`).FindStringSubmatch(producer)
	if o == nil {
		t.Fatalf("%s's %s job has no output %s", file, m[1], m[2])
	}
	c := regexp.MustCompile(`\b` + regexp.QuoteMeta(o[1]) + `=\$\(compat_matrix([a-z0-9 ]*)\)`).FindStringSubmatch(producer)
	if c == nil {
		t.Fatalf("%s's %s job's %s output is not a compat_matrix", file, m[1], m[2])
	}
	if shards := strings.Fields(c[1]); len(shards) > 0 {
		return shards
	}
	return strings.Fields(compatShard(t, "")["COMPAT_SHARDS"])
}

// TestEveryAlloyDBWorkflowLoadsTheImages: every workflow that starts an
// instance serving AlloyDB (a compat_matrix or compat_shard of a shard
// whose SERVICES include alloydb, or --services naming it) is one
// TestAlloyDBImagesFailLoudly checks, so none of its parts builds the
// images itself (nightly-sql-ephemeral.yml's sql, sqlreplicas and alloydb
// parts did until Landing 175). scripts/verify-local.sh, which runs the
// same shards on a developer's machine, builds them once before the
// first such shard rather than in every shard's instance.
func TestEveryAlloyDBWorkflowLoadsTheImages(t *testing.T) {
	entries, err := os.ReadDir(workflowsDir)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Fields(compatShard(t, "")["COMPAT_SHARDS"])
	matrix := regexp.MustCompile(`compat_matrix([a-z0-9 ]*)\)`)
	shard := regexp.MustCompile(`compat_shard ([a-z0-9]+)\b`)
	services := regexp.MustCompile(`--services[ =]"?([a-z0-9,-]+)`)
	served := map[string]bool{}
	serves := func(s string) bool {
		v, ok := served[s]
		if !ok {
			v = servesAlloyDB(t, s)
			served[s] = v
		}
		return v
	}
	seen := map[string]bool{}
	for _, e := range entries {
		file := e.Name()
		if e.IsDir() || !(strings.HasSuffix(file, ".yml") || strings.HasSuffix(file, ".yaml")) {
			continue
		}
		_, jobs := workflowJobs(t, file)
		body := ""
		for _, j := range jobs {
			body += j
		}
		var why []string
		for _, m := range matrix.FindAllStringSubmatch(body, -1) {
			shards := strings.Fields(m[1])
			if len(shards) == 0 {
				shards = all
			}
			for _, s := range shards {
				if serves(s) {
					why = append(why, "compat_matrix's "+s)
				}
			}
		}
		for _, m := range shard.FindAllStringSubmatch(body, -1) {
			if serves(m[1]) {
				why = append(why, "compat_shard "+m[1])
			}
		}
		for _, m := range services.FindAllStringSubmatch(body, -1) {
			if slices.Contains(strings.Split(m[1], ","), "alloydb") {
				why = append(why, "--services "+m[1])
			}
		}
		if len(why) == 0 {
			continue
		}
		seen[file] = true
		if _, ok := alloyDBImagesWorkflows[file]; !ok {
			t.Errorf("%s starts instances serving AlloyDB (%s) but does not load alloydb-images' images: add its alloydb-ext-images and alloydb-images jobs and .github/actions/load-alloydb-images, and list it in alloyDBImagesWorkflows", file, strings.Join(slices.Compact(why), ", "))
		}
	}
	for file := range alloyDBImagesWorkflows {
		if !seen[file] {
			t.Errorf("alloyDBImagesWorkflows lists %s, which starts no instance serving AlloyDB", file)
		}
	}

	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "verify-local.sh"))
	if err != nil {
		t.Fatal(err)
	}
	v := string(raw)
	build := strings.Index(v, "\n  go run ./tools/alloydbimages ")
	if build < 0 {
		t.Fatal("scripts/verify-local.sh does not build AlloyDB's server images with tools/alloydbimages")
	}
	if loop := strings.Index(v, "\n  run_shard \"$s\"\n"); loop < 0 || loop < build {
		t.Error("scripts/verify-local.sh builds AlloyDB's server images after running the shards, not before")
	}
	for _, want := range []string{
		`(compat_shard "$s" >/dev/null 2>&1 && case ",$SERVICES," in *,alloydb,*) true ;; *) false ;; esac)`,
		// Every stage: RDKit's libraries (#2315) and each version's
		// extensions, PostGIS and plv8 and rdkit images.
		`go run ./tools/alloydbimages -stage all > "$LOGS/alloydb-images.log" 2>&1 ||`,
	} {
		if !strings.Contains(v, want) {
			t.Errorf("scripts/verify-local.sh does not contain %q", want)
		}
	}
	if !regexp.MustCompile(`go run \./tools/alloydbimages -stage all > "\$LOGS/alloydb-images\.log" 2>&1 \|\|\n\s+\{[^\n]*exit 1; \}`).MatchString(v) {
		t.Error("scripts/verify-local.sh does not stop when AlloyDB's server images fail to build")
	}
}

// TestAlloyDBImagesBuildPgAudit3331: tools/alloydbimages builds each
// version's pgAudit image over its plv8 and rdkit image, as the CLI does
// over the image its servers run, and saves it with the others, so CI's
// AlloyDB parts (CLOUDBURROW_ALLOYDB_PREBUILT_IMAGES) load it rather than
// build it from Alpine's packages and pgAudit's GitHub release at test
// time (#3331: main run 50855942941's alloydbmetrics 7/8 failed both
// pgAudit tests when apk add found no packages); and the CLI, with the
// variable set, looks for it in Docker instead of building it.
func TestAlloyDBImagesBuildPgAudit3331(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "tools", "alloydbimages", "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	tool := string(raw)
	for _, want := range []string{
		"components.AlloyDBPgAuditBuildFrom(v, chem)",
		"build(ctx, audit, args, components.PgAuditDockerfile)",
		"tags = append(tags, gis, chem, audit)",
	} {
		if !strings.Contains(tool, want) {
			t.Errorf("tools/alloydbimages does not contain %q: CI's AlloyDB parts would build the pgAudit image at test time", want)
		}
	}
	raw, err = os.ReadFile(filepath.Join("..", "..", "cmd", "cloudburrow", "alloydb.go"))
	if err != nil {
		t.Fatal(err)
	}
	cli := string(raw)
	for _, want := range []string{
		"if e.prebuilt {\n\t\t\t\treturn e.pgauditPrebuilt(ctx, version)",
		"components.AlloyDBPgAuditBuildFrom(version, e.baseImage(version))",
	} {
		if !strings.Contains(cli, want) {
			t.Errorf("cmd/cloudburrow/alloydb.go does not contain %q: with %s the CLI would build the pgAudit image", want, "CLOUDBURROW_ALLOYDB_PREBUILT_IMAGES")
		}
	}
}

// TestAlloyDBImagesBuildML3335: tools/alloydbimages builds each version's
// google_ml_integration images, over its plv8 and rdkit image and over its
// pgAudit image, as the CLI does over the image its servers run, and saves
// them with the others, so CI's AlloyDB parts
// (CLOUDBURROW_ALLOYDB_PREBUILT_IMAGES) load them rather than build them
// from Alpine's packages at test time (#3335: a failed build was only
// logged, and the ML tests failed "not available" naming no cause); and
// the CLI, with the variable set, looks for them in Docker instead of
// building them, and fails a start when one cannot be had.
func TestAlloyDBImagesBuildML3335(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "tools", "alloydbimages", "main.go"))
	if err != nil {
		t.Fatal(err)
	}
	tool := string(raw)
	for _, want := range []string{
		"for _, base := range []string{chem, audit} {",
		"components.AlloyDBMLBuild(v, base)",
		"buildContext(ctx, ml, args, components.AlloyDBMLContext)",
		"tags = append(tags, ml)",
	} {
		if !strings.Contains(tool, want) {
			t.Errorf("tools/alloydbimages does not contain %q: CI's AlloyDB parts would build the google_ml_integration images at test time", want)
		}
	}
	raw, err = os.ReadFile(filepath.Join("..", "..", "cmd", "cloudburrow", "alloydbml.go"))
	if err != nil {
		t.Fatal(err)
	}
	cli := string(raw)
	for _, want := range []string{
		"if e.prebuilt {\n\t\t\t\treturn e.mlPrebuilt(ctx, version, base)",
		"components.AlloyDBMLBuild(version, base)",
		"apierror.FailedPrecondition(\"google_ml_integration: the image of %s: %v\"",
	} {
		if !strings.Contains(cli, want) {
			t.Errorf("cmd/cloudburrow/alloydbml.go does not contain %q: with %s the CLI would build the google_ml_integration image, or start a server without it", want, "CLOUDBURROW_ALLOYDB_PREBUILT_IMAGES")
		}
	}
	raw, err = os.ReadFile(filepath.Join("..", "..", "cmd", "cloudburrow", "alloydb.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "if err := e.ensureML(ctx, spec); err != nil {\n\t\t\treturn err") {
		t.Error("cmd/cloudburrow/alloydb.go's Start does not fail when the google_ml_integration image cannot be had (#3335)")
	}
}
