package repo

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// No CI job asks Maven Central for a pinned file more than once a pin
// (#2907). Main run 49198198654 lost the alloydbconnectors test image (and
// six compat parts with it) to Maven Central's 429s on the Maven release,
// and the iam shard's instance images to a prefetch whose Kafka Connect jar
// requests Maven Central never answered. So:
//
//   - each test image whose build fetches from Maven Central (the Maven
//     release, or mvn's jars) takes those files from its Dockerfile's
//     maven-downloads stage, which CI fills (test-image.sh build,
//     MAVEN_DOWNLOADS) from .github/actions/maven-downloads: an earlier main
//     run's artifact, checked against the same pins;
//   - each instance-images job fetches an earlier main run's Kafka Connect
//     plugin downloads before its prefetch, and ci.yml's managedkafka shard
//     keeps them for the next runs;
//   - no other workflow step names a Maven Central host, but the nightly's
//     spark-jars job, which carries its jars from night to night the same
//     way.

// mavenHostRe matches a download from Maven Central or Apache's archives.
var mavenHostRe = regexp.MustCompile(`https?://(repo1\.maven\.org|repo\.maven\.apache\.org|central\.maven\.org|maven\.apache\.org|archive\.apache\.org|dlcdn\.apache\.org|downloads\.apache\.org)/`)

// mavenSharedJobs are the jobs that may fetch from Maven Central in a
// step, each because it is the shared path: it fetches once a pin and
// carries what it fetched from run to run.
var mavenSharedJobs = map[string][]string{
	"nightly-sql-ephemeral.yml": {"spark-jars"},
}

