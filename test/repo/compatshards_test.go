package repo

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"gopkg.in/yaml.v3"
)

// scripts/compat-shards.sh is what each shard of ci.yml's compat job starts
// and runs, and scripts/verify-local.sh runs the same flow on a developer's
// machine (#705). Both read the lists from that one file; these tests keep
// it that way, so a local run cannot drift from CI's.

// compatShard sources compat-shards.sh and returns the variables
// compat_shard sets for shard, or COMPAT_SHARDS for shard "".
func compatShard(t *testing.T, shard string) map[string]string {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "compat-shards.sh"))
	if err != nil {
		t.Fatal(err)
	}
	prog := `set -eu; . "$1"; echo "COMPAT_SHARDS=$COMPAT_SHARDS"; echo "COMPAT_BROWSER_SHARDS=$COMPAT_BROWSER_SHARDS"; echo "COMPAT_NIGHTLY_SHARDS=$COMPAT_NIGHTLY_SHARDS"`
	if shard != "" {
		prog += `; compat_shard "$2"; for v in SERVICES TEST_VARS SETUP_TESTS PROBE_TESTS PROBE_VARS; do echo "$v=${!v}"; done; echo "FIXTURES=${FIXTURES[*]+${FIXTURES[*]}}"`
	}
	out, err := exec.Command(bash, "-c", prog, "bash", script, shard).CombinedOutput()
	if err != nil {
		t.Fatalf("compat_shard %s: %v\n%s", shard, err, out)
	}
	vars := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		k, v, _ := strings.Cut(line, "=")
		vars[k] = v
	}
	return vars
}

// The shards the script knows are the compat jobs' matrices, in their
// order: the changes job writes them with compat_matrix, one entry a part
// of each shard (COMPAT_SHARD_PARTS), and the compat, compat-b and compat-c jobs read
// them, each shard whole in one of them.
func TestCompatShardsMatchTheCIMatrix(t *testing.T) {
	_, ci := workflowJobs(t, "ci.yml")
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	var include []compatMatrixEntry
	for _, m := range ciCompatMatrices(t, bash, ci) {
		include = append(include, m.entries...)
	}
	var shards []string
	for i, e := range include {
		if e.Part == 1 {
			if slices.Contains(shards, e.Shard) {
				t.Errorf("shard %s is in more than one compat matrix", e.Shard)
			}
			shards = append(shards, e.Shard)
		} else if i == 0 || include[i-1].Shard != e.Shard || include[i-1].Part != e.Part-1 {
			t.Errorf("the compat matrices' entry %d, part %d of %s, does not follow part %d", i, e.Part, e.Shard, e.Part-1)
		}
		if e.Parts < 1 || e.Part > e.Parts {
			t.Errorf("the compat matrices' entry %d is part %d of %d of %s", i, e.Part, e.Parts, e.Shard)
		}
		if i+1 == len(include) || include[i+1].Shard != e.Shard {
			if e.Part != e.Parts {
				t.Errorf("%s ends at part %d of %d", e.Shard, e.Part, e.Parts)
			}
		}
	}
	got := compatShard(t, "")["COMPAT_SHARDS"]
	if want := strings.Join(shards, " "); got != want {
		t.Errorf("COMPAT_SHARDS = %q, compat_matrix's shards = %q", got, want)
	}
	// Every part's job is the shard's, named with its part.
	for _, job := range compatJobs {
		if !strings.Contains(ci[job], "name: official SDK compatibility (${{ matrix.shard }} ${{ matrix.part }}/${{ matrix.parts }})") {
			t.Errorf("ci.yml's %s job is not named for its shard and part", job)
		}
	}
}

// githubMatrixCap is the most jobs GitHub Actions makes of one matrix: past
// it, it makes none (Landing 181's run 47111099326, 265 compat parts in one
// matrix, ran no compat job at all). compatMatrixHeadroom is where a compat
// matrix must stop, so that new parts do not reach the cap unnoticed.
const (
	githubMatrixCap      = 256
	compatMatrixHeadroom = 200
)

// ciCompatMatrix is one of ci.yml's compat matrices: the job that runs it,
// the changes job's output it reads, the shards of its compat_matrix call
// and its entries.
type ciCompatMatrix struct {
	job, output string
	shards      []string
	entries     []compatMatrixEntry
}

// ciCompatMatrices returns ci.yml's compat matrices, in the order of the
// changes job's outputs: each job whose matrix is a compat-matrix* output
// of the changes job, with the compat_matrix call the matrix step writes it
// with.
func ciCompatMatrices(t *testing.T, bash string, ci map[string]string) []ciCompatMatrix {
	t.Helper()
	changes := ci["changes"]
	consumers := map[string]string{}
	for id, body := range ci {
		if m := regexp.MustCompile(`(?m)^      matrix: \$\{\{ fromJSON\(needs\.changes\.outputs\.(compat-matrix[a-z0-9-]*)\) \}\}$`).FindStringSubmatch(body); m != nil {
			if other, ok := consumers[m[1]]; ok {
				t.Errorf("ci.yml's %s and %s jobs both run the changes job's %s", other, id, m[1])
			}
			consumers[m[1]] = id
		}
	}
	var out []ciCompatMatrix
	for _, o := range regexp.MustCompile(`(?m)^      (compat-matrix[a-z0-9-]*): \$\{\{ steps\.matrix\.outputs\.([a-z0-9_]+) \}\}$`).FindAllStringSubmatch(changes, -1) {
		job, ok := consumers[o[1]]
		if !ok {
			t.Errorf("no ci.yml job runs the changes job's %s", o[1])
			continue
		}
		delete(consumers, o[1])
		c := regexp.MustCompile(`(?m)^\s+echo "` + regexp.QuoteMeta(o[2]) + `=\$\(compat_matrix ([a-z0-9 ]+)\)" >> "\$GITHUB_OUTPUT"$`).FindStringSubmatch(changes)
		if c == nil {
			t.Errorf("ci.yml's changes job does not write its %s output with compat_matrix <shard>...", o[2])
			continue
		}
		out = append(out, ciCompatMatrix{job: job, output: o[1], shards: strings.Fields(c[1]), entries: compatMatrix(t, bash, c[1])})
	}
	for o, job := range consumers {
		t.Errorf("ci.yml's %s job runs the changes job's %s, which it does not write", job, o)
	}
	if len(out) == 0 {
		t.Fatal("ci.yml's changes job writes no compat matrix")
	}
	return out
}

