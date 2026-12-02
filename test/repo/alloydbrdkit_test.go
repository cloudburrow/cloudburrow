package repo

import (
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

// alloyDBGateJobs is, for each workflow in alloyDBImagesWorkflows, the job
// that fails the run when an AlloyDB image job did not succeed (or ran past
// 15 minutes), which must need every one of them.
var alloyDBGateJobs = map[string]string{
	"ci.yml":                    "ci-green",
	"nightly-sql-ephemeral.yml": "job-durations",
}

// TestAlloyDBRDKitSteps2315: RDKit's libraries (#2315) take longer to
// compile than a CI job may run, so every workflow whose instances serve
// AlloyDB (alloyDBImagesWorkflows) builds them in alloydb-rdkit-1 to 3,
// each under 15 minutes, with the shared .github/actions/alloydb-rdkit:
// the first restores them from the cache by their image's tag, or builds
// for a budget; the second continues the first's step image for a budget
// when the first did not finish; the third continues the second's to the
// end. None continues on error; each budget leaves its job time to load
// and save; alloydb-images needs all three, fails at once, naming them,
// when none built the libraries, and loads them (in its shared action);
// the workflow's gate job needs all three.
func TestAlloyDBRDKitSteps2315(t *testing.T) {
	a := alloyDBAction(t, "alloydb-rdkit")
	for _, want := range []string{
		"\nruns:\n  using: composite\n",
		// The job's done output is the action's.
		"value: ${{ steps.build.outputs.done }}",
		`echo "tag=$(go run ./tools/alloydbimages -print-rdkit-tag)" >> "$GITHUB_OUTPUT"`,
		`go run ./tools/alloydbimages -stage rdkit -budget "$BUDGET" -save "$RUNNER_TEMP/alloydb-rdkit/out.tar"`,
		`go run ./tools/alloydbimages -stage rdkit -save "$RUNNER_TEMP/alloydb-rdkit/out.tar"`,
		`docker load -q -i "$RUNNER_TEMP/alloydb-rdkit-prev/alloydb-rdkit-step.tar"`,
		"name: alloydb-rdkit\n",
		"name: alloydb-rdkit-step-${{ inputs.step }}\n",
		"if-no-files-found: error",
	} {
		if !strings.Contains(a, want) {
			t.Errorf(".github/actions/alloydb-rdkit does not contain %q", want)
		}
	}
	if strings.Contains(a, "continue-on-error") {
		t.Error(".github/actions/alloydb-rdkit has continue-on-error")
	}
	if !regexp.MustCompile(`(?s)- uses: actions/cache/restore@[^\n]*\n\s+if: inputs\.step == '1'\n.*?key: alloydb-rdkit-\$\{\{ steps\.tag\.outputs\.tag \}\}`).MatchString(a) {
		t.Error(".github/actions/alloydb-rdkit does not restore the libraries from the cache by their tag in step 1")
	}
	if !regexp.MustCompile(`(?s)- uses: actions/cache/save@[^\n]*\n\s+if: steps\.build\.outputs\.done == 'true'[^\n]*\n.*?key: alloydb-rdkit-\$\{\{ steps\.tag\.outputs\.tag \}\}`).MatchString(a) {
		t.Error(".github/actions/alloydb-rdkit does not cache the libraries by their tag when it completes them")
	}
	if !regexp.MustCompile(`(?s)- uses: actions/download-artifact@[^\n]*\n\s+if: inputs\.step != '1'\n\s+with:\n\s+name: alloydb-rdkit-step-\$\{\{ inputs\.step == '3' && '2' \|\| '1' \}\}\n`).MatchString(a) {
		t.Error(".github/actions/alloydb-rdkit does not continue the last step's image (alloydb-rdkit-step-<step - 1>) in steps 2 and 3")
	}
	if !regexp.MustCompile(`if: steps\.build\.outputs\.done != 'true' && inputs\.budget != ''\n\s+with:\n\s+name: alloydb-rdkit-step-`).MatchString(a) {
		t.Error(".github/actions/alloydb-rdkit does not upload its step image when its budget ran out")
	}

	files := make([]string, 0, len(alloyDBImagesWorkflows))
	for f := range alloyDBImagesWorkflows {
		files = append(files, f)
	}
	sort.Strings(files)
	for _, file := range files {
		t.Run(file, func(t *testing.T) { checkAlloyDBRDKitWorkflow(t, file) })
	}
}

// checkAlloyDBRDKitWorkflow holds file's alloydb-rdkit-1 to 3 jobs, its
// alloydb-images job and its gate job to TestAlloyDBRDKitSteps2315's rules.
func checkAlloyDBRDKitWorkflow(t *testing.T, file string) {
	_, jobs := workflowJobs(t, file)
	run := regexp.MustCompile(`(?s)- id: build\n\s+uses: \./\.github/actions/alloydb-rdkit\n\s+with:\n\s+step: "([0-9])"\n(?:\s+budget: ([0-9]+m)\n)?`)
	for i, want := range []string{"11m", "11m", ""} {
		n := string(rune('1' + i))
		job, ok := jobs["alloydb-rdkit-"+n]
		if !ok {
			t.Fatalf("%s has no alloydb-rdkit-%s job", file, n)
		}
		if strings.Contains(job, "continue-on-error") || !strings.Contains(job, "timeout-minutes: 15") {
			t.Errorf("%s's alloydb-rdkit-%s continues on error or is not bounded to 15 minutes", file, n)
		}
		if !strings.Contains(job, "done: ${{ steps.build.outputs.done }}") {
			t.Errorf("%s's alloydb-rdkit-%s does not answer done", file, n)
		}
		m := run.FindStringSubmatch(job)
		if m == nil {
			t.Errorf("%s's alloydb-rdkit-%s does not run .github/actions/alloydb-rdkit (id build)", file, n)
			continue
		}
		if m[1] != n {
			t.Errorf("%s's alloydb-rdkit-%s runs the action's step %s", file, n, m[1])
		}
		if m[2] != "" {
			if d, err := time.ParseDuration(m[2]); err != nil || d > 11*time.Minute {
				t.Errorf("%s's alloydb-rdkit-%s's budget %s leaves too little of 15 minutes", file, n, m[2])
			}
		}
		if m[2] != want {
			t.Errorf("%s's alloydb-rdkit-%s's budget %q, want %q", file, n, m[2], want)
		}
		if strings.Index(job, "actions/checkout@") < 0 || strings.Index(job, "actions/checkout@") > strings.Index(job, "./.github/actions/alloydb-rdkit") {
			t.Errorf("%s's alloydb-rdkit-%s does not check out the repository before its action", file, n)
		}
		if i == 0 {
			continue
		}
		prev := string(rune('0' + i))
		if !strings.Contains(job, "needs.alloydb-rdkit-"+prev+".result == 'success' && needs.alloydb-rdkit-"+prev+".outputs.done != 'true'") ||
			!regexp.MustCompile(`needs: \[[^\]]*\balloydb-rdkit-`+prev+`\b`).MatchString(job) {
			t.Errorf("%s's alloydb-rdkit-%s does not continue alloydb-rdkit-%s's step image when that did not finish", file, n, prev)
		}
	}

	images := jobs["alloydb-images"]
	if !regexp.MustCompile(`needs: \[[^\]]*\balloydb-rdkit-1, alloydb-rdkit-2, alloydb-rdkit-3\b`).MatchString(images) {
		t.Errorf("%s's alloydb-images does not need alloydb-rdkit-1 to 3", file)
	}
	req := regexp.MustCompile(`(?s)- name: Require RDKit's libraries\n.*?::error title=alloydb-rdkit::.*?exit 1`)
	if !req.MatchString(images) || strings.Index(images, "Require RDKit's libraries") > strings.Index(images, "actions/checkout@") {
		t.Errorf("%s's alloydb-images does not fail at once, naming the RDKit steps, when none built the libraries", file)
	}
	for i := 1; i <= 3; i++ {
		if !strings.Contains(images, "needs.alloydb-rdkit-"+string(rune('0'+i))+".outputs.done != 'true'") {
			t.Errorf("%s's alloydb-images's Require RDKit's libraries does not look at alloydb-rdkit-%d", file, i)
		}
	}
	gate, ok := alloyDBGateJobs[file]
	if !ok || jobs[gate] == "" {
		t.Fatalf("alloyDBGateJobs names no gate job of %s (%q)", file, gate)
	}
	for _, job := range []string{"alloydb-ext-images", "alloydb-rdkit-1", "alloydb-rdkit-2", "alloydb-rdkit-3", "alloydb-images"} {
		if !regexp.MustCompile(`needs: \[[^\]]*\b` + job + `\b`).MatchString(jobs[gate]) {
			t.Errorf("%s's %s does not need %s", file, gate, job)
		}
	}
}
