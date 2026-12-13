package repo

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestEveryInstanceJobRunsTheKindEgressBlock2390 (#2390): the pods of an
// instance's kind cluster (Cloud Run revisions and jobs, App Engine
// workers, Cloud Functions, Kubernetes Engine pods) hold official Google
// clients, so every workflow job that starts an instance with `cloudburrow
// up` starts scripts/kind-egress-block.sh's network-layer block in a step
// before its first `up` and checks it in a step after its last, where an
// attempt at a Google host fails the job. A new job, or a moved step, that
// starts an instance outside the block fails here, naming it.
//
// Jobs that start an instance only inside a Go test (cli-integration,
// offline, upgrade, the action's selftest) run no `cloudburrow up` step and
// deploy no workloads; offline.yml's own job has no route out at all.
func TestEveryInstanceJobRunsTheKindEgressBlock2390(t *testing.T) {
	type step struct {
		Name string `yaml:"name"`
		Run  string `yaml:"run"`
	}
	type job struct {
		Steps []step `yaml:"steps"`
	}
	type workflow struct {
		Jobs map[string]job `yaml:"jobs"`
	}
	up := regexp.MustCompile(`(^|[\s/])cloudburrow up\b`)
	// run returns a step's script without its comment lines.
	run := func(s step) string {
		var b strings.Builder
		for _, l := range strings.Split(s.Run, "\n") {
			if !strings.HasPrefix(strings.TrimSpace(l), "#") {
				b.WriteString(l + "\n")
			}
		}
		return b.String()
	}
	files, err := filepath.Glob(filepath.Join(workflowsDir, "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var blocked []string
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var w workflow
		if err := yaml.Unmarshal(raw, &w); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for name, j := range w.Jobs {
			first, last, start, check := -1, -1, -1, -1
			for i, s := range j.Steps {
				r := run(s)
				if up.MatchString(r) {
					if first < 0 {
						first = i
					}
					last = i
				}
				if strings.Contains(r, "scripts/kind-egress-block.sh start ") && start < 0 {
					start = i
				}
				if strings.Contains(r, "scripts/kind-egress-block.sh check ") {
					check = i
				}
			}
			if first < 0 {
				continue
			}
			where := filepath.Base(f) + "'s " + name
			switch {
			case start < 0:
				t.Errorf("%s starts an instance (step %q) but never starts scripts/kind-egress-block.sh", where, j.Steps[first].Name)
			case start >= first:
				t.Errorf("%s starts the egress block (step %q) only at or after its first up (step %q): the instance's first pods would run unblocked", where, j.Steps[start].Name, j.Steps[first].Name)
			}
			switch {
			case check < 0:
				t.Errorf("%s starts an instance but never runs scripts/kind-egress-block.sh check, so no escape fails it", where)
			case check <= last:
				t.Errorf("%s checks the egress block (step %q) before its last up (step %q)", where, j.Steps[check].Name, j.Steps[last].Name)
			}
			blocked = append(blocked, where)
		}
	}
	sort.Strings(blocked)
	// The guard must see the jobs it guards: a change to how a workflow
	// starts its instance (another path to the CLI) must not let every job
	// slip past it unnoticed.
	for _, want := range []string{"ci.yml's compat", "functions.yml's", "arm64.yml's", "nightly-sql-ephemeral.yml's"} {
		found := false
		for _, b := range blocked {
			if strings.HasPrefix(b, want) {
				found = true
			}
		}
		if !found {
			t.Errorf("no job of %s runs `cloudburrow up` any more as far as this test can see (jobs seen: %s); update the guard's pattern", strings.TrimSuffix(want, "'s"), strings.Join(blocked, ", "))
		}
	}
}