// No compat matrix reaches GitHub's cap of 256 jobs, nor the headroom
// under it; a matrix past the headroom names its last shard, to move to
// the next matrix (or a new compat-d job), with its parts. Every matrix's
// own check in the changes job fails on the cap, too, so a run says why
// rather than run no part. And the compat-b and compat-c jobs are the
// compat job with only their matrices their own: their condition,
// permissions, environment and steps are the compat job's by YAML alias,
// and their needs the same list.
func TestCompatMatricesFitGitHubsCap(t *testing.T) {
	_, ci := workflowJobs(t, "ci.yml")
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	matrices := ciCompatMatrices(t, bash, ci)
	if len(matrices) < 2 {
		t.Errorf("ci.yml has %d compat matrix, want the parts split over compat, compat-b and compat-c", len(matrices))
	}
	total := 0
	for i, m := range matrices {
		n := len(m.entries)
		total += n
		t.Logf("%s (%s): %d parts, %s", m.job, m.output, n, strings.Join(m.shards, " "))
		if n > githubMatrixCap {
			t.Errorf("ci.yml's %s job's matrix has %d parts: GitHub makes no job of a matrix over %d", m.job, n, githubMatrixCap)
		}
		if n > compatMatrixHeadroom {
			last := m.shards[len(m.shards)-1]
			parts := 0
			for _, e := range m.entries {
				if e.Shard == last {
					parts++
				}
			}
			next := "a new compat matrix job"
			if i+1 < len(matrices) {
				next = matrices[i+1].job + "'s"
			}
			t.Errorf("ci.yml's %s job's matrix has %d parts, over the headroom of %d under GitHub's cap of %d: move shard %s (%d parts) to %s matrix in the changes job's matrix step", m.job, n, compatMatrixHeadroom, githubMatrixCap, last, parts, next)
		}
	}
	if all := compatMatrix(t, bash, ""); total != len(all) {
		t.Errorf("ci.yml's compat matrices have %d parts, compat_matrix %d", total, len(all))
	}
	if !strings.Contains(ci["changes"], `[ "$n" -le 256 ] || { echo "::error::the $k matrix has $n parts, over GitHub's 256: move a shard to the other"; exit 1; }`) {
		t.Error("ci.yml's changes job does not fail on a compat matrix over GitHub's cap")
	}

	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var wf struct {
		Jobs map[string]map[string]any `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &wf); err != nil {
		t.Fatal(err)
	}
	a := wf.Jobs["compat"]
	if a == nil {
		t.Fatal("ci.yml has no compat job")
	}
	for _, id := range compatJobs[1:] {
		b := wf.Jobs[id]
		if b == nil {
			t.Fatalf("ci.yml has no %s job", id)
		}
		for k := range mergeKeys(a, b) {
			if k == "strategy" {
				continue
			}
			if !reflect.DeepEqual(a[k], b[k]) {
				t.Errorf("ci.yml's %s job's %s is not the compat job's", id, k)
			}
		}
		for _, alias := range []string{"if: *compat-if", "permissions: *compat-permissions", "env: *compat-env", "steps: *compat-steps"} {
			if !strings.Contains(ci[id], "    "+alias+"\n") {
				t.Errorf("ci.yml's %s job does not take %q", id, alias)
			}
		}
	}
	// Whatever needs the compat parts needs every compat job.
	for id, body := range ci {
		needs := regexp.MustCompile(`(?m)^    needs: \[([^\]]*)\]`).FindStringSubmatch(body)
		if needs == nil {
			continue
		}
		list := strings.Split(strings.ReplaceAll(needs[1], " ", ""), ",")
		for _, j := range compatJobs[1:] {
			if slices.Contains(list, "compat") != slices.Contains(list, j) {
				t.Errorf("ci.yml's %s job needs one of compat and %s, not both", id, j)
			}
		}
	}
	if !strings.Contains(ci["compat-coverage"], "("+compatJobsRan+")") {
		t.Error("ci.yml's compat-coverage does not run when any compat job ran")
	}
}

// compatJobs: ci.yml's jobs of compat parts, compat first and the others
// it by alias with matrices of their own (GitHub's 256-job cap; compat-c
// since #3147). compatJobsRan: the condition that one of them ran.
var compatJobs = []string{"compat", "compat-b", "compat-c"}

const compatJobsRan = "needs.compat.result != 'skipped' || needs.compat-b.result != 'skipped' || needs.compat-c.result != 'skipped'"

func mergeKeys(a, b map[string]any) map[string]bool {
	keys := map[string]bool{}
	for k := range a {
		keys[k] = true
	}
	for k := range b {
		keys[k] = true
	}
	return keys
}

// compat_part_items splits each shard's tests over its parts: every compat
// test the shard selects, every browser test it runs, every browser test
// on an instance of its own and every step of its own is in exactly one
// part, no part of a split shard is empty, and the tests whose data the restart probes read
// are in the first, with the probes (docs/ci.md, "No job over 15 minutes").
// The nightly shards (COMPAT_NIGHTLY_SHARDS, nightly-sql-ephemeral.yml's
// parts, #2276) too, whose steps' own tests (STEP_TESTS) are in no part's
// suite.
func TestCompatPartsSplitEachShardOnce(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "compat-shards.sh"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lists := map[string]map[string]bool{"compat.list": compatTestNames(t), "browser.list": browserTestNames(t)}
	for name, tests := range lists {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Join(sortedKeys(tests), "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Per shard: its candidates, then each part's items, each after a
	// marker line.
	prog := `set -eu; . "$1"
for s in $COMPAT_SHARDS $COMPAT_NIGHTLY_SHARDS; do
  n=$(compat_parts "$s")
  echo "== $s candidates $n"
  compat_part_candidates "$s" "$2/compat.list" "$2/browser.list" | cut -f1,2
  for p in $(seq 1 "$n"); do
    echo "== $s part $p"
    compat_part_items "$s" "$p" "$n" "$2/compat.list" "$2/browser.list"
  done
  ( compat_shard "$s"; echo "== $s pinned"; for x in $SETUP_TESTS $PROBE_TESTS $PART1_TESTS; do echo "$x"; done
    echo "== $s steps"; for x in $STEP_TESTS; do echo "$x"; done )
done`
	out, err := exec.Command(bash, "-c", prog, "bash", script, dir).CombinedOutput()
	if err != nil {
		t.Fatalf("compat_part_items: %v\n%s", err, out)
	}
	type split struct {
		parts      int
		candidates []string
		items      map[int][]string
		pinned     []string
		steps      []string
	}
	shards := map[string]*split{}
	var order []string
	var cur *split
	section, part := "", 0
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if f := strings.Fields(line); len(f) >= 3 && f[0] == "==" {
			if shards[f[1]] == nil {
				shards[f[1]] = &split{items: map[int][]string{}}
				order = append(order, f[1])
			}
			cur, section = shards[f[1]], f[2]
			switch section {
			case "candidates":
				cur.parts, _ = strconv.Atoi(f[3])
			case "part":
				part, _ = strconv.Atoi(f[3])
				cur.items[part] = cur.items[part][:0:0]
			}
			continue
		}
		switch section {
		case "candidates":
			cur.candidates = append(cur.candidates, line)
		case "part":
			k, name, _ := strings.Cut(line, "\t")
			name, _, _ = strings.Cut(name, "\t")
			cur.items[part] = append(cur.items[part], k+"\t"+name)
		case "pinned":
			cur.pinned = append(cur.pinned, line)
		case "steps":
			cur.steps = append(cur.steps, line)
		}
	}
	if len(order) == 0 {
		t.Fatalf("no shards:\n%s", out)
	}
	total := 0
	for _, s := range order {
		sp := shards[s]
		total += sp.parts
		seen := map[string]int{}
		for p := 1; p <= sp.parts; p++ {
			// A shard of one part (acceptance) runs its own suites.
			if len(sp.items[p]) == 0 && sp.parts > 1 {
				t.Errorf("part %d of %d of %s has nothing to run", p, sp.parts, s)
			}
			for _, it := range sp.items[p] {
				if q, ok := seen[it]; ok {
					t.Errorf("%s: %s is in parts %d and %d", s, it, q, p)
				}
				seen[it] = p
			}
		}
		for _, c := range sp.candidates {
			if _, ok := seen[c]; !ok {
				t.Errorf("%s: %s is in no part", s, c)
			}
			delete(seen, c)
		}
		for it, p := range seen {
			t.Errorf("%s: part %d runs %s, which the shard does not", s, p, it)
		}
		for _, name := range sp.steps {
			if _, ok := seen["c\t"+name]; ok || slices.Contains(sp.candidates, "c\t"+name) {
				t.Errorf("%s: %s, which a step of the shard's runs, is in a part's suite", s, name)
			}
		}
		for _, name := range sp.pinned {
			for p := 2; p <= sp.parts; p++ {
				if slices.Contains(sp.items[p], "c\t"+name) {
					t.Errorf("%s: %s, which the first part's probes need, is in part %d", s, name, p)
				}
			}
		}
	}
	t.Logf("%d shards in %d parts", len(order), total)
}

// browserTestNames is every test the browser package declares.
func browserTestNames(t *testing.T) map[string]bool {
	t.Helper()
	decl := regexp.MustCompile(`(?m)^func (Test[A-Za-z0-9_]+)\(t \*testing\.T\)`)
	names := map[string]bool{}
	files, err := filepath.Glob(filepath.Join("..", "browser", "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range decl.FindAllStringSubmatch(string(b), -1) {
			names[m[1]] = true
		}
	}
	return names
}

// Every part of a ci.yml compat shard, and of a nightly-sql-ephemeral.yml
// shard (COMPAT_NIGHTLY_SHARDS), plans (compat_part_seconds, over
// scripts/compat-durations.tsv) at most its shard's compat_part_budget,
// unless a single timed test makes up its plan, which no split can
// shorten. The part's tests must fit in what setup and `up` leave of its
// 13 minutes: the run shard, whose setup and `up` take about twice
// another's, planned 469 s at 22 parts, and run 4/22 and 10/22 timed out
// in main runs 49123174743 and 49135698956 (#2620). The landings had
// checked the 480 s by hand. The nightly spark shard's 31 parts planned up
// to 470 s, and 12 to 16 of them a night ran out of their 13 minutes
// mid-test (#3295, nightly run 50627798866).
func TestCompatPartsFitTheirShardsTime(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "compat-shards.sh"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	lists := map[string]map[string]bool{"compat.list": compatTestNames(t), "browser.list": browserTestNames(t)}
	for name, tests := range lists {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Join(sortedKeys(tests), "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	prog := `set -eu; . "$1"
echo "walkphase $COMPAT_WALK_PHASE_SECONDS"
for s in $COMPAT_SHARDS $COMPAT_NIGHTLY_SHARDS; do
  n=$(compat_parts "$s")
  for p in $(seq 1 "$n"); do
    echo "== $s $p $n $(compat_part_budget "$s")"
    compat_part_items "$s" "$p" "$n" "$2/compat.list" "$2/browser.list" > "$2/items"
    echo "seconds $(compat_part_seconds "$s" "$2/items")"
    cat "$2/items"
  done
done`
	out, err := exec.Command(bash, "-c", prog, "bash", script, dir).CombinedOutput()
	if err != nil {
		t.Fatalf("compat_part_items: %v\n%s", err, out)
	}
	tsv, err := os.ReadFile(filepath.Join("..", "..", "scripts", "compat-durations.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	durations := map[string]int{}
	for _, line := range strings.Split(string(tsv), "\n") {
		f := strings.Split(line, "\t")
		if strings.HasPrefix(line, "#") || len(f) != 4 {
			continue
		}
		n, err := strconv.Atoi(f[3])
		if err != nil {
			t.Fatalf("compat-durations.tsv: %q: %v", line, err)
		}
		durations[f[0]+"\t"+f[1]+"\t"+f[2]] = n
	}
	type part struct {
		shard               string
		part, parts, budget int
		seconds, sum        int
		timed               []string
	}
	var parts []*part
	var cur *part
	walkPhase := -1
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if v, ok := strings.CutPrefix(line, "walkphase "); ok && cur == nil {
			if walkPhase, err = strconv.Atoi(v); err != nil || walkPhase <= 0 {
				t.Fatalf("COMPAT_WALK_PHASE_SECONDS %q", v)
			}
			continue
		}
		if f := strings.Fields(line); len(f) == 5 && f[0] == "==" {
			cur = &part{shard: f[1]}
			cur.part, _ = strconv.Atoi(f[2])
			cur.parts, _ = strconv.Atoi(f[3])
			if cur.budget, err = strconv.Atoi(f[4]); err != nil || cur.budget <= 0 {
				t.Fatalf("%s: compat_part_budget %q", f[1], f[4])
			}
			parts = append(parts, cur)
			continue
		}
		if cur == nil {
			t.Fatalf("output before the first part: %q", line)
		}
		if v, ok := strings.CutPrefix(line, "seconds "); ok {
			cur.seconds, _ = strconv.Atoi(v)
			continue
		}
		k, name, _ := strings.Cut(line, "\t")
		if d := durations[cur.shard+"\t"+k+"\t"+name]; d > 0 {
			cur.sum += d
			cur.timed = append(cur.timed, name)
		}
		// A walk-through phase's own setup and checks, beside its test
		// (#3048).
		if k == "w" {
			cur.sum += walkPhase
		}
	}
	if len(parts) == 0 {
		t.Fatalf("no parts:\n%s", out)
	}
	for _, p := range parts {
		// compat_part_seconds is what ci.yml holds a part to: the same
		// rows read here.
		if p.seconds != p.sum {
			t.Errorf("%s %d/%d: compat_part_seconds %d s, the rows %d s", p.shard, p.part, p.parts, p.seconds, p.sum)
		}
		if p.sum > p.budget && len(p.timed) > 1 {
			t.Errorf("%s %d/%d plans %d s of tests, over the shard's %d s (compat_part_budget): give %s more parts in COMPAT_SHARD_PARTS or COMPAT_NIGHTLY_SHARD_PARTS", p.shard, p.part, p.parts, p.sum, p.budget, p.shard)
		}
	}
	// The run shard's setup and `up` are the slowest: its parts plan less
	// than the others'.
	budgets := map[string]int{}
	for _, p := range parts {
		budgets[p.shard] = p.budget
	}
	if budgets["run"] == 0 || budgets["run"] >= budgets["storage"] {
		t.Errorf("compat_part_budget: run %d s, storage %d s: run's parts must plan less", budgets["run"], budgets["storage"])
	}
	// A spark part's setup (the Spark images, the instance images' 5 GB,
	// an instance serving Dataproc) took a median 367 s of its 780 in four
	// nightly runs (#3295): its parts plan less than an ordinary shard's.
	if budgets["spark"] == 0 || budgets["spark"] >= budgets["storage"] {
		t.Errorf("compat_part_budget: spark %d s, storage %d s: spark's parts must plan less", budgets["spark"], budgets["storage"])
	}
	// crossservice starts the run shard's instance again (Knative and
	// all), so its parts plan no more than run's: at 480 s its part 18/27
	// left its browser tests 14 s (main run 49154379545).
	if budgets["crossservice"] == 0 || budgets["crossservice"] > budgets["run"] {
		t.Errorf("compat_part_budget: crossservice %d s, run %d s: crossservice starts run's instance, so its parts must plan no more than run's", budgets["crossservice"], budgets["run"])
	}
}

// No shard is named as another ci.yml job is, by its id or the first word
// of its name: the compat shard once called cross shared its name with the
// cross-compile job (cross (linux/amd64), ...), and is crossservice now.
func TestCompatShardsAreNotNamedAsOtherJobs(t *testing.T) {
	_, ci := workflowJobs(t, "ci.yml")
	jobs := map[string]string{}
	for id, body := range ci {
		jobs[id] = id
		if m := regexp.MustCompile(`(?m)^    name: ([A-Za-z0-9_-]+)`).FindStringSubmatch(body); m != nil {
			jobs[m[1]] = id
		}
	}
	for _, shard := range strings.Fields(compatShard(t, "")["COMPAT_SHARDS"]) {
		if id, ok := jobs[shard]; ok && id != "compat" {
			t.Errorf("compat shard %s is named as ci.yml's %s job", shard, id)
		}
	}
}

// The browser step runs in the shards the script names for it.
func TestCompatBrowserShardsMatchTheCIStep(t *testing.T) {
	_, ci := workflowJobs(t, "ci.yml")
	step := regexp.MustCompile(`(?s)- name: Console in a headless browser\n\s+if: ([^\n]*)`).FindStringSubmatch(ci["compat"])
	if step == nil {
		t.Fatal("ci.yml's compat job has no browser step with an if:")
	}
	var shards []string
	for _, m := range regexp.MustCompile(`matrix\.shard == '([a-z]+)'`).FindAllStringSubmatch(step[1], -1) {
		shards = append(shards, m[1])
	}
	got := compatShard(t, "")["COMPAT_BROWSER_SHARDS"]
	if want := strings.Join(shards, " "); got != want {
		t.Errorf("COMPAT_BROWSER_SHARDS = %q, the browser step runs in %q", got, want)
	}
	// The compat step writes the instance's flags for the browser step,
	// which reads them back, in each of those shards: without them the
	// step has no instance to bring up again.
	args := regexp.MustCompile(`(?m)^\s+([a-z|]+)\) printf '%s\\n' "\$\{CB\[@\]\}" > "\$RUNNER_TEMP/cb-args" ;;`).FindStringSubmatch(ci["compat"])
	if args == nil {
		t.Fatal("ci.yml's compat step does not write cb-args for the browser step")
	}
	have, want := strings.Split(args[1], "|"), strings.Fields(got)
	slices.Sort(have)
	slices.Sort(want)
	if !slices.Equal(have, want) {
		t.Errorf("the compat step writes cb-args in %q; the browser step runs in %q", args[1], got)
	}
}

// Every shard has services, only variables compat-env.sh sets, probes that
// read variables the shard exports, and tests that exist.
func TestCompatShardsAreComplete(t *testing.T) {
	list := compatEnvList(t)
	tests := compatTestNames(t)
	for _, shard := range strings.Fields(compatShard(t, "")["COMPAT_SHARDS"]) {
		v := compatShard(t, shard)
		if v["SERVICES"] == "" {
			t.Errorf("shard %s has no services", shard)
		}
		exported := map[string]bool{}
		for _, n := range strings.Split(v["TEST_VARS"], ",") {
			exported[n] = true
			if !list["CLOUDBURROW_TEST_"+n] {
				t.Errorf("shard %s exports %s, which scripts/compat-env.sh does not set", shard, n)
			}
		}
		for _, n := range strings.Split(v["PROBE_VARS"], ",") {
			if n != "" && !exported[n] {
				t.Errorf("shard %s's restart probes read %s, which the shard does not export", shard, n)
			}
		}
		if (v["PROBE_TESTS"] == "") != (v["PROBE_VARS"] == "") {
			t.Errorf("shard %s: PROBE_TESTS %q and PROBE_VARS %q must be both set or both empty", shard, v["PROBE_TESTS"], v["PROBE_VARS"])
		}
		for _, name := range strings.Fields(v["SETUP_TESTS"] + " " + v["PROBE_TESTS"]) {
			if !tests[name] {
				t.Errorf("shard %s names %s, which is not a test in test/compat", shard, name)
			}
		}
	}
}

// No shard, the nightly ones included, names a service or a variable twice:
// `up` refuses a service listed twice ("services: listed more than once"),
// so the shard's instance never starts. The dataflow shard did, adding
// compute for Cloud SQL's network and again for its Kafka VMs (#2266).
func TestCompatShardsListEachServiceOnce(t *testing.T) {
	all := compatShard(t, "")
	shards := strings.Fields(all["COMPAT_SHARDS"] + " " + all["COMPAT_NIGHTLY_SHARDS"])
	if !strings.Contains(" "+all["COMPAT_NIGHTLY_SHARDS"]+" ", " dataflow ") {
		t.Fatalf("COMPAT_NIGHTLY_SHARDS %q does not name dataflow", all["COMPAT_NIGHTLY_SHARDS"])
	}
	for _, shard := range shards {
		v := compatShard(t, shard)
		for _, list := range []string{"SERVICES", "TEST_VARS"} {
			seen := map[string]bool{}
			for _, n := range strings.Split(v[list], ",") {
				if n != "" && seen[n] {
					t.Errorf("shard %s's %s names %s twice: %s", shard, list, n, v[list])
				}
				seen[n] = true
			}
		}
	}
}

// Neither the compat job nor verify-local.sh writes a shard list of its
// own: both source the script and call its functions.
func TestCompatShardListsLiveInOneFile(t *testing.T) {
	own := regexp.MustCompile(`(?m)^\s*(SERVICES|TEST_VARS|SETUP_TESTS|PROBE_TESTS|PROBE_VARS)\+?=`)
	_, ci := workflowJobs(t, "ci.yml")
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "verify-local.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{"ci.yml's compat job": ci["compat"], "scripts/verify-local.sh": string(raw)} {
		for _, want := range []string{". scripts/compat-shards.sh", `compat_shard "$`, `compat_setup_exports "$`, `compat_probe_expect "$`} {
			if !strings.Contains(text, want) {
				t.Errorf("%s does not run %q", name, want)
			}
		}
		if m := own.FindString(text); m != "" {
			t.Errorf("%s sets %q itself; it belongs in scripts/compat-shards.sh", name, strings.TrimSpace(m))
		}
	}
	// The browser suite's split too: each shard's -run and -skip patterns
	// come from compat_browser_select, and neither file names a shard's
	// browser list itself.
	for name, text := range map[string]string{"ci.yml's browser step": ci["compat"], "scripts/verify-local.sh": string(raw)} {
		if !strings.Contains(text, `compat_browser_select "$`) || !strings.Contains(text, `"$BROWSER_SKIP"`) || !strings.Contains(text, `"$BROWSER_RUN"`) {
			t.Errorf("%s does not split the browser suite with compat_browser_select", name)
		}
		if m := regexp.MustCompile(`\$COMPAT_BROWSER_[A-Z_]+_TESTS`).FindString(text); m != "" {
			t.Errorf("%s reads %s itself; compat_browser_select picks each shard's browser tests", name, m)
		}
	}
	if !strings.Contains(ci["check"], "shellcheck -x -s bash scripts/compat-shards.sh scripts/verify-local.sh") {
		t.Error("ci.yml's check job does not shellcheck scripts/compat-shards.sh and scripts/verify-local.sh as bash")
	}
}

