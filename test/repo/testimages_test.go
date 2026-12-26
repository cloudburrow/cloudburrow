package repo

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The compat tests' own Docker images (test/compat/testdata/<name>: the
// Cloud SQL PSC connectors, the AlloyDB connectors, egress and envdns) are
// built once a CI run, by ci.yml's and nightly-sql-ephemeral.yml's
// test-images job, and loaded by the compat parts that run a test of one;
// no test builds one in CI (#2806). Main run 49089741994's sqlreplicas 2/21
// built the PSC connectors' inside TestCloudSQLConnectorsPSCJavaPythonNode-
// MySQL2348, stalled after pip's downloads and was stopped at the build's 6
// minutes.

// testImageTag is the tag test/compat's prebuiltTestImage gives
// testdata/<name>'s image: the directory's regular files by name,
// "<name>\0<size>\0<bytes>", SHA-256, 12 hex digits.
func testImageTag(t *testing.T, root, name string) string {
	t.Helper()
	dir := filepath.Join(root, "test", "compat", "testdata", name)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if e.Type().IsRegular() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	sum := sha256.New()
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(sum, "%s\x00%d\x00", n, len(b))
		sum.Write(b)
	}
	return fmt.Sprintf("cloudburrow-compat-%s:%x", name, sum.Sum(nil)[:6])
}

// needsList is a job's needs, a list or one name.
type needsList []string

func (n *needsList) UnmarshalYAML(v *yaml.Node) error {
	if v.Kind == yaml.ScalarNode {
		*n = []string{v.Value}
		return nil
	}
	var l []string
	if err := v.Decode(&l); err != nil {
		return err
	}
	*n = l
	return nil
}

