package repo

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestMainPushRunsAreNeverCancelled2620: a push to main must not cancel
// ci.yml's main run in progress (#2620). With cancel-in-progress: true for
// every ref, each landing cancelled the main run before it, about 90
// minutes long, so none could count as first-attempt green (six of the
// eleven main runs of 2026-12-13 ended cancelled, each when the next push
// started). Pull requests and merge groups keep cancelling their own
// superseded runs, and the group is still one per ref, so main queues one
// run at a time.
func TestMainPushRunsAreNeverCancelled2620(t *testing.T) {
	var w struct {
		Concurrency struct {
			Group            string `yaml:"group"`
			CancelInProgress string `yaml:"cancel-in-progress"`
		} `yaml:"concurrency"`
	}
	if err := yaml.Unmarshal([]byte(readWorkflow(t, "ci.yml")), &w); err != nil {
		t.Fatal(err)
	}
	if w.Concurrency.Group != "ci-${{ github.workflow }}-${{ github.ref }}" {
		t.Errorf("ci.yml's concurrency group = %q, want one group per ref", w.Concurrency.Group)
	}
	if got := w.Concurrency.CancelInProgress; got != "${{ github.ref != 'refs/heads/main' }}" {
		t.Errorf("ci.yml's cancel-in-progress = %q: a push to main would cancel main's run in progress (#2620)", got)
	}
}

// TestEgressCheckRunsOnlyAfterTheBlockStarted2620: the compat parts' check
// of the kind egress block runs only when the block's step ran (it passed
// or failed), never after a part was cancelled or failed before it, where
// its "no state" failure only buried the job's cause (main run
// 49135698956's cancelled parts each showed a failed check too). Whenever
// the block ran, the check still runs, whatever the suite did.
func TestEgressCheckRunsOnlyAfterTheBlockStarted2620(t *testing.T) {
	ci := readWorkflow(t, "ci.yml")
	block := strings.Index(ci, "      - name: Block the instance's kind nodes' egress\n        id: kindblock\n")
	if block < 0 {
		t.Fatal("ci.yml's block step has no id kindblock")
	}
	want := "      - name: Check the kind nodes' egress block\n        if: always() && steps.part.outputs.instance == 'true' && (steps.kindblock.outcome == 'success' || steps.kindblock.outcome == 'failure')\n"
	check := strings.Index(ci, want)
	if check < 0 {
		t.Fatalf("ci.yml's egress check step does not run exactly when the block's step ran; want:\n%s", want)
	}
	if check < block {
		t.Error("the egress check comes before the block it checks")
	}
}