// verify-local.sh refuses cloud credentials and a port base on a default
// instance's ports before it starts anything.
func TestVerifyLocalRefusesBeforeStarting(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "verify-local.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		env  []string
		args []string
		want string
	}{
		{[]string{"GOOGLE_APPLICATION_CREDENTIALS=/nonexistent/adc.json"}, nil, "GOOGLE_APPLICATION_CREDENTIALS is set"},
		{[]string{"CLOUDSDK_AUTH_ACCESS_TOKEN=x"}, nil, "CLOUDSDK_AUTH_ACCESS_TOKEN is set"},
		{nil, []string{"--port-base", "9000"}, "overlaps a default instance"},
		{nil, []string{"--shards", "storage,nope"}, "unknown shard nope"},
	} {
		cmd := exec.Command(bash, append([]string{script}, c.args...)...)
		cmd.Env = append(os.Environ(), c.env...)
		out, err := cmd.CombinedOutput()
		ee, ok := err.(*exec.ExitError)
		if !ok || ee.ExitCode() != 2 || !strings.Contains(string(out), c.want) {
			t.Errorf("verify-local.sh %v with %v: %v, %q; want exit 2 naming %q", c.args, c.env, err, out, c.want)
		}
	}
}

// Every shard's verify-local instance name is one `up` accepts (at most 32
// characters, internal/config's rule): verify-<yymmddHHMMSS>-localaispeech
// was 33 (#2259). The names are distinct, and two runs a second apart name
// their instances apart.
func TestVerifyLocalInstanceNamesFit(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "verify-local.sh"))
	if err != nil {
		t.Fatal(err)
	}
	shards := strings.Fields(compatShard(t, "")["COMPAT_SHARDS"])
	names := func() map[string]string {
		cmd := exec.Command(bash, script, "--names")
		cmd.Dir = filepath.Join("..", "..")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("verify-local.sh --names: %v: %s", err, out)
		}
		got := map[string]string{}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			shard, name, ok := strings.Cut(line, " ")
			if !ok {
				t.Fatalf("verify-local.sh --names printed %q", line)
			}
			got[shard] = name
		}
		return got
	}
	first := names()
	if len(first) != len(shards) {
		t.Fatalf("verify-local.sh --names named %d shards, COMPAT_SHARDS has %d: %v", len(first), len(shards), first)
	}
	shape := regexp.MustCompile(`^verify-([0-9a-z]+)-([a-z0-9]+)$`)
	seen := map[string]string{}
	run := ""
	for _, shard := range shards {
		name := first[shard]
		m := shape.FindStringSubmatch(name)
		if m == nil || m[2] != shard {
			t.Errorf("shard %s's instance is %q; want verify-<run>-%s", shard, name, shard)
			continue
		}
		if run == "" {
			run = m[1]
		} else if m[1] != run {
			t.Errorf("shard %s's run %q differs from the others' %q", shard, m[1], run)
		}
		if len(name) > 32 {
			t.Errorf("shard %s's instance name %s is %d characters; at most 32", shard, name, len(name))
		}
		c := config.Default()
		c.Name = name
		var ve *config.ValidationError
		if err := c.Validate(); errors.As(err, &ve) {
			for _, p := range ve.Problems {
				if p.Field == "name" {
					t.Errorf("up refuses shard %s's instance name: %v", shard, p)
				}
			}
		}
		if other, dup := seen[name]; dup {
			t.Errorf("shards %s and %s share the instance name %s", other, shard, name)
		}
		seen[name] = shard
	}
	time.Sleep(1100 * time.Millisecond)
	if again := names(); again[shards[0]] == first[shards[0]] {
		t.Errorf("two runs a second apart both name their %s instance %s", shards[0], first[shards[0]])
	}
}

