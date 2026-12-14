package repo

import (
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
		src := string(b)
		_, lockErr := os.Stat(filepath.Join(dir, "maven-checksums.sha256"))
		uses := mavenHostRe.MatchString(src) || regexp.MustCompile(`\bmvn\b`).MatchString(src)
		if !uses {
			if lockErr == nil {
				t.Errorf("%s has a maven-checksums.sha256 but its Dockerfile fetches nothing from Maven", name)
			}
			continue
		}
		mavenImages++
		if lockErr != nil {
			t.Errorf("%s's Dockerfile fetches from Maven, and it has no maven-checksums.sha256 for maven-downloads.sh to fetch once a pin", name)
		}
		if !strings.Contains(src, "\nFROM scratch AS maven-downloads\n") {
			t.Errorf("%s's Dockerfile has no empty maven-downloads stage (FROM scratch AS maven-downloads) for CI's copy of its Maven downloads", name)
		}
		for _, run := range dockerRuns(src) {
			if !mavenHostRe.MatchString(run) && !regexp.MustCompile(`\bmvn -B\b`).MatchString(run) {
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
			} else if !strings.Contains(run, "if [ -d /downloads/m2 ]; then mkdir -p /root/.m2 && cp -R /downloads/m2 /root/.m2/repository; fi") {
				t.Errorf("%s's Dockerfile runs mvn without seeding its local repository from maven-downloads:\n%s", name, run)
			}
		}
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
		`if: steps.fetch.outputs.complete == 'true' && github.ref == 'refs/heads/main'`,
		`name: ${{ steps.key.outputs.name }}`,
	} {
		if !strings.Contains(string(act), want) {
			t.Errorf(".github/actions/maven-downloads does not contain %q", want)
		}
	}
	if strings.Contains(string(act), "actions/cache") {
		t.Error(".github/actions/maven-downloads uses the Actions cache, which has no room for it (docs/ci.md, \"The Actions cache budget\"); carry the files as artifacts")
	}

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