// TestTestImagesArePrebuiltAndLoaded: each workflow's test-images job
// builds every test image with .github/scripts/test-image.sh and uploads
// it, failing when one does not build; every compat part that runs a test
// of an image (and no other) loads it from that artifact before the suite,
// with no fallback; a test fails in CI rather than build one; the script's
// tags are the tests'; and the PSC connectors' Python and Node.js packages
// install from lockfiles with hashes.
func TestTestImagesArePrebuiltAndLoaded(t *testing.T) {
	root := repoRoot(t)
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("bash", append([]string{".github/scripts/test-image.sh"}, args...)...)
		cmd.Dir = root
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("test-image.sh %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	names := strings.Fields(run("names"))
	if len(names) == 0 {
		t.Fatal("test-image.sh names lists no image")
	}
	// The relayed images: only the nightly Dataflow and Spark jobs and
	// functions.yml run their tests, which do not require prebuilt images,
	// so prebuiltTestImage builds them there through gocage's build relay
	// (#3207); no test-images job builds them.
	relayed := strings.Fields(run("relayed"))
	for _, n := range relayed {
		if slices.Contains(names, n) {
			t.Errorf("test-image.sh lists %s in both names and relayed", n)
		}
	}
	if got := strings.Fields(compatShardsVar(t, "COMPAT_TEST_IMAGES")); !slices.Equal(got, names) {
		t.Errorf("COMPAT_TEST_IMAGES (scripts/compat-shards.sh) = %v; test-image.sh names %v", got, names)
	}

	// Every image a compat test builds goes through prebuiltTestImage, the
	// only caller of buildTestImage, which fails under
	// CLOUDBURROW_REQUIRE_PREBUILT_TEST_IMAGES before it builds; and each
	// image it is asked for is one test-image.sh builds. The browser tests
	// that run a test image have a prebuiltTestImage of their own, which
	// tags it alike and fails alike (#3207).
	compatDir := filepath.Join(root, "test", "compat")
	browserDir := filepath.Join(root, "test", "browser")
	files, err := filepath.Glob(filepath.Join(compatDir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	browserFiles, err := filepath.Glob(filepath.Join(browserDir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, browserFiles...)
	asked := map[string]bool{}
	askRe := regexp.MustCompile(`\bprebuiltTestImage\(ctx, t, "([a-z0-9]+)"\)`)
	definers := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src := string(b)
		if _, fn, ok := strings.Cut(src, "\nfunc prebuiltTestImage("); ok {
			definers++
			fn, _, _ = strings.Cut(fn, "\n}\n")
			for _, w := range []string{
				`if e.Type().IsRegular() {`,
				`fmt.Fprintf(sum, "%s\x00%d\x00", n, len(b))`,
				`image := fmt.Sprintf("cloudburrow-compat-%s:%x", name, sum.Sum(nil)[:6])`,
			} {
				if !strings.Contains(fn, w) {
					t.Errorf("%s's prebuiltTestImage no longer tags an image as test-image.sh does: %q is gone", filepath.Base(f), w)
				}
			}
			guard := strings.Index(fn, `if os.Getenv("CLOUDBURROW_REQUIRE_PREBUILT_TEST_IMAGES") != "" {`)
			fatal := strings.Index(fn, "t.Fatalf(")
			build := strings.Index(fn, `"build"`)
			if filepath.Base(f) == "imagebuild_test.go" {
				build = strings.Index(fn, "buildTestImage(ctx, t, image, src)")
			}
			if guard < 0 || build < 0 || !(guard < fatal && fatal < build) {
				t.Errorf("%s's prebuiltTestImage does not fail under CLOUDBURROW_REQUIRE_PREBUILT_TEST_IMAGES before it builds the image", filepath.Base(f))
			}
		}
		if filepath.Base(f) == "imagebuild_test.go" {
			if !strings.Contains(src, "\nfunc prebuiltTestImage(") {
				t.Fatal("imagebuild_test.go has no prebuiltTestImage")
			}
			src = strings.Replace(src, "buildTestImage(ctx, t, image, src)", "", 1)
			src = strings.Replace(src, "func buildTestImage(", "", 1)
		}
		if strings.Contains(src, "buildTestImage(") {
			t.Errorf("%s builds an image with buildTestImage itself; build it through prebuiltTestImage and test-image.sh, so CI builds it once a run (#2806)", filepath.Base(f))
		}
		for _, m := range askRe.FindAllStringSubmatch(src, -1) {
			asked[m[1]] = true
		}
	}
	if definers != 2 {
		t.Errorf("%d files define prebuiltTestImage; want test/compat's imagebuild_test.go and test/browser's", definers)
	}
	for _, n := range append(slices.Clone(names), relayed...) {
		if !asked[n] {
			t.Errorf("test-image.sh builds %s, which no compat or browser test asks prebuiltTestImage for", n)
		}
		delete(asked, n)
	}
	for n := range asked {
		t.Errorf("a compat test asks prebuiltTestImage for %s, which test-image.sh does not build", n)
	}

	// The script never builds on load, and tags each image as the test does.
	sh, err := os.ReadFile(filepath.Join(root, ".github", "scripts", "test-image.sh"))
	if err != nil {
		t.Fatal(err)
	}
	_, loadCase, _ := strings.Cut(string(sh), "\n  load)\n")
	loadCase, _, _ = strings.Cut(loadCase, ";;")
	if loadCase == "" || strings.Contains(loadCase, "build") || !strings.Contains(loadCase, "exit 1") {
		t.Errorf("test-image.sh load must fail, never build, when the image does not load:\n%s", loadCase)
	}
	for _, n := range names {
		if got, want := run("tag", n), testImageTag(t, root, n); got != want {
			t.Errorf("test-image.sh tag %s = %q; the test looks for %q", n, got, want)
		}
	}

	// compat_part_test_images: the images whose tests a part runs, each
	// list exactly the tests that ask for the image (through a helper too).
	testNames := compatTestNames(t)
	for n := range browserTestNames(t) {
		testNames[n] = true
	}
	using := func(n string) map[string]bool {
		re := regexp.MustCompile(regexp.QuoteMeta(`prebuiltTestImage(ctx, t, "` + n + `")`)) // a literal, which regexp finds fast
		u := testsUsing(t, compatDir, re)
		for name := range testsUsing(t, browserDir, re) {
			u[name] = true
		}
		return u
	}
	// A relayed image's tests run only where no part requires prebuilt
	// images: the nightly Dataflow and Spark jobs (COMPAT_NIGHTLY_TESTS)
	// and functions.yml (ci.yml's never-run list, the Functions builds).
	nightly := regexp.MustCompile(compatShardsVar(t, "COMPAT_NIGHTLY_TESTS"))
	neverRe := regexp.MustCompile(`(?m)^\s+never='([^']*)'`).FindStringSubmatch(readWorkflow(t, "ci.yml"))
	if neverRe == nil {
		t.Fatal("ci.yml has no never-run list (never='...')")
	}
	never := regexp.MustCompile(neverRe[1])
	for _, n := range relayed {
		u := using(n)
		if len(u) == 0 {
			t.Errorf("no compat test runs the relayed %s image", n)
		}
		for name := range u {
			if !nightly.MatchString(name) && !never.MatchString(name) {
				t.Errorf("%s runs the relayed %s image, but a compat part (which requires prebuilt images) runs it: move %s to test-image.sh's names", name, n, n)
			}
		}
	}
	users := map[string]map[string]bool{}
	for _, n := range names {
		users[n] = using(n)
		if len(users[n]) == 0 {
			t.Errorf("no compat test runs the %s image", n)
		}
		listed := regexp.MustCompile(compatShardsVar(t, "COMPAT_TEST_IMAGE_TESTS_"+n))
		for name := range testNames {
			if users[n][name] != listed.MatchString(name) {
				t.Errorf("%s: runs the %s image %v, in COMPAT_TEST_IMAGE_TESTS_%s %v (scripts/compat-shards.sh)", name, n, users[n][name], n, listed.MatchString(name))
			}
		}
	}
	script := filepath.Join(root, "scripts", "compat-shards.sh")
	// One shell reads the script once and answers for every part: a shell a
	// part, each reading it again, took over six minutes on a busy macOS
	// runner (run 51976378119).
	other := "c\tTestCloudSQLPSCAutoConnectionStatuses2348\nb\tTestCloudSQLConsole\n"
	type partCase struct {
		name, in string
		want     []string
	}
	cases := []partCase{{"no test", "", nil}, {"tests of no image", other, nil}}
	for name := range testNames {
		var want []string
		for _, n := range names {
			if users[n][name] {
				want = append(want, n)
			}
		}
		if want != nil {
			cases = append(cases, partCase{name, other + "c\t" + name + "\n", want})
		}
	}
	items := t.TempDir()
	args := []string{"-c", `set -eu; . "$1"; shift; for f; do compat_part_test_images "$f"; done`, "bash", script}
	for i, c := range cases {
		f := filepath.Join(items, strconv.Itoa(i))
		if err := os.WriteFile(f, []byte(c.in), 0o644); err != nil {
			t.Fatal(err)
		}
		args = append(args, f)
	}
	out, err := exec.Command("bash", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("compat_part_test_images: %v\n%s", err, out)
	}
	answers := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(answers) != len(cases) {
		t.Fatalf("compat_part_test_images answered %d lines for %d parts:\n%s", len(answers), len(cases), out)
	}
	for i, c := range cases {
		if got := strings.Fields(answers[i]); !slices.Equal(got, c.want) {
			t.Errorf("compat_part_test_images for a part with %s = %v; want %v", c.name, got, c.want)
		}
	}

	// The workflows: each builds every image once a run and loads them in
	// its compat parts.
	type step struct {
		ID              string            `yaml:"id"`
		Name            string            `yaml:"name"`
		If              string            `yaml:"if"`
		Uses            string            `yaml:"uses"`
		Run             string            `yaml:"run"`
		Env             map[string]string `yaml:"env"`
		With            map[string]any    `yaml:"with"`
		ContinueOnError any               `yaml:"continue-on-error"`
	}
	type job struct {
		Needs           needsList         `yaml:"needs"`
		If              string            `yaml:"if"`
		TimeoutMinutes  int               `yaml:"timeout-minutes"`
		ContinueOnError any               `yaml:"continue-on-error"`
		Env             map[string]string `yaml:"env"`
		Strategy        struct {
			Matrix yaml.Node `yaml:"matrix"`
		} `yaml:"strategy"`
		Steps []step `yaml:"steps"`
	}
	for _, w := range []struct {
		file   string
		parts  map[string]string // compat job: its suite step's name
		gate   string            // the job that fails the run when one fails
		gateIn bool
	}{
		{"ci.yml", map[string]string{
			"compat":   "Start an instance and run the compatibility suite",
			"compat-b": "Start an instance and run the compatibility suite",
			"compat-c": "Start an instance and run the compatibility suite",
		}, "ci-green", true},
		{"nightly-sql-ephemeral.yml", map[string]string{
			"sql-ephemeral": "Start an ephemeral instance and run the part's Cloud SQL tests",
		}, "", false},
	} {
		var wf struct {
			Jobs map[string]job `yaml:"jobs"`
		}
		text := readWorkflow(t, w.file)
		if err := yaml.Unmarshal([]byte(text), &wf); err != nil {
			t.Fatal(err)
		}
		build, ok := wf.Jobs["test-images"]
		if !ok {
			t.Errorf("%s has no test-images job", w.file)
			continue
		}
		var matrix struct {
			Image []string `yaml:"image"`
		}
		if err := build.Strategy.Matrix.Decode(&matrix); err != nil || !slices.Equal(matrix.Image, names) {
			t.Errorf("%s's test-images matrix.image = %v (%v); test-image.sh names %v", w.file, matrix.Image, err, names)
		}
		if build.ContinueOnError != nil || build.TimeoutMinutes < 1 || build.TimeoutMinutes > 15 {
			t.Errorf("%s's test-images: continue-on-error %v, timeout-minutes %d; want no continue-on-error and at most 15 minutes", w.file, build.ContinueOnError, build.TimeoutMinutes)
		}
		built, uploaded := false, false
		for _, s := range build.Steps {
			if s.ContinueOnError != nil {
				t.Errorf("%s's test-images step %q has continue-on-error: a failed build must fail the job", w.file, s.Name)
			}
			if strings.TrimSpace(s.Run) == `.github/scripts/test-image.sh build "$IMAGE" "$RUNNER_TEMP/test-images"` && s.Env["IMAGE"] == "${{ matrix.image }}" {
				built = true
			}
			if strings.HasPrefix(s.Uses, "actions/upload-artifact@") && s.With["name"] == "compat-test-image-${{ matrix.image }}" {
				uploaded = built && s.With["path"] == "${{ runner.temp }}/test-images" && s.With["if-no-files-found"] == "error"
			}
		}
		if !built || !uploaded {
			t.Errorf("%s's test-images does not build matrix.image with test-image.sh and then upload $RUNNER_TEMP/test-images as compat-test-image-<image> (if-no-files-found: error): built %v, uploaded %v", w.file, built, uploaded)
		}
		if n := strings.Count(text, "test-image.sh build"); n != 1 {
			t.Errorf("%s runs test-image.sh build %d times; want once, in the test-images job", w.file, n)
		}
		if w.gateIn && !slices.Contains(wf.Jobs[w.gate].Needs, "test-images") {
			t.Errorf("%s's %s does not need test-images: a failed build would not fail the run", w.file, w.gate)
		}
		for name, suiteName := range w.parts {
			j, ok := wf.Jobs[name]
			if !ok {
				t.Errorf("%s has no %s job", w.file, name)
				continue
			}
			if !slices.Contains(j.Needs, "test-images") {
				t.Errorf("%s's %s does not need test-images", w.file, name)
			}
			if !strings.Contains(j.If, "(needs.test-images.result == 'success' || needs.test-images.result == 'failure')") {
				t.Errorf("%s's %s does not run whatever test-images' result: a part with no test of a failed image would not run", w.file, name)
			}
			if j.Env["CLOUDBURROW_REQUIRE_PREBUILT_TEST_IMAGES"] != "1" {
				t.Errorf("%s's %s env does not set CLOUDBURROW_REQUIRE_PREBUILT_TEST_IMAGES: a test would build its image on the part's time", w.file, name)
			}
			part, load, suite := -1, -1, -1
			for i, s := range j.Steps {
				switch {
				case s.ID == "part":
					part = i
					if !strings.Contains(s.Run, `echo "test_images=$(compat_part_test_images "$d/items")"`) {
						t.Errorf("%s's %s part step does not output test_images from compat_part_test_images", w.file, name)
					}
				case strings.Contains(s.Run, "test-image.sh load"):
					load = i
					// And skips in a part already refused at setup (#3364).
					// ci.yml's also skips in a part already refused at setup
					// (#3364).
					if s.If != "steps.part.outputs.test_images != ''" && (w.file != "ci.yml" || s.If != "steps.part.outputs.test_images != '' && env.COMPAT_REFUSED != '1'") {
						t.Errorf("%s's %s step %q runs if %q; want steps.part.outputs.test_images != ''", w.file, name, s.Name, s.If)
					}
					if s.ContinueOnError != nil {
						t.Errorf("%s's %s step %q has continue-on-error: a part without its image must fail there", w.file, name, s.Name)
					}
					if s.Env["IMAGES"] != "${{ steps.part.outputs.test_images }}" {
						t.Errorf("%s's %s step %q does not load the part's images (IMAGES)", w.file, name, s.Name)
					}
					for _, want := range []string{
						`for n in "${images[@]}"; do artifacts+=("compat-test-image-$n"); done`,
						`.github/scripts/fetch-artifact.sh "$RUNNER_TEMP/test-images" "${artifacts[@]}"`,
						`for n in "${images[@]}"; do .github/scripts/test-image.sh load "$n" "$RUNNER_TEMP/test-images"; done`,
					} {
						if !strings.Contains(s.Run, want) {
							t.Errorf("%s's %s step %q does not run %q", w.file, name, s.Name, want)
						}
					}
					// The one || is a failed download's refusal (#3364), which
					// fails the step unless the part is to be retried: no
					// fallback.
					if strings.Contains(strings.Replace(s.Run, " || { scripts/compat-refusal.sh download-failed && exit 0; exit 1; }", "", 1), "||") || strings.Contains(s.Run, "test-image.sh build") {
						t.Errorf("%s's %s step %q has a fallback", w.file, name, s.Name)
					}
				case s.Name == suiteName:
					suite = i
				}
			}
			if part < 0 || load < 0 || suite < 0 || !(part < load && load < suite) {
				t.Errorf("%s's %s: the part step (%d), the images' load (%d) and the suite (%d) are not in that order", w.file, name, part, load, suite)
			}
		}
	}

	// Every image's Python and Node.js packages install from lockfiles
	// with every package's hash (#2806).
	checkTestImageLocks(t, filepath.Join(compatDir, "testdata"), names)
}

// testImageLocks is what each test image installs from a package
// registry; each is locked with hashes (#2806). Debian's packages come from
// the snapshot.debian.org pin (#2258), Go modules are checked against
// go.sum, and the downloaded binaries against their published checksums.
var testImageLocks = map[string]struct{ pip, npm, maven bool }{
	"sqlpscconnectors":  {pip: true, npm: true, maven: true},
	"alloydbconnectors": {pip: true, maven: true},
	"egress":            {pip: true, npm: true},
	"envdns":            {pip: true, npm: true, maven: true},
	// Docker Hub images pinned by digest, unchanged (#3203).
	"dmsmysql":    {},
	"dmspostgres": {},
	// Likewise (#3207; TestTestImagesAreNeverPulled3207).
	"xtrabackup80": {},
	"solr":         {},
	"curl":         {},
	// Go with no module requirements, on a distroless base (#3333).
	"predictor": {},
}

// testImageMavenConfig is each Maven image's maven.config: the resolver's
// trusted-checksums post-processor on, SHA-256, failing on any artifact
// that /java/trusted/checksums.sha256 (the image's maven-checksums.sha256)
// lacks.
var testImageMavenConfig = []string{
	"-Daether.artifactResolver.postProcessor.trustedChecksums=true",
	"-Daether.artifactResolver.postProcessor.trustedChecksums.checksumAlgorithms=SHA-256",
	"-Daether.artifactResolver.postProcessor.trustedChecksums.failIfMissing=true",
	"-Daether.trustedChecksumsSource.summaryFile=true",
	"-Daether.trustedChecksumsSource.summaryFile.basedir=/java/trusted",
	"-Daether.trustedChecksumsSource.summaryFile.originAware=false",
}

// checkTestImageLocks: each image in names installs its Python packages
// only from requirements.txt, every requirement pinned with sha256 hashes,
// under pip --require-hashes --no-deps --only-binary=:all:, and its Node.js
// packages only from package-lock.json, every package with a sha512
// integrity from registry.npmjs.org, under npm ci; egress and envdns, which
// share their first layers, have the same lockfiles.
func checkTestImageLocks(t *testing.T, testdata string, names []string) {
	t.Helper()
	var listed []string
	for n := range testImageLocks {
		listed = append(listed, n)
	}
	sort.Strings(listed)
	if want := slices.Sorted(slices.Values(names)); !slices.Equal(listed, want) {
		t.Errorf("testImageLocks lists %v; test-image.sh names %v: say what each image installs", listed, want)
	}
	pinned := regexp.MustCompile(`(?m)^([A-Za-z0-9._-]+)==\S+( ;[^\\]*)? \\\n(    --hash=sha256:[0-9a-f]{64}( \\)?\n)+`)
	reqLine := regexp.MustCompile(`(?m)^[A-Za-z0-9]`)
	pipRun := regexp.MustCompile(`pip3? install[^\n]*`)
	for _, name := range listed {
		want := testImageLocks[name]
		dir := filepath.Join(testdata, name)
		b, err := os.ReadFile(filepath.Join(dir, "Dockerfile"))
		if err != nil {
			t.Fatal(err)
		}
		dockerfile := string(b)
		// Every pip install is the locked one.
		for _, m := range pipRun.FindAllString(dockerfile, -1) {
			if !strings.Contains(m, "--require-hashes --no-deps --only-binary=:all:") {
				t.Errorf("%s's Dockerfile runs %q: every pip install takes --require-hashes --no-deps --only-binary=:all: and requirements.txt", name, m)
			}
		}
		if strings.Contains(dockerfile, "npm install") || strings.Contains(dockerfile, "npm i ") {
			t.Errorf("%s's Dockerfile runs npm install, which may resolve past package-lock.json; npm ci installs the lock", name)
		}
		if want.pip {
			for _, w := range []string{
				"COPY requirements.txt /py-requirements.txt",
				"pip install --no-cache-dir --require-hashes --no-deps --only-binary=:all:",
				"-r /py-requirements.txt",
			} {
				if !strings.Contains(dockerfile, w) {
					t.Errorf("%s's Dockerfile does not have %q", name, w)
				}
			}
			if _, err := os.Stat(filepath.Join(dir, "requirements.in")); err != nil {
				t.Errorf("%s: requirements.in, which requirements.txt is compiled from: %v", name, err)
			}
			reqs, err := os.ReadFile(filepath.Join(dir, "requirements.txt"))
			if err != nil {
				t.Errorf("%s: %v", name, err)
			} else if n, m := len(reqLine.FindAllString(string(reqs), -1)), len(pinned.FindAllString(string(reqs), -1)); m == 0 || n != m {
				t.Errorf("%s/requirements.txt: %d requirements, %d pinned with == and sha256 hashes; want every one", name, n, m)
			}
		} else if strings.Contains(dockerfile, "pip install") {
			t.Errorf("%s's Dockerfile installs Python packages; testImageLocks says it does not", name)
		}
		checkTestImageMavenLock(t, dir, name, dockerfile, want.maven)
		if !want.npm {
			if strings.Contains(dockerfile, "npm ") {
				t.Errorf("%s's Dockerfile runs npm; testImageLocks says it does not", name)
			}
			continue
		}
		for _, w := range []string{
			"COPY package.json package-lock.json /node/",
			"npm ci --omit=dev",
		} {
			if !strings.Contains(dockerfile, w) {
				t.Errorf("%s's Dockerfile does not have %q", name, w)
			}
		}
		var lock struct {
			LockfileVersion int `json:"lockfileVersion"`
			Packages        map[string]struct {
				Version   string `json:"version"`
				Resolved  string `json:"resolved"`
				Integrity string `json:"integrity"`
				Link      bool   `json:"link"`
			} `json:"packages"`
		}
		lockJSON, err := os.ReadFile(filepath.Join(dir, "package-lock.json"))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if err := json.Unmarshal(lockJSON, &lock); err != nil {
			t.Errorf("%s/package-lock.json: %v", name, err)
			continue
		}
		if lock.LockfileVersion < 3 || len(lock.Packages) < 2 {
			t.Errorf("%s/package-lock.json: lockfileVersion %d, %d packages", name, lock.LockfileVersion, len(lock.Packages))
		}
		for path, p := range lock.Packages {
			if path == "" || p.Link {
				continue
			}
			if !strings.HasPrefix(p.Integrity, "sha512-") || !strings.HasPrefix(p.Resolved, "https://registry.npmjs.org/") {
				t.Errorf("%s/package-lock.json: %s has integrity %q, resolved %q; want a sha512 integrity from registry.npmjs.org", name, path, p.Integrity, p.Resolved)
			}
		}
	}
	// envdns repeats egress's first steps word for word, so the two share
	// those layers; their lockfiles are the same too.
	for _, f := range []string{"requirements.in", "requirements.txt", "package.json", "package-lock.json"} {
		a, errA := os.ReadFile(filepath.Join(testdata, "egress", f))
		b, errB := os.ReadFile(filepath.Join(testdata, "envdns", f))
		if errA != nil || errB != nil || string(a) != string(b) {
			t.Errorf("egress/%s and envdns/%s differ (or are missing: %v, %v); keep them the same", f, f, errA, errB)
		}
	}
}

// checkTestImageMavenLock: an image that runs Maven runs Apache Maven 3.9,
// checked against Apache's SHA-512 (bookworm's Maven 3.8 cannot check
// against a list), only after maven.config and maven-checksums.sha256 are
// in place; maven.config is testImageMavenConfig; and maven-checksums.sha256
// has a SHA-256 for every dependency in pom.xml and for the dependency
// plugin.
func checkTestImageMavenLock(t *testing.T, dir, name, dockerfile string, want bool) {
	t.Helper()
	mvn := strings.Index(dockerfile, "mvn -B")
	if !want {
		if mvn >= 0 || strings.Contains(dockerfile, "maven") {
			t.Errorf("%s's Dockerfile runs Maven; testImageLocks says it does not", name)
		}
		return
	}
	aptMaven := regexp.MustCompile(`apt-get install[^\n]*(\\\n[^\n]*)*\bmaven\b`)
	if aptMaven.MatchString(dockerfile) {
		t.Errorf("%s's Dockerfile installs bookworm's maven package (3.8, which has no trusted checksums)", name)
	}
	// CI's copy from the maven-downloads context (#2907), otherwise Maven
	// Central and then Apache's archive; whichever came is checked against
	// the SHA-512 at once.
	fetch := regexp.MustCompile(`if \[ -f /downloads/(apache-maven-3\.9\.[0-9]+-bin\.tar\.gz) \]; then cp /downloads/apache-maven-3\.9\.[0-9]+-bin\.tar\.gz /tmp/maven\.tar\.gz; \\\n` +
		`    else for u in https://repo\.maven\.apache\.org/maven2/org/apache/maven/apache-maven/3\.9\.[0-9]+ \\\n` +
		`        https://archive\.apache\.org/dist/maven/maven-3/3\.9\.[0-9]+/binaries; do \\\n` +
		`      curl [^\n]*\\\n        -fsSLo /tmp/maven\.tar\.gz "\$u/apache-maven-3\.9\.[0-9]+-bin\.tar\.gz" && break; \\\n` +
		`    done; fi \\\n && echo "[0-9a-f]{128}  /tmp/maven\.tar\.gz" \| sha512sum -c - \\\n`)
	if !fetch.MatchString(dockerfile) {
		t.Errorf("%s's Dockerfile does not fetch Apache Maven 3.9 and check its SHA-512", name)
	}
	copies := []string{
		"COPY maven.config /java/.mvn/maven.config\n",
		"COPY maven-checksums.sha256 /java/trusted/checksums.sha256\n",
	}
	for _, c := range copies {
		if i := strings.Index(dockerfile, c); i < 0 || mvn < 0 || i > mvn {
			t.Errorf("%s's Dockerfile does not %q before it runs Maven", name, strings.TrimSpace(c))
		}
	}
	if len(regexp.MustCompile(`\bmvn\s+-`).FindAllString(dockerfile, -1)) != 1 || !strings.Contains(dockerfile, " && cd /java && for i in 1 2 3; do \\\n      timeout 120 mvn -B ") {
		t.Errorf("%s's Dockerfile runs Maven other than once, in /java (where .mvn/maven.config is)", name)
	}
	conf, err := os.ReadFile(filepath.Join(dir, "maven.config"))
	if err != nil {
		t.Errorf("%s: %v", name, err)
	} else if got := strings.Fields(string(conf)); !slices.Equal(got, testImageMavenConfig) {
		t.Errorf("%s/maven.config = %q; want %q", name, got, testImageMavenConfig)
	}
	sums, err := os.ReadFile(filepath.Join(dir, "maven-checksums.sha256"))
	if err != nil {
		t.Errorf("%s: %v", name, err)
		return
	}
	line := regexp.MustCompile(`^([0-9a-f]{64})  ([A-Za-z0-9._/-]+)$`)
	listed := map[string]bool{}
	for _, l := range strings.Split(strings.TrimRight(string(sums), "\n"), "\n") {
		m := line.FindStringSubmatch(l)
		if m == nil {
			t.Errorf("%s/maven-checksums.sha256: line %q is not <sha256>  <repository path>", name, l)
			continue
		}
		listed[m[2]] = true
	}
	pom, err := os.ReadFile(filepath.Join(dir, "pom.xml"))
	if err != nil {
		t.Fatal(err)
	}
	dep := regexp.MustCompile(`(?s)<dependency>\s*<groupId>([^<]+)</groupId>\s*<artifactId>([^<]+)</artifactId>\s*<version>([^<]+)</version>`)
	jars := [][]string{{"", "org.apache.maven.plugins", "maven-dependency-plugin", "3.8.1"}}
	jars = append(jars, dep.FindAllStringSubmatch(string(pom), -1)...)
	if len(jars) < 2 {
		t.Errorf("%s/pom.xml: no dependency found", name)
	}
	for _, j := range jars {
		p := fmt.Sprintf("%s/%s/%s/%s-%s.jar", strings.ReplaceAll(j[1], ".", "/"), j[2], j[3], j[2], j[3])
		if !listed[p] || !listed[strings.TrimSuffix(p, ".jar")+".pom"] {
			t.Errorf("%s/maven-checksums.sha256 lacks %s or its POM", name, p)
		}
	}
}