// compatTestNames are the Test functions declared in test/compat.
func compatTestNames(t *testing.T) map[string]bool {
	t.Helper()
	decl := regexp.MustCompile(`(?m)^func (Test[A-Za-z0-9_]+)\(t \*testing\.T\)`)
	names := map[string]bool{}
	files, err := filepath.Glob(filepath.Join("..", "compat", "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range decl.FindAllStringSubmatch(string(b), -1) {
			names[m[1]] = true
		}
	}
	return names
}

// The gke and gkeupgrade shards split the Kubernetes Engine tests
// (COMPAT_GKE_TESTS) between them, on the served shard's instance, which
// skips them all: each runs in exactly one of the two, and every name
// COMPAT_GKE_UPGRADE_TEST_NAMES lists is a Kubernetes Engine test.
func TestCompatGKEShardsSplitTheKubernetesEngineTests(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "compat-shards.sh"))
	if err != nil {
		t.Fatal(err)
	}
	prog := `set -eu; . "$1"; echo "ALL=$COMPAT_GKE_TESTS"; echo "NAMES=$(echo $COMPAT_GKE_UPGRADE_TEST_NAMES)"
for s in served gke gkeupgrade; do compat_shard "$s"; echo "$s.RUN=$COMPAT_RUN"; echo "$s.SKIP=$COMPAT_SKIP"; done`
	out, err := exec.Command(bash, "-c", prog, "bash", script).CombinedOutput()
	if err != nil {
		t.Fatalf("compat-shards.sh: %v\n%s", err, out)
	}
	v := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		k, val, _ := strings.Cut(line, "=")
		v[k] = val
	}
	all := regexp.MustCompile(v["ALL"])
	runs := func(shard, name string) bool {
		if r := v[shard+".RUN"]; r != "" && !regexp.MustCompile(r).MatchString(name) {
			return false
		}
		if s := v[shard+".SKIP"]; s != "" && regexp.MustCompile(s).MatchString(name) {
			return false
		}
		return true
	}
	tests := compatTestNames(t)
	for _, n := range strings.Fields(v["NAMES"]) {
		if !tests["Test"+n] || !all.MatchString("Test"+n) {
			t.Errorf("COMPAT_GKE_UPGRADE_TEST_NAMES names %s, which is not a Kubernetes Engine test in test/compat", n)
		}
	}
	gkeUpgrade := 0
	for name := range tests {
		if !all.MatchString(name) {
			continue
		}
		if runs("served", name) {
			t.Errorf("the served shard runs %s, a Kubernetes Engine test", name)
		}
		g, u := runs("gke", name), runs("gkeupgrade", name)
		if g == u {
			t.Errorf("%s runs in gke: %v and gkeupgrade: %v; want exactly one", name, g, u)
		}
		if u {
			gkeUpgrade++
		}
	}
	if gkeUpgrade == 0 {
		t.Error("the gkeupgrade shard runs no test")
	}
}