type mdStep struct {
	ID   string            `yaml:"id"`
	Name string            `yaml:"name"`
	If   string            `yaml:"if"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	Env  map[string]string `yaml:"env"`
	With map[string]any    `yaml:"with"`
}

type mdJob struct {
	Permissions map[string]string `yaml:"permissions"`
	Strategy    struct {
		Matrix yaml.Node `yaml:"matrix"`
	} `yaml:"strategy"`
	Steps []mdStep `yaml:"steps"`
}

func TestNoJobFetchesFromMavenCentralBeyondItsCache(t *testing.T) {
	root := repoRoot(t)

	// The test images: every Maven fetch goes through maven-downloads.
	out, err := exec.Command("bash", filepath.Join(root, ".github", "scripts", "test-image.sh"), "names").Output()
	if err != nil {
		t.Fatalf("test-image.sh names: %v", err)
	}
	pins, err := exec.Command("bash", filepath.Join(root, ".github", "scripts", "maven-downloads.sh"), "pins").Output()
	if err != nil {
		t.Fatalf("maven-downloads.sh pins: %v", err)
	}
	pin := strings.Fields(string(pins))
	if len(pin) != 3 {
		t.Fatalf("maven-downloads.sh pins = %q; want the archive, its SHA-512 and its SHA-256", pins)
	}
	mavenImages := 0
	for _, name := range strings.Fields(string(out)) {
		dir := filepath.Join(root, "test", "compat", "testdata", name)
		b, err := os.ReadFile(filepath.Join(dir, "Dockerfile"))
		if err != nil {
			t.Fatal(err)
		}
		if !checkMavenDockerfile(t, name, dir, string(b), pin) {
			continue
		}
		mavenImages++
	}
	if mavenImages == 0 {
		t.Error("no test image fetches from Maven: the check above would check nothing")
	}

	// test-image.sh hands MAVEN_DOWNLOADS to the build.
	sh, err := os.ReadFile(filepath.Join(root, ".github", "scripts", "test-image.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`ctx=(--build-context "maven-downloads=$MAVEN_DOWNLOADS")`,
		`docker build --progress=plain ${ctx[@]+"${ctx[@]}"} -t "$image"`,
	} {
		if !strings.Contains(string(sh), want) {
			t.Errorf("test-image.sh build does not give the build its maven-downloads context: no %q", want)
		}
	}

	// The action: an earlier main run's copy, the gaps from Maven Central,
	// MAVEN_DOWNLOADS, and a fresh copy from main only.
	act, err := os.ReadFile(filepath.Join(root, ".github", "actions", "maven-downloads", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`bash .github/scripts/fetch-artifact.sh --from-main "$dir" "$NAME"`,
		`bash .github/scripts/maven-downloads.sh fetch "$IMAGE" "$dir"`,
		`echo "MAVEN_DOWNLOADS=$dir" >> "$GITHUB_ENV"`,
		`if: inputs.keep == 'true' && steps.fetch.outputs.complete == 'true' && github.ref == 'refs/heads/main'`,
		`echo "MAVEN_DOWNLOADS_${IMAGE^^}=$dir" >> "$GITHUB_ENV"`,
		`name: ${{ steps.key.outputs.name }}`,
	} {
		if !strings.Contains(string(act), want) {
			t.Errorf(".github/actions/maven-downloads does not contain %q", want)
		}
	}
	if strings.Contains(string(act), "actions/cache") {
		t.Error(".github/actions/maven-downloads uses the Actions cache, which has no room for it (docs/ci.md, \"The Actions cache budget\"); carry the files as artifacts")
	}

	// The fixture images the compat tests build themselves (#2916).
	checkMavenFixtures(t, root, strings.Fields(string(out)), pin)

	// The workflows.
	for _, file := range []string{"ci.yml", "nightly-sql-ephemeral.yml"} {
		var wf struct {
			Jobs map[string]mdJob `yaml:"jobs"`
		}
		if err := yaml.Unmarshal([]byte(readWorkflow(t, file)), &wf); err != nil {
			t.Fatal(err)
		}
		builds, prefetches := 0, 0
		for name, j := range wf.Jobs {
			downloads, kafka := -1, -1
			for i, s := range j.Steps {
				if s.Uses == "./.github/actions/maven-downloads" && s.With["image"] == "${{ matrix.image }}" {
					downloads = i
				}
				if strings.Contains(s.Run, ".github/scripts/kafka-connect-downloads.sh \"$SHARD\" \"$RUNNER_TEMP/cb/cache/kafka-connect-plugins\"") &&
					s.ID == "kafka" && strings.Contains(s.Run, `"$GITHUB_OUTPUT"`) {
					kafka = i
				}
				if strings.Contains(s.Run, "test-image.sh build") {
					builds++
					if downloads < 0 || downloads > i {
						t.Errorf("%s's %s builds a test image before (or without) .github/actions/maven-downloads (image: ${{ matrix.image }}): its build would ask Maven Central for every file again", file, name)
					}
				}
				// The instance-images jobs' prefetch; a compat part's own
				// prefetch finds the plugins in that job's artifact.
				if name == "instance-images" && strings.Contains(s.Run, "cloudburrow prefetch") {
					prefetches++
					if kafka < 0 {
						t.Errorf("%s's %s runs cloudburrow prefetch without first fetching an earlier main run's Kafka Connect plugin downloads (id kafka: .github/scripts/kafka-connect-downloads.sh \"$SHARD\" \"$RUNNER_TEMP/cb/cache/kafka-connect-plugins\" | tee -a \"$GITHUB_OUTPUT\")", file, name)
					}
				}
				if mavenHostRe.MatchString(s.Run) && !slices.Contains(mavenSharedJobs[file], name) {
					t.Errorf("%s's %s step %q fetches from Maven Central or Apache's archive itself; fetch once a pin and carry it as an artifact, as .github/actions/maven-downloads does", file, name, s.Name)
				}
			}
			if (downloads >= 0 || kafka >= 0) && j.Permissions["actions"] != "read" {
				t.Errorf("%s's %s fetches an earlier main run's artifact without permissions actions: read", file, name)
			}
			if downloads >= 0 {
				var co []string
				for _, s := range j.Steps {
					if strings.HasPrefix(s.Uses, "actions/checkout@") {
						if sc, ok := s.With["sparse-checkout"].(string); ok {
							co = strings.Fields(sc)
						}
					}
				}
				for _, p := range []string{".github/actions/maven-downloads", ".github/scripts/fetch-artifact.sh", ".github/scripts/gh-api.sh", ".github/scripts/maven-downloads.sh"} {
					if co != nil && !slices.Contains(co, p) {
						t.Errorf("%s's %s's sparse checkout lacks %s, which .github/actions/maven-downloads runs", file, name, p)
					}
				}
			}
		}
		if builds == 0 || prefetches == 0 {
			t.Errorf("%s: %d test image builds and %d prefetches found; the checks above checked nothing", file, builds, prefetches)
		}
	}

	// ci.yml's managedkafka shard keeps the plugins for the next runs.
	ci := readWorkflow(t, "ci.yml")
	for _, want := range []string{
		"- if: steps.kafka.outputs.name != '' && matrix.shard == 'managedkafka' && github.ref == 'refs/heads/main'",
		"name: ${{ steps.kafka.outputs.name }}\n          path: ${{ runner.temp }}/cb/cache/kafka-connect-plugins",
	} {
		if !strings.Contains(ci, want) {
			t.Errorf("ci.yml's instance-images does not keep the Kafka Connect plugin downloads for the next runs: no %q", want)
		}
	}
}

// checkMavenDockerfile holds a Dockerfile (of the image or fixture name,
// in dir) that fetches from Maven Central to the maven-downloads pattern:
// a maven-checksums.sha256, an empty maven-downloads stage, every Maven
// step mounting it first, the Maven release taken from it and checked
// against maven-downloads.sh's pins, the local repository seeded from it,
// Maven's trusted checksums on (failing on a file the list lacks), and
// Maven's transfers logged (no -q: main run 49209574142's refusals said
// only "exit code: 1"). It reports whether the Dockerfile uses Maven.
func checkMavenDockerfile(t *testing.T, name, dir, src string, pin []string) bool {
	t.Helper()
	_, lockErr := os.Stat(filepath.Join(dir, "maven-checksums.sha256"))
	runs := dockerRuns(src)
	uses := false
	for _, run := range runs {
		if mavenHostRe.MatchString(run) || mvnRe.MatchString(run) {
			uses = true
		}
		if regexp.MustCompile(`\bgradle\b|gradlew`).MatchString(run) {
			t.Errorf("%s's Dockerfile runs Gradle, which no maven-downloads set covers:\n%s", name, run)
		}
	}
	if !uses {
		if lockErr == nil {
			t.Errorf("%s has a maven-checksums.sha256 but its Dockerfile fetches nothing from Maven", name)
		}
		return false
	}
	if lockErr != nil {
		t.Errorf("%s's Dockerfile fetches from Maven, and it has no maven-checksums.sha256 for maven-downloads.sh to fetch once a pin", name)
	}
	if !strings.Contains(src, "\nFROM scratch AS maven-downloads\n") {
		t.Errorf("%s's Dockerfile has no empty maven-downloads stage (FROM scratch AS maven-downloads) for CI's copy of its Maven downloads", name)
	}
	mavenConfig := ""
	if strings.Contains(src, "\nCOPY maven.config /java/.mvn/maven.config\n") {
		if b, err := os.ReadFile(filepath.Join(dir, "maven.config")); err == nil {
			mavenConfig = string(b)
		}
	}
	for _, run := range runs {
		if !mavenHostRe.MatchString(run) && !mvnRe.MatchString(run) {
			continue
		}
		if !strings.HasPrefix(run, "RUN --mount=type=bind,from=maven-downloads,target=/downloads ") {
			t.Errorf("%s's Dockerfile fetches from Maven Central in a step that does not mount the maven-downloads stage first:\n%s", name, run)
			continue
		}
		if mavenHostRe.MatchString(run) {
			if !strings.Contains(run, "if [ -f /downloads/"+pin[0]+" ]; then cp /downloads/"+pin[0]+" ") {
				t.Errorf("%s's Dockerfile downloads Maven without taking %s from maven-downloads first:\n%s", name, pin[0], run)
			}
			for _, sum := range []string{`echo "` + pin[1] + `  /tmp/maven.tar.gz" | sha512sum -c -`, `echo "` + pin[2] + `  /tmp/maven.tar.gz" | sha256sum -c -`} {
				if !strings.Contains(run, sum) {
					t.Errorf("%s's Dockerfile does not check Maven against maven-downloads.sh's pin: no %q", name, sum)
				}
			}
			if !strings.Contains(run, "--retry-max-time") {
				t.Errorf("%s's Dockerfile's Maven download has no --retry-max-time: curl's backoff gave up on Maven Central's 429s after 31 s (main run 49198198654)", name)
			}
			continue
		}
		seed := "if [ -d /downloads/m2 ]; then mkdir -p /root/.m2 && cp -R /downloads/m2 /root/.m2/repository; fi"
		if m := regexp.MustCompile(`-Dmaven\.repo\.local=(\S+)`).FindStringSubmatch(run); m != nil {
			seed = "if [ -d /downloads/m2 ]; then cp -R /downloads/m2 " + m[1] + "; fi"
		}
		if !strings.Contains(run, seed) {
			t.Errorf("%s's Dockerfile runs mvn without seeding its local repository from maven-downloads (%q):\n%s", name, seed, run)
		}
		for _, on := range []string{"trustedChecksums=true", "trustedChecksums.failIfMissing=true"} {
			if !strings.Contains(run, "-Daether.artifactResolver.postProcessor."+on) && !strings.Contains(mavenConfig, "-Daether.artifactResolver.postProcessor."+on+"\n") {
				t.Errorf("%s's Dockerfile runs mvn without %s (in the step, or in the maven.config it copies to /java/.mvn): the seeded files would go unchecked against maven-checksums.sha256", name, on)
			}
		}
		if regexp.MustCompile(`\bmvn\b[^&;|]* -q\b`).MatchString(run) {
			t.Errorf("%s's Dockerfile runs mvn -q, which hides the HTTP status of a refused download (main run 49209574142):\n%s", name, run)
		}
	}
	return true
}

// testsReaching is testsUsing, following every reference to a function of
// the package, not only calls: TestCloudAsset2366Packages reaches the
// package tools through invPackages, which it passes as a value.
func testsReaching(t *testing.T, dir string, re *regexp.Regexp) map[string]bool {
	t.Helper()
	fset := token.NewFileSet()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	uses := map[string]bool{}
	refs := map[string][]string{}
	var tests []string
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		af, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range af.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil || fd.Recv != nil {
				continue
			}
			name := fd.Name.Name
			body := string(src[fset.Position(fd.Body.Pos()).Offset:fset.Position(fd.Body.End()).Offset])
			if re.MatchString(body) {
				uses[name] = true
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if id, ok := n.(*ast.Ident); ok {
					refs[name] = append(refs[name], id.Name)
				}
				return true
			})
			if strings.HasPrefix(name, "Test") {
				tests = append(tests, name)
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for f, ids := range refs {
			if uses[f] {
				continue
			}
			for _, id := range ids {
				if uses[id] {
					uses[f], changed = true, true
					break
				}
			}
		}
	}
	out := map[string]bool{}
	for _, name := range tests {
		if uses[name] {
			out[name] = true
		}
	}
	return out
}

// mvnRe matches a Maven run in a Dockerfile step.
var mvnRe = regexp.MustCompile(`\bmvn -B\b`)

// checkMavenFixtures: every other Dockerfile under testdata/ and
// test/*/testdata/ (the fixtures compat tests build themselves, such as
// testdata/relayclients, which main run 49209574142 lost to Maven Central)
// that fetches from Maven follows the same pattern (checkMavenDockerfile);
// is in scripts/compat-shards.sh's COMPAT_MAVEN_FIXTURES, which ci.yml's
// maven-fixtures job keeps the downloads of; every compat function that
// docker-builds it passes mavenDownloadsArgs(<name>); its
// COMPAT_MAVEN_FIXTURE_TESTS_<name> is exactly the tests that build it
// (transitively); and every compat part with such a test fetches its
// downloads (.github/actions/maven-downloads, keep: "false") before its
// tests run.
func checkMavenFixtures(t *testing.T, root string, images []string, pin []string) {
	t.Helper()
	var fixtures []string
	dirs := map[string]string{}
	for _, top := range []string{"testdata", "test"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && (d.Name() == "node_modules" || d.Name() == ".git") {
				return filepath.SkipDir
			}
			if d.IsDir() || d.Name() != "Dockerfile" {
				return nil
			}
			rel, _ := filepath.Rel(root, p)
			if top == "test" && !strings.Contains(filepath.ToSlash(rel), "/testdata/") {
				return nil
			}
			dir := filepath.Dir(p)
			name := filepath.Base(dir)
			if filepath.Dir(dir) == filepath.Join(root, "test", "compat", "testdata") && slices.Contains(images, name) {
				return nil // a test image, checked above
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			if checkMavenDockerfile(t, filepath.ToSlash(filepath.Dir(rel)), dir, string(b), pin) {
				fixtures = append(fixtures, name)
				dirs[name], _ = filepath.Rel(root, dir)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// The poms compat tests resolve with Maven in a container they run
	// (#2918), and the compat functions that resolve each.
	runs := checkMavenRuns(t, root)
	for n := range runs {
		if slices.Contains(fixtures, n) {
			t.Errorf("%s is both a fixture image and a pom a test resolves with mavenCopyDependencies", n)
			continue
		}
		fixtures = append(fixtures, n)
		dirs[n] = filepath.Join("testdata", n)
	}
	slices.Sort(fixtures)
	listed := strings.Fields(compatShardsVar(t, "COMPAT_MAVEN_FIXTURES"))
	if got := slices.Sorted(slices.Values(listed)); !slices.Equal(got, fixtures) {
		t.Errorf("COMPAT_MAVEN_FIXTURES (scripts/compat-shards.sh) = %v; the fixtures whose Dockerfiles fetch from Maven are %v", listed, fixtures)
	}
	if len(fixtures) == 0 {
		t.Error("no fixture fetches from Maven: the checks below would check nothing")
	}
	for _, n := range fixtures {
		cmd := exec.Command("bash", filepath.Join(root, ".github", "scripts", "maven-downloads.sh"), "src", n)
		cmd.Dir = root
		got, err := cmd.Output()
		if err != nil || strings.TrimSpace(string(got)) != filepath.ToSlash(dirs[n]) {
			t.Errorf("maven-downloads.sh src %s = %q, %v; want %s", n, got, err, dirs[n])
		}
	}

	// The compat functions that build each fixture, and the tests that
	// reach them.
	compatDir := filepath.Join(root, "test", "compat")
	files, err := filepath.Glob(filepath.Join(compatDir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	builders := map[string][]string{}
	for n, calls := range runs {
		builders[n] = append(builders[n], calls...)
	}
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		af, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range af.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			body := string(src[fset.Position(fd.Body.Pos()).Offset:fset.Position(fd.Body.End()).Offset])
			if !strings.Contains(body, `"docker"`) || !strings.Contains(body, `"build"`) {
				continue
			}
			for _, n := range fixtures {
				if !strings.Contains(body, `"`+n+`"`) {
					continue
				}
				// A method is reached through its selector; testsUsing
				// follows plain calls.
				call := `\b` + fd.Name.Name + `\(`
				if fd.Recv != nil {
					call = `\.` + fd.Name.Name + `\(`
				}
				builders[n] = append(builders[n], call)
				if !strings.Contains(body, `mavenDownloadsArgs("`+n+`")`) {
					t.Errorf("%s (%s) builds the %s fixture without mavenDownloadsArgs(%q): in CI its Maven would fetch every file from Maven Central again (#2916)", fd.Name.Name, filepath.Base(f), n, n)
				}
			}
		}
	}
	testNames := compatTestNames(t)
	for _, n := range fixtures {
		if len(builders[n]) == 0 {
			t.Errorf("no compat function docker-builds the %s fixture", n)
			continue
		}
		users := testsReaching(t, compatDir, regexp.MustCompile(strings.Join(builders[n], "|")))
		if len(users) == 0 {
			t.Errorf("no compat test builds the %s fixture", n)
		}
		listed := regexp.MustCompile(compatShardsVar(t, "COMPAT_MAVEN_FIXTURE_TESTS_"+n))
		for name := range testNames {
			if users[name] != listed.MatchString(name) {
				t.Errorf("%s: builds the %s fixture %v, in COMPAT_MAVEN_FIXTURE_TESTS_%s %v (scripts/compat-shards.sh)", name, n, users[name], n, listed.MatchString(name))
			}
		}
	}

	// Where each fixture's tests run: ci.yml's compat parts, or the
	// nightly's dataflow parts (COMPAT_DATAFLOW_TESTS, which ci.yml leaves
	// to nightly-sql-ephemeral.yml).
	dataflow := regexp.MustCompile(compatShardsVar(t, "COMPAT_DATAFLOW_TESTS"))
	nightly := regexp.MustCompile(compatShardsVar(t, "COMPAT_NIGHTLY_TESTS"))
	var ciFixtures, dataflowFixtures []string
	for _, n := range fixtures {
		listed := regexp.MustCompile(compatShardsVar(t, "COMPAT_MAVEN_FIXTURE_TESTS_"+n))
		inCI, inDataflow := 0, 0
		for name := range testNames {
			if !listed.MatchString(name) {
				continue
			}
			switch {
			case dataflow.MatchString(name):
				inDataflow++
			case nightly.MatchString(name):
				t.Errorf("%s (the %s fixture's) runs in a nightly shard other than dataflow, whose parts do not fetch the fixtures' Maven downloads: fetch them there, and check it here", name, n)
			default:
				inCI++
			}
		}
		if inCI > 0 {
			ciFixtures = append(ciFixtures, n)
		}
		if inDataflow > 0 {
			dataflowFixtures = append(dataflowFixtures, n)
		}
	}

	// Each workflow's maven-fixtures job keeps its fixtures' sets, and each
	// of its parts with a test of one fetches it after choosing its tests.
	for _, wfc := range []struct {
		file     string
		fixtures []string
		jobs     []string
	}{
		{"ci.yml", ciFixtures, []string{"compat", "compat-b", "compat-c", "compat-retry"}},
		{"nightly-sql-ephemeral.yml", dataflowFixtures, []string{"dataflow"}},
	} {
		checkMavenFixtureJobs(t, wfc.file, wfc.fixtures, wfc.jobs)
	}
}

// checkMavenFixtureJobs: file's maven-fixtures job keeps exactly fixtures'
// Maven downloads (matrix.image), and each of jobs fetches each fixture's
// (.github/actions/maven-downloads, image: <name>, keep: "false") after its
// part step names the part's fixtures, when that names it.
func checkMavenFixtureJobs(t *testing.T, file string, fixtures, jobs []string) {
	t.Helper()
	var wf struct {
		Jobs map[string]struct {
			Permissions map[string]string `yaml:"permissions"`
			Strategy    struct {
				Matrix any `yaml:"matrix"`
			} `yaml:"strategy"`
			Steps []mdStep `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(readWorkflow(t, file)), &wf); err != nil {
		t.Fatal(err)
	}
	keeper, ok := wf.Jobs["maven-fixtures"]
	if !ok {
		t.Errorf("%s has no maven-fixtures job to keep the fixtures' Maven downloads (%v) for the next runs", file, fixtures)
		return
	}
	var kept []string
	if m, ok := keeper.Strategy.Matrix.(map[string]any); ok {
		if l, ok := m["image"].([]any); ok {
			for _, v := range l {
				kept = append(kept, fmt.Sprint(v))
			}
		}
	}
	want := slices.Sorted(slices.Values(fixtures))
	if got := slices.Sorted(slices.Values(kept)); !slices.Equal(got, want) {
		t.Errorf("%s's maven-fixtures matrix.image = %v; want the fixtures whose tests run there, %v", file, kept, want)
	}
	for _, n := range fixtures {
		parts := 0
		for _, job := range jobs {
			j, ok := wf.Jobs[job]
			if !ok {
				t.Errorf("%s has no %s job", file, job)
				continue
			}
			part, fetch := -1, -1
			for i, s := range j.Steps {
				if s.ID == "part" && strings.Contains(s.Run, `echo "maven_fixtures=$(compat_part_maven_fixtures "$d/items")"`) {
					part = i
				}
				if s.Uses == "./.github/actions/maven-downloads" && s.With["image"] == n && s.With["keep"] == "false" &&
					// ci.yml's skips in a part refused at setup (#3364).
					strings.TrimSuffix(s.If, " && env.COMPAT_REFUSED != '1'") == "contains(format(' {0} ', steps.part.outputs.maven_fixtures), ' "+n+" ')" {
					fetch = i
				}
			}
			if part < 0 || fetch < part {
				t.Errorf("%s's %s does not fetch the %s fixture's Maven downloads (.github/actions/maven-downloads, image: %s, keep: \"false\", if its part's maven_fixtures names it) after choosing its tests", file, job, n, n)
				continue
			}
			if j.Permissions["actions"] != "read" {
				t.Errorf("%s's %s fetches an earlier main run's artifact without permissions actions: read", file, job)
			}
			parts++
		}
		if parts == 0 {
			t.Errorf("no %s job fetches the %s fixture's Maven downloads", file, n)
		}
	}
}

// mavenCentralRe matches a Maven Central host.
var mavenCentralRe = regexp.MustCompile(`https?://(repo1\.maven\.org|repo\.maven\.apache\.org|central\.maven\.org)/`)

// mavenCmdRe matches a Maven or Gradle command in a string.
var mavenCmdRe = regexp.MustCompile(`(^|[\s;&|(])(mvn|mvnw|\./mvnw|gradle|gradlew|\./gradlew)(\s|$)`)

// checkMavenRuns (#2918): no test code (the Go sources under test/, but
// test/repo's) runs Maven or Gradle in a container it docker-runs, or
// names a Maven Central URL, but through test/compat's
// mavenCopyDependencies, which mounts the fixture's Maven downloads
// read-only (mavenDownloadsMount, MAVEN_DOWNLOADS_<NAME>), seeds its local
// repository from them, turns on Maven's trusted checksums against the
// fixture's maven-checksums.sha256 and logs Maven's transfers (no -q). The
// nightly's Dataflow Java tests resolved Apache Beam's jars from Maven
// Central every night, outside the maven-downloads sets (buildBeamJava,
// beamExpansionService, and the PostgreSQL JDBC driver's download). It
// answers each fixture mavenCopyDependencies is called with (testdata/
// <name>, each checked here) and the calls that resolve it.
func checkMavenRuns(t *testing.T, root string) map[string][]string {
	t.Helper()
	fset := token.NewFileSet()
	runs := map[string][]string{}
	callRe := regexp.MustCompile(`\bmavenCopyDependencies\(t, ctx, "([a-z0-9]+)"`)
	helper := false
	err := filepath.WalkDir(filepath.Join(root, "test"), func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "node_modules" || d.Name() == "testdata" || p == filepath.Join(root, "test", "repo")) {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") {
			return nil
		}
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		af, err := parser.ParseFile(fset, p, src, 0)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		// Every literal, in a function or not (a const).
		ast.Inspect(af, func(n ast.Node) bool {
			if bl, ok := n.(*ast.BasicLit); ok && bl.Kind == token.STRING && mavenCentralRe.MatchString(bl.Value) {
				t.Errorf("%s:%d names Maven Central (%s): resolve the file with mavenCopyDependencies, from a fixture's pom and maven-checksums.sha256, which CI fetches once a pin (#2918)",
					rel, fset.Position(bl.Pos()).Line, bl.Value)
			}
			return true
		})
		for _, decl := range af.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			var lits []string
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if bl, ok := n.(*ast.BasicLit); ok && bl.Kind == token.STRING {
					lits = append(lits, strings.Trim(bl.Value, "\"`"))
				}
				return true
			})
			body := string(src[fset.Position(fd.Body.Pos()).Offset:fset.Position(fd.Body.End()).Offset])
			for _, m := range callRe.FindAllStringSubmatch(body, -1) {
				call := `\b` + fd.Name.Name + `\(`
				if fd.Recv != nil {
					call = `\.` + fd.Name.Name + `\(`
				}
				if !slices.Contains(runs[m[1]], call) {
					runs[m[1]] = append(runs[m[1]], call)
				}
			}
			mvn := false
			for _, l := range lits {
				if mavenCmdRe.MatchString(l) {
					mvn = true
				}
			}
			if !mvn || !slices.Contains(lits, "docker") || !slices.Contains(lits, "run") {
				continue
			}
			if fd.Name.Name != "mavenCopyDependencies" || filepath.Base(p) != "mavendownloads2916_test.go" {
				t.Errorf("%s (%s) runs Maven or Gradle in a container it docker-runs: resolve the pom with mavenCopyDependencies, which takes the fixture's Maven downloads (MAVEN_DOWNLOADS_<NAME>) and checks every file (#2918)", fd.Name.Name, rel)
				continue
			}
			helper = true
			script := strings.Join(lits, "")
			for _, want := range []string{
				"cp /w/maven.config /w/.mvn/maven.config",
				"cp /w/maven-checksums.sha256 /w/trusted/checksums.sha256",
				"if [ -d /downloads/m2 ]; then cp -R /downloads/m2/. /w/m2/; fi",
				"mvn -B -Dmaven.repo.local=/w/m2 ",
			} {
				if !strings.Contains(script, want) {
					t.Errorf("mavenCopyDependencies's Maven run does not %q: its fixture's Maven downloads would go unused or unchecked", want)
				}
			}
			if !strings.Contains(body, "mavenDownloadsMount(name)...") {
				t.Error("mavenCopyDependencies does not mount the fixture's Maven downloads (mavenDownloadsMount(name)...)")
			}
			if regexp.MustCompile(`\bmvn\b[^&;|]* -q\b`).MatchString(script) {
				t.Error("mavenCopyDependencies runs mvn -q, which hides the HTTP status of a refused download")
			}
			if regexp.MustCompile(`\bgradle`).MatchString(script) {
				t.Error("mavenCopyDependencies runs Gradle, which no maven-downloads set covers")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !helper {
		t.Error("test/compat has no mavenCopyDependencies running Maven in a container: the checks above checked nothing")
	}
	mount, err := os.ReadFile(filepath.Join(root, "test", "compat", "mavendownloads2916_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mount), `return []string{"-v", abs + ":/downloads:ro"}`) {
		t.Error(`mavenDownloadsMount does not mount MAVEN_DOWNLOADS_<NAME> read-only at /downloads (return []string{"-v", abs + ":/downloads:ro"})`)
	}
	for n := range runs {
		dir := filepath.Join(root, "testdata", n)
		for _, f := range []string{"pom.xml", "maven-checksums.sha256"} {
			if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
				t.Errorf("mavenCopyDependencies resolves testdata/%s, which has no %s", n, f)
			}
		}
		b, err := os.ReadFile(filepath.Join(dir, "maven.config"))
		if err != nil {
			t.Errorf("mavenCopyDependencies resolves testdata/%s, which has no maven.config to turn on Maven's trusted checksums", n)
			continue
		}
		for _, on := range []string{"trustedChecksums=true", "trustedChecksums.failIfMissing=true"} {
			if !strings.Contains(string(b), "-Daether.artifactResolver.postProcessor."+on+"\n") {
				t.Errorf("testdata/%s/maven.config lacks -Daether.artifactResolver.postProcessor.%s: the seeded files would go unchecked against maven-checksums.sha256", n, on)
			}
		}
		if !strings.Contains(string(b), "-Daether.trustedChecksumsSource.summaryFile.basedir=/w/trusted\n") {
			t.Errorf("testdata/%s/maven.config does not read the trusted checksums from /w/trusted, where mavenCopyDependencies puts maven-checksums.sha256", n)
		}
	}
	return runs
}

// dockerRuns are a Dockerfile's RUN instructions, each with its
// continuation lines joined.
func dockerRuns(src string) []string {
	var runs []string
	var cur []string
	for _, line := range strings.Split(src, "\n") {
		if cur == nil {
			if !strings.HasPrefix(line, "RUN ") {
				continue
			}
		}
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		cur = append(cur, strings.TrimSpace(strings.TrimSuffix(line, "\\")))
		if !strings.HasSuffix(line, "\\") {
			runs = append(runs, strings.Join(cur, " "))
			cur = nil
		}
	}
	return runs
}
