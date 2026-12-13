package repo

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The Cloud SQL PSC connectors' test image (test/compat/testdata/
// sqlpscconnectors, #2348) is built once a CI run, by ci.yml's sqlpsc-image
// job, and loaded by the compat parts that run a test of it; no test
// builds it in CI (#2806). Main run 49089741994's sqlreplicas 2/21 built it
// inside TestCloudSQLConnectorsPSCJavaPythonNodeMySQL2348, stalled after
// pip's downloads and was stopped at the build's 6 minutes.

// sqlPSCImageTag is the tag test/compat's sqlPSCConnectorsRootFS gives the
// image: the directory's files by name, "<name>\0<size>\0<bytes>", SHA-256,
// 12 hex digits.
func sqlPSCImageTag(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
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
	return fmt.Sprintf("cloudburrow-compat-sqlpscconnectors:%x", sum.Sum(nil))[:len("cloudburrow-compat-sqlpscconnectors:")+12]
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

// TestSQLPSCImageIsPrebuiltAndLoaded: the sqlpsc-image job builds the image
// with .github/scripts/sqlpsc-image.sh and uploads it, failing when it does
// not build; every compat part that runs a test of it (and no other) loads
// it from that artifact before the suite, with no fallback; the test fails
// in CI rather than build it; and the script's tag is the test's.
func TestSQLPSCImageIsPrebuiltAndLoaded(t *testing.T) {
	root := repoRoot(t)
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
		Steps           []step            `yaml:"steps"`
	}
	var wf struct {
		Jobs map[string]job `yaml:"jobs"`
	}
	ciText := readWorkflow(t, "ci.yml")
	if err := yaml.Unmarshal([]byte(ciText), &wf); err != nil {
		t.Fatal(err)
	}

	// The job that builds it, once a run.
	build, ok := wf.Jobs["sqlpsc-image"]
	if !ok {
		t.Fatal("ci.yml has no sqlpsc-image job")
	}
	if build.ContinueOnError != nil || build.TimeoutMinutes < 1 || build.TimeoutMinutes > 15 {
		t.Errorf("sqlpsc-image: continue-on-error %v, timeout-minutes %d; want no continue-on-error and at most 15 minutes", build.ContinueOnError, build.TimeoutMinutes)
	}
	built, uploaded := false, false
	for _, s := range build.Steps {
		if s.ContinueOnError != nil {
			t.Errorf("sqlpsc-image's step %q has continue-on-error: a failed build must fail the job", s.Name)
		}
		if strings.TrimSpace(s.Run) == `.github/scripts/sqlpsc-image.sh build "$RUNNER_TEMP/sqlpsc-image"` {
			built = true
		}
		if strings.HasPrefix(s.Uses, "actions/upload-artifact@") && s.With["name"] == "compat-sqlpsc-image" {
			uploaded = built && s.With["path"] == "${{ runner.temp }}/sqlpsc-image" && s.With["if-no-files-found"] == "error"
		}
	}
	if !built || !uploaded {
		t.Errorf("sqlpsc-image does not build the image with sqlpsc-image.sh and then upload $RUNNER_TEMP/sqlpsc-image as compat-sqlpsc-image (if-no-files-found: error): built %v, uploaded %v", built, uploaded)
	}
	// Built nowhere else in the workflow.
	if n := strings.Count(ciText, "sqlpsc-image.sh build"); n != 1 {
		t.Errorf("ci.yml runs sqlpsc-image.sh build %d times; want once, in the sqlpsc-image job", n)
	}
	if !slices.Contains(wf.Jobs["ci-green"].Needs, "sqlpsc-image") {
		t.Error("ci-green does not need sqlpsc-image: a failed build would not fail the run")
	}

	// The parts that load it.
	for _, name := range []string{"compat", "compat-b"} {
		j, ok := wf.Jobs[name]
		if !ok {
			t.Fatalf("ci.yml has no %s job", name)
		}
		if !slices.Contains(j.Needs, "sqlpsc-image") {
			t.Errorf("%s does not need sqlpsc-image", name)
		}
		if j.Env["CLOUDBURROW_REQUIRE_PREBUILT_SQLPSC_IMAGE"] != "1" {
			t.Errorf("%s's env does not set CLOUDBURROW_REQUIRE_PREBUILT_SQLPSC_IMAGE: the test would build the image on the part's time", name)
		}
		part, load, suite := -1, -1, -1
		for i, s := range j.Steps {
			switch {
			case s.ID == "part":
				part = i
				if !strings.Contains(s.Run, `echo "sqlpsc=$(compat_part_sqlpsc "$d/items")"`) {
					t.Errorf("%s's part step does not output sqlpsc from compat_part_sqlpsc", name)
				}
			case strings.Contains(s.Run, "sqlpsc-image.sh load"):
				load = i
				if s.If != "steps.part.outputs.sqlpsc == 'true'" {
					t.Errorf("%s's step %q runs if %q; want steps.part.outputs.sqlpsc == 'true'", name, s.Name, s.If)
				}
				if s.ContinueOnError != nil {
					t.Errorf("%s's step %q has continue-on-error: a part without the image must fail there", name, s.Name)
				}
				if s.Env["RESULT"] != "${{ needs.sqlpsc-image.result }}" || !strings.Contains(s.Run, `if [ "$RESULT" != success ]; then`) {
					t.Errorf("%s's step %q does not fail when the sqlpsc-image job did not succeed", name, s.Name)
				}
				for _, want := range []string{
					`.github/scripts/fetch-artifact.sh "$RUNNER_TEMP/sqlpsc-image" compat-sqlpsc-image`,
					`.github/scripts/sqlpsc-image.sh load "$RUNNER_TEMP/sqlpsc-image"`,
				} {
					if !strings.Contains(s.Run, want) {
						t.Errorf("%s's step %q does not run %q", name, s.Name, want)
					}
				}
				if strings.Contains(s.Run, "||") {
					t.Errorf("%s's step %q has a fallback (||)", name, s.Name)
				}
			case s.Name == "Start an instance and run the compatibility suite":
				suite = i
			}
		}
		if part < 0 || load < 0 || suite < 0 || !(part < load && load < suite) {
			t.Errorf("%s: the part step (%d), the image's load (%d) and the suite (%d) are not in that order", name, part, load, suite)
		}
	}

	// The script never builds on load, and tags the image as the test does.
	sh, err := os.ReadFile(filepath.Join(root, ".github", "scripts", "sqlpsc-image.sh"))
	if err != nil {
		t.Fatal(err)
	}
	_, loadCase, _ := strings.Cut(string(sh), "\n  load)\n")
	loadCase, _, _ = strings.Cut(loadCase, ";;")
	if loadCase == "" || strings.Contains(loadCase, "build") || !strings.Contains(loadCase, "exit 1") {
		t.Errorf("sqlpsc-image.sh load must fail, never build, when the image does not load:\n%s", loadCase)
	}
	want := sqlPSCImageTag(t, filepath.Join(root, "test", "compat", "testdata", "sqlpscconnectors"))
	cmd := exec.Command("bash", ".github/scripts/sqlpsc-image.sh", "tag")
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sqlpsc-image.sh tag: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != want {
		t.Errorf("sqlpsc-image.sh tag = %q; the test looks for %q", got, want)
	}

	// The test: tags it so, and fails in CI rather than build it.
	src, err := os.ReadFile(filepath.Join(root, "test", "compat", "cloudsqlconnectorpsclangs2348_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	_, fn, ok := strings.Cut(string(src), "\nfunc sqlPSCConnectorsRootFS(")
	if !ok {
		t.Fatal("cloudsqlconnectorpsclangs2348_test.go has no sqlPSCConnectorsRootFS")
	}
	fn, _, _ = strings.Cut(fn, "\n}\n")
	for _, w := range []string{
		`fmt.Fprintf(sum, "%s\x00%d\x00", n, len(b))`,
		`image := fmt.Sprintf("cloudburrow-compat-sqlpscconnectors:%x", sum.Sum(nil))[:len("cloudburrow-compat-sqlpscconnectors:")+12]`,
	} {
		if !strings.Contains(fn, w) {
			t.Errorf("sqlPSCConnectorsRootFS no longer tags the image as sqlpsc-image.sh does: %q is gone", w)
		}
	}
	guard := strings.Index(fn, `if os.Getenv("CLOUDBURROW_REQUIRE_PREBUILT_SQLPSC_IMAGE") != "" {`)
	fatal := strings.Index(fn, "t.Fatalf(")
	buildAt := strings.Index(fn, "buildTestImage(ctx, t, image, src)")
	if guard < 0 || buildAt < 0 || !(guard < fatal && fatal < buildAt) {
		t.Error("sqlPSCConnectorsRootFS does not fail under CLOUDBURROW_REQUIRE_PREBUILT_SQLPSC_IMAGE before it builds the image")
	}

	// compat_part_sqlpsc: true for a part with a test that runs the image
	// (one that calls sqlPSCConnectorsRootFS, itself or through a helper)
	// and false for any other.
	users := testsUsing(t, filepath.Join(root, "test", "compat"), regexp.MustCompile(`\bsqlPSCConnectorsRootFS\(`))
	if len(users) == 0 {
		t.Fatal("no compat test calls sqlPSCConnectorsRootFS")
	}
	listed := regexp.MustCompile(compatShardsVar(t, "COMPAT_SQLPSC_IMAGE_TESTS"))
	for name := range compatTestNames(t) {
		if users[name] != listed.MatchString(name) {
			t.Errorf("%s: runs the PSC connectors image %v, in COMPAT_SQLPSC_IMAGE_TESTS %v (scripts/compat-shards.sh)", name, users[name], listed.MatchString(name))
		}
	}
	script := filepath.Join(root, "scripts", "compat-shards.sh")
	items := filepath.Join(t.TempDir(), "items")
	for _, c := range []struct {
		items, want string
	}{
		{"c\tTestCloudSQLPSCAutoConnectionStatuses2348\nb\tTestCloudSQLConsole\n", "false"},
		{"", "false"},
	} {
		check := func(in, want string) {
			if err := os.WriteFile(items, []byte(in), 0o644); err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command("bash", "-c", `set -eu; . "$1"; compat_part_sqlpsc "$2"`, "bash", script, items).CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != want {
				t.Errorf("compat_part_sqlpsc over %q = %q, %v; want %s", in, out, err, want)
			}
		}
		check(c.items, c.want)
		for name := range users {
			check(c.items+"c\t"+name+"\n", "true")
		}
	}
}