// The computevms and vpcvms shards run the served shard's tests that boot
// VMs (COMPAT_COMPUTE_VM_TEST_NAMES, COMPAT_VPC_VM_TEST_NAMES), on its
// instance, and served skips them: every name either list gives is a
// compat test, and each test of served's instance but the Kubernetes
// Engine ones runs in exactly one of the three shards.
func TestCompatVMShardsSplitTheServedShard(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "compat-shards.sh"))
	if err != nil {
		t.Fatal(err)
	}
	prog := `set -eu; . "$1"; echo "GKE=$COMPAT_GKE_TESTS"
echo "computevms.NAMES=$(echo $COMPAT_COMPUTE_VM_TEST_NAMES)"; echo "vpcvms.NAMES=$(echo $COMPAT_VPC_VM_TEST_NAMES)"
for s in served computevms vpcvms; do compat_shard "$s"; echo "$s.RUN=$COMPAT_RUN"; echo "$s.SKIP=$COMPAT_SKIP"; done`
	out, err := exec.Command(bash, "-c", prog, "bash", script).CombinedOutput()
	if err != nil {
		t.Fatalf("compat-shards.sh: %v\n%s", err, out)
	}
	v := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		k, val, _ := strings.Cut(line, "=")
		v[k] = val
	}
	gke := regexp.MustCompile(v["GKE"])
	runs := func(shard, name string) bool {
		if r := v[shard+".RUN"]; r != "" && !regexp.MustCompile(r).MatchString(name) {
			return false
		}
		if s := v[shard+".SKIP"]; s != "" && regexp.MustCompile(s).MatchString(name) {
			return false
		}
		return true
	}
	tests := compatTestNames(t)
	shards := []string{"served", "computevms", "vpcvms"}
	for _, s := range shards[1:] {
		names := strings.Fields(v[s+".NAMES"])
		if len(names) == 0 {
			t.Errorf("the %s shard names no test", s)
		}
		for _, n := range names {
			if !tests["Test"+n] || gke.MatchString("Test"+n) {
				t.Errorf("the %s shard names %s, which is not a compat test of the served shard's", s, n)
			}
			if !runs(s, "Test"+n) {
				t.Errorf("the %s shard does not run %s, which it names", s, n)
			}
		}
	}
	for name := range tests {
		if gke.MatchString(name) {
			continue
		}
		var in []string
		for _, s := range shards {
			if runs(s, name) {
				in = append(in, s)
			}
		}
		if len(in) != 1 {
			t.Errorf("%s runs in %v of served, computevms and vpcvms; want exactly one", name, in)
		}
	}
}

