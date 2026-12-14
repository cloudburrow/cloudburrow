package repo

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// Every CI step that starts an instance with `--services "$SERVICES"` gets
// the list from compat_shard. Nightly run 46804332705 had every dataflow
// part refused before a test ran ("services: listed more than once (got
// "compute")"): the shard added compute for Cloud SQL's network and again
// for the Kafka templates' VMs (#2266). TestCompatShardsListEachServiceOnce
// calls compat_shard for each shard; this runs each such step's own shell,
// up to its compat_shard call, for every shard and part of the step's job
// matrix, and hands the list to `up`'s own parsing and validation.

// servicesStep is one workflow step whose instance is given --services
// "$SERVICES".
type servicesStep struct {
	file, job, name string
	// prefix is the step's shell up to and including its compat_shard call.
	prefix string
	// matrix is the step's job matrix (nil when the step names its shard).
	matrix []compatMatrixEntry
}

type compatMatrixEntry struct {
	Shard string `json:"shard"`
	Part  int    `json:"part"`
	Parts int    `json:"parts"`
}

type workflowFile struct {
	Jobs map[string]struct {
		Outputs  map[string]string `yaml:"outputs"`
		Strategy struct {
			Matrix any `yaml:"matrix"`
		} `yaml:"strategy"`
		Steps []struct {
			ID   string `yaml:"id"`
			Name string `yaml:"name"`
			Run  string `yaml:"run"`
		} `yaml:"steps"`
	} `yaml:"jobs"`
}

var (
	servicesFlag     = regexp.MustCompile(`--services "\$SERVICES"`)
	servicesAssign   = regexp.MustCompile(`(^|[^A-Za-z0-9_])SERVICES\+?=`)
	compatShardCall  = regexp.MustCompile(`^\s*compat_shard (\S+)\s*$`)
	matrixFromOutput = regexp.MustCompile(`^\$\{\{\s*fromJSON\(needs\.([A-Za-z0-9_-]+)\.outputs\.([A-Za-z0-9_-]+)\)\s*\}\}$`)
	stepOutput       = regexp.MustCompile(`^\$\{\{\s*steps\.[A-Za-z0-9_-]+\.outputs\.([A-Za-z0-9_-]+)\s*\}\}$`)
)

// compatMatrix runs compat_matrix with args, as a workflow's matrix job does.
func compatMatrix(t *testing.T, bash, args string) []compatMatrixEntry {
	t.Helper()
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "compat-shards.sh"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(bash, "-c", `set -eu; . "$1"; compat_matrix $2`, "bash", script, args).Output()
	if err != nil {
		t.Fatalf("compat_matrix %s: %v", args, err)
	}
	var m struct {
		Include []compatMatrixEntry `json:"include"`
	}
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("compat_matrix %s: %v\n%s", args, err, out)
	}
	if len(m.Include) == 0 {
		t.Fatalf("compat_matrix %s is empty", args)
	}
	return m.Include
}

// servicesSteps finds every step of every workflow that passes --services
// "$SERVICES", with the matrix its job runs it for.
func servicesSteps(t *testing.T, bash string) []servicesStep {
	t.Helper()
	entries, err := os.ReadDir(workflowsDir)
	if err != nil {
		t.Fatal(err)
	}
	var steps []servicesStep
	for _, e := range entries {
		file := e.Name()
		if e.IsDir() || !(strings.HasSuffix(file, ".yml") || strings.HasSuffix(file, ".yaml")) {
			continue
		}
		body := readWorkflow(t, file)
		if !servicesFlag.MatchString(body) {
			continue
		}
		var wf workflowFile
		if err := yaml.Unmarshal([]byte(body), &wf); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		jobs := make([]string, 0, len(wf.Jobs))
		for name := range wf.Jobs {
			jobs = append(jobs, name)
		}
		slices.Sort(jobs)
		for _, jobName := range jobs {
			job := wf.Jobs[jobName]
			for _, st := range job.Steps {
				if !servicesFlag.MatchString(st.Run) {
					continue
				}
				where := file + " " + jobName + " step " + strconv.Quote(st.Name)
				// The list is compat_shard's alone: a step that changed
				// SERVICES itself would need evaluating here past that call.
				if servicesAssign.MatchString(st.Run) {
					t.Errorf("%s sets SERVICES itself; the list must be compat_shard's (scripts/compat-shards.sh)", where)
					continue
				}
				lines := strings.Split(st.Run, "\n")
				call := -1
				var shardArg string
				for i, l := range lines {
					if m := compatShardCall.FindStringSubmatch(l); m != nil {
						call, shardArg = i, m[1]
						break
					}
				}
				if call < 0 {
					t.Errorf("%s passes --services \"$SERVICES\" with no compat_shard call of its own", where)
					continue
				}
				s := servicesStep{file: file, job: jobName, name: st.Name, prefix: strings.Join(lines[:call+1], "\n")}
				if strings.Contains(shardArg, "$") {
					s.matrix = jobMatrix(t, bash, file, body, wf, jobName, job.Strategy.Matrix)
					if s.matrix == nil {
						continue
					}
				}
				steps = append(steps, s)
			}
		}
	}
	return steps
}