// TestCloudSQLMLImagesLoadSideBySide2620 runs the load-cloudsql-ml-images
// action's script, as a composite step runs it, with fetch-artifact.sh and
// docker stubbed: the versions are fetched and loaded several at once (one
// at a time took up to 122 s of a part's setup, #2620), every one is
// loaded, and the step sets CLOUDBURROW_CLOUDSQL_ML_PREBUILT_IMAGES for the
// rest of the job; one without an artifact, an unknown one and a failed
// docker load each fail the step (#3342: the first two were warnings, and
// the instance built the image at test time).
func TestCloudSQLMLImagesLoadSideBySide2620(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	if _, err := exec.LookPath("xargs"); err != nil {
		t.Skip("no xargs")
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "actions", "load-cloudsql-ml-images", "action.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var a struct {
		Runs struct {
			Steps []struct {
				Shell string `yaml:"shell"`
				Run   string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"runs"`
	}
	if err := yaml.Unmarshal(raw, &a); err != nil {
		t.Fatal(err)
	}
	if len(a.Runs.Steps) != 1 || a.Runs.Steps[0].Shell != "bash" {
		t.Fatalf("the action has %d steps, want one bash step", len(a.Runs.Steps))
	}
	script := a.Runs.Steps[0].Run

	run := func(t *testing.T, majors, failLoad string) (string, error) {
		t.Helper()
		work := t.TempDir()
		bin := filepath.Join(work, "bin")
		scripts := filepath.Join(work, ".github", "scripts")
		for _, d := range []string{bin, scripts} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		// fetch-artifact.sh <dir> <name>: a tar for every version but 13,
		// after a pause, noting how many fetches run at once.
		fetch := `#!/usr/bin/env bash
set -eu
v=${2#cloudsql-ml-images-}
[ "$v" != 13 ] || { echo "no artifact $2" >&2; exit 1; }
mkdir -p "$STUB/running"
touch "$STUB/running/$v"
n=$(ls "$STUB/running" | wc -l)
echo "$n" >> "$STUB/widths"
sleep 0.3
rm "$STUB/running/$v"
echo "tar of $v" > "$1/cloudsql-ml-$v.tar"
`
		docker := `#!/usr/bin/env bash
set -eu
if [ "$1" = load ]; then
  case "$4" in *"/cloudsql-ml-$FAIL_LOAD.tar") echo "load failed" >&2; exit 1 ;; esac
  echo "loaded $(cat "$4")" >> "$STUB/loads"
  echo "Loaded image: $(cat "$4")"
fi
`
		if err := os.WriteFile(filepath.Join(scripts, "fetch-artifact.sh"), []byte(fetch), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(docker), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "--noprofile", "--norc", "-e", "-o", "pipefail", "-c", script)
		cmd.Dir = work
		cmd.Env = append(os.Environ(),
			"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
			"RUNNER_TEMP="+filepath.Join(work, "tmp"),
			"GITHUB_ENV="+filepath.Join(work, "github-env"),
			"STUB="+work,
			"MAJORS="+majors,
			"FAIL_LOAD="+failLoad,
		)
		out, err := cmd.CombinedOutput()
		loads, _ := os.ReadFile(filepath.Join(work, "loads"))
		widths, _ := os.ReadFile(filepath.Join(work, "widths"))
		env, _ := os.ReadFile(filepath.Join(work, "github-env"))
		return string(out) + "\nLOADS:\n" + string(loads) + "\nENV:\n" + string(env) + "\nWIDTHS:\n" + string(widths), err
	}

	out, err := run(t, "12 14 15 16 17 18 mysql-8.0 mysql-8.4 mysql-9.7", "")
	if err != nil {
		t.Fatalf("the step failed: %v\n%s", err, out)
	}
	for _, v := range []string{"12", "14", "15", "16", "17", "18", "mysql-8.0", "mysql-8.4", "mysql-9.7"} {
		if !strings.Contains(out, "loaded tar of "+v+"\n") {
			t.Errorf("%s was not loaded:\n%s", v, out)
		}
	}
	if !strings.Contains(out, "\nENV:\nCLOUDBURROW_CLOUDSQL_ML_PREBUILT_IMAGES=1\n") {
		t.Errorf("the step does not set CLOUDBURROW_CLOUDSQL_ML_PREBUILT_IMAGES for the job (#3342):\n%s", out)
	}
	if strings.Contains(out, "::warning") {
		t.Errorf("a warning:\n%s", out)
	}
	_, widths, _ := strings.Cut(out, "\nWIDTHS:\n")
	most := 0
	for _, l := range strings.Fields(widths) {
		if n := len(l); n > 0 && l[0] >= '0' && l[0] <= '9' && int(l[0]-'0') > most {
			most = int(l[0] - '0')
		}
	}
	if most < 2 || most > 3 {
		t.Errorf("at most %d fetches ran at once, want 2 or 3:\n%s", most, out)
	}

	out, err = run(t, "16 17 18", "17")
	if err == nil || !strings.Contains(out, "docker load of cloudsql-ml-17.tar failed") {
		t.Errorf("a failed docker load did not fail the step (%v):\n%s", err, out)
	}
	out, err = run(t, "12 13 14", "")
	if err == nil || strings.Contains(out, "loaded tar of 13") ||
		!strings.Contains(out, "::error title=cloudsql-ml-images::no cloudsql-ml-13.tar") || !strings.Contains(out, "CLOUDBURROW_CLOUDSQL_ML_PREBUILT_IMAGES") {
		t.Errorf("13, which has no artifact, did not fail the step naming the variable (%v):\n%s", err, out)
	}
	out, err = run(t, "17 11", "")
	if err == nil || !strings.Contains(out, "::error title=cloudsql-ml-images::the part asked for 11") {
		t.Errorf("11, which the job does not build, did not fail the step (%v):\n%s", err, out)
	}
}