// The compat job's log check and scripts/verify-local.sh's coverage list
// every shard with a compat suite: the matrix but acceptance, whose
// suites are test/e2e's and test/k8s's.
func TestCompatShardLogListsNameEveryShard(t *testing.T) {
	_, ci := workflowJobs(t, "ci.yml")
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "verify-local.sh"))
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, s := range strings.Fields(compatShard(t, "")["COMPAT_SHARDS"]) {
		if s != "acceptance" {
			want = append(want, s)
		}
	}
	list := strings.Join(want, " ")
	var all strings.Builder
	for _, body := range ci {
		all.WriteString(body)
	}
	if !strings.Contains(all.String(), "for shard in "+list+"; do") {
		t.Errorf("ci.yml's compat log check does not loop over %q", list)
	}
	if !strings.Contains(string(raw), "for s in "+list+"; do") {
		t.Errorf("scripts/verify-local.sh does not loop over %q", list)
	}
}

// TestCompatBrowserTestsRunWhereTheirServicesAre: a browser test that asks
// for a service's endpoint (endpoint(t, envX) in its own body) is a browser
// candidate only of shards whose browser step exports that variable. The
// browser step fails a part on any test that does not pass, a skip
// included, so a test placed where its service is missing fails the wrong
// shard: #2365's GKE*ThroughTheBrowser2365 tests, named outside served's
// GKEServed pattern, fell to the storage shard's "the rest" and skipped
// there without CLOUDBURROW_TEST_GKE (PR #2456's run 47148810910, storage
// 2, 4 and 11).
func TestCompatBrowserTestsRunWhereTheirServicesAre(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	// The browser package's variables: envX = "CLOUDBURROW_TEST_Y".
	consts := map[string]string{}
	bodies := map[string]string{}
	files, err := filepath.Glob(filepath.Join("..", "browser", "*_test.go"))
	if err != nil {
		t.Fatal(err)
	}
	constRE := regexp.MustCompile(`(?m)^\s*(?:const\s+)?(env[A-Za-z0-9]+)\s*=\s*"CLOUDBURROW_TEST_([A-Z0-9_]+)"`)
	funcRE := regexp.MustCompile(`(?m)^func (Test[A-Za-z0-9_]+)\(t \*testing\.T\) \{\n`)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src := string(b)
		for _, m := range constRE.FindAllStringSubmatch(src, -1) {
			consts[m[1]] = m[2]
		}
		locs := funcRE.FindAllStringSubmatchIndex(src, -1)
		for _, l := range locs {
			end := len(src)
			if e := strings.Index(src[l[1]:], "\n}\n"); e >= 0 {
				end = l[1] + e
			}
			bodies[src[l[2]:l[3]]] = src[l[1]:end]
		}
	}
	callRE := regexp.MustCompile(`\bendpoint\(t, (env[A-Za-z0-9]+)\)`)
	needs := map[string][]string{}
	for name, body := range bodies {
		for _, m := range callRE.FindAllStringSubmatch(body, -1) {
			if v, ok := consts[m[1]]; ok {
				needs[name] = append(needs[name], v)
			}
		}
	}
	if len(needs["TestGKEPrivateClusterThroughTheBrowser2365"]) == 0 {
		t.Fatal("found no endpoint(t, envGKE) in TestGKEPrivateClusterThroughTheBrowser2365: the check reads nothing")
	}
	// Each shard's browser variables, from ci.yml's browser step.
	_, ci := workflowJobs(t, "ci.yml")
	base := regexp.MustCompile(`(?m)^\s+BROWSER_VARS=([A-Z0-9_,]+)$`).FindStringSubmatch(ci["compat"])
	if base == nil {
		t.Fatal("ci.yml's browser step sets no BROWSER_VARS")
	}
	vars := map[string]map[string]bool{}
	add := func(shard, list string) {
		if vars[shard] == nil {
			vars[shard] = map[string]bool{}
		}
		for _, v := range strings.Split(list, ",") {
			if v != "" {
				vars[shard][v] = true
			}
		}
	}
	shards := strings.Fields(compatShard(t, "")["COMPAT_BROWSER_SHARDS"])
	for _, s := range shards {
		add(s, base[1])
	}
	for _, m := range regexp.MustCompile(`(?m)^\s+if (\[ "\$SHARD" = [a-z]+ \](?: \|\| \[ "\$SHARD" = [a-z]+ \])*); then BROWSER_VARS\+=([A-Z0-9_,]+); fi$`).FindAllStringSubmatch(ci["compat"], -1) {
		for _, s := range regexp.MustCompile(`"\$SHARD" = ([a-z]+)`).FindAllStringSubmatch(m[1], -1) {
			add(s[1], m[2])
		}
	}
	// Each shard's browser candidates.
	dir := t.TempDir()
	list := strings.Join(sortedKeys(browserTestNames(t)), "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, "browser.list"), []byte(list), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "compat.list"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "compat-shards.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range shards {
		out, err := exec.Command(bash, "-c", `set -eu; . "$1"; compat_part_candidates "$2" "$3/compat.list" "$3/browser.list"`, "bash", script, s, dir).CombinedOutput()
		if err != nil {
			t.Fatalf("compat_part_candidates %s: %v\n%s", s, err, out)
		}
		for _, line := range strings.Split(string(out), "\n") {
			kind, name, ok := strings.Cut(line, "\t")
			if !ok || (kind != "b" && kind != "w") {
				continue
			}
			for _, v := range needs[name] {
				if !vars[s][v] {
					t.Errorf("%s is a browser test of the %s shard, whose browser step does not export CLOUDBURROW_TEST_%s, which it reads", name, s, v)
				}
			}
		}
	}
}