// jobMatrix resolves a job's `matrix: ${{ fromJSON(needs.J.outputs.O) }}`
// to the compat_matrix call that writes it: job J's output O is
// steps.S.outputs.K, and the workflow echoes "K=$(compat_matrix ARGS)".
// A matrix that lists shards alone (`shard: [a, b]`, the instance-images
// job, which works a whole shard) is a part 0 of 0 a shard.
func jobMatrix(t *testing.T, bash, file, body string, wf workflowFile, jobName string, matrix any) []compatMatrixEntry {
	t.Helper()
	if lit, ok := matrix.(map[string]any); ok && len(lit) == 1 {
		shards, _ := lit["shard"].([]any)
		var out []compatMatrixEntry
		for _, sh := range shards {
			if name, ok := sh.(string); ok {
				out = append(out, compatMatrixEntry{Shard: name})
			}
		}
		if len(out) > 0 && len(out) == len(shards) {
			return out
		}
	}
	expr, _ := matrix.(string)
	m := matrixFromOutput.FindStringSubmatch(strings.TrimSpace(expr))
	if m == nil {
		t.Errorf("%s job %s: matrix %v is not fromJSON(needs.<job>.outputs.<name>)", file, jobName, matrix)
		return nil
	}
	// ci.yml's compat-retry runs the parts compat-refused lists (#2902):
	// any part of the compat and compat-b jobs' matrices.
	if file == "ci.yml" && m[1] == "compat-refused" && m[2] == "matrix" {
		var all []compatMatrixEntry
		for _, j := range []string{"compat", "compat-b"} {
			all = append(all, jobMatrix(t, bash, file, body, wf, j, wf.Jobs[j].Strategy.Matrix)...)
		}
		return all
	}
	out, ok := wf.Jobs[m[1]].Outputs[m[2]]
	if !ok {
		t.Errorf("%s job %s: job %s has no output %s", file, jobName, m[1], m[2])
		return nil
	}
	k := stepOutput.FindStringSubmatch(strings.TrimSpace(out))
	if k == nil {
		t.Errorf("%s job %s: output %s of job %s is %q, not a step's output", file, jobName, m[2], m[1], out)
		return nil
	}
	echo := regexp.MustCompile(`echo "` + regexp.QuoteMeta(k[1]) + `=\$\(compat_matrix([^)]*)\)"`)
	e := echo.FindAllStringSubmatch(body, -1)
	if len(e) != 1 {
		t.Errorf("%s job %s: want one echo \"%s=$(compat_matrix ...)\", found %d", file, jobName, k[1], len(e))
		return nil
	}
	return compatMatrix(t, bash, strings.TrimSpace(e[0][1]))
}

// Each step's own shell, run for every shard and part of its job, gives `up`
// a services list it accepts: each service known and listed once.
func TestCIStepsServicesListEachServiceOnce(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	steps := servicesSteps(t, bash)
	shardsSeen := map[string]bool{}
	for _, s := range steps {
		where := s.file + " " + s.job + " step " + strconv.Quote(s.name)
		matrix := s.matrix
		if matrix == nil {
			matrix = []compatMatrixEntry{{}}
		}
		var in strings.Builder
		for _, e := range matrix {
			in.WriteString(e.Shard + "\t" + strconv.Itoa(e.Part) + "\t" + strconv.Itoa(e.Parts) + "\n")
		}
		tmp := t.TempDir()
		// GitHub runs a step's run with bash -e; each part in a subshell,
		// with the matrix's env and the runner's directories.
		prog := `while IFS=$'\t' read -r SHARD PART PARTS; do
  (
    export SHARD PART PARTS
    export RUNNER_TEMP="$1" PART_DIR="$1/part" PART_DEADLINE=$(( $(date +%s) + 600 ))
    eval "$2"
    printf '%s\t%s\t%s\n' "$SHARD" "$PART" "$SERVICES"
  ) || exit 1
done`
		cmd := exec.Command(bash, "-e", "-c", prog, "bash", tmp, s.prefix)
		cmd.Dir = root
		cmd.Stdin = strings.NewReader(in.String())
		cmd.Env = append(os.Environ(), "GITHUB_OUTPUT="+filepath.Join(tmp, "out"), "GITHUB_ENV="+filepath.Join(tmp, "env"))
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Errorf("%s: %v\n%s", where, err, stderr.String())
			continue
		}
		got := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
		if len(got) != len(matrix) {
			t.Errorf("%s: %d of %d parts printed a services list\n%s", where, len(got), len(matrix), stderr.String())
			continue
		}
		for _, line := range got {
			f := strings.SplitN(line, "\t", 3)
			if len(f) != 3 {
				t.Errorf("%s: malformed line %q", where, line)
				continue
			}
			shard, part, services := f[0], f[1], f[2]
			shardsSeen[shard] = true
			for _, p := range upServicesProblems(t, tmp, services) {
				t.Errorf("%s, shard %s part %s: up refuses --services %s: %s", where, shard, part, services, p)
			}
		}
	}
	// The steps found must cover ci.yml's shards and the nightly ones; a
	// workflow rewritten past this test's parsing would otherwise pass it.
	all := compatShard(t, "")
	for _, shard := range strings.Fields(all["COMPAT_SHARDS"] + " " + all["COMPAT_NIGHTLY_SHARDS"]) {
		if !shardsSeen[shard] {
			t.Errorf("no CI step's --services \"$SERVICES\" was evaluated for shard %s", shard)
		}
	}
}

// upServicesProblems parses --services as `up` does and returns what its
// validation says about the list.
func upServicesProblems(t *testing.T, dir, services string) []string {
	t.Helper()
	_, err := config.Load(config.Options{
		Args:    []string{"--services", services, "--state-dir", dir},
		Getenv:  func(string) string { return "" },
		WorkDir: dir,
	})
	var ve *config.ValidationError
	if err != nil && !errors.As(err, &ve) {
		return []string{err.Error()}
	}
	var out []string
	if ve != nil {
		for _, p := range ve.Problems {
			if p.Field == "services" {
				out = append(out, p.Error())
			}
		}
	}
	return out
}
