package repo

import (
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestAlloyDBRDKitSteps2315: RDKit's libraries (#2315) take longer to
// compile than a CI job may run, so ci.yml builds them in alloydb-rdkit-1
// to 3, each under 15 minutes: the first restores them from the cache by
// their image's tag, or builds for a budget; the second continues the
// first's step image for a budget when the first did not finish; the third
// continues the second's to the end. None continues on error; each budget
// leaves its job time to load and save; alloydb-images needs all three,
// fails at once, naming them, when none built the libraries, and loads
// them; ci-green needs all three.
func TestAlloyDBRDKitSteps2315(t *testing.T) {
	_, jobs := workflowJobs(t, "ci.yml")
	budget := regexp.MustCompile(`-stage rdkit -budget ([0-9]+m) `)
	for i, want := range []string{"11m", "11m", ""} {
		n := string(rune('1' + i))
		job, ok := jobs["alloydb-rdkit-"+n]
		if !ok {
			t.Fatalf("ci.yml has no alloydb-rdkit-%s job", n)
		}
		if strings.Contains(job, "continue-on-error") || !strings.Contains(job, "timeout-minutes: 15") {
			t.Errorf("alloydb-rdkit-%s continues on error or is not bounded to 15 minutes", n)
		}
		if !strings.Contains(job, "-stage rdkit ") || !strings.Contains(job, "done: ${{ steps.build.outputs.done }}") {
			t.Errorf("alloydb-rdkit-%s does not build -stage rdkit or answer done", n)
		}
		got := ""
		if m := budget.FindStringSubmatch(job); m != nil {
			got = m[1]
			if d, err := time.ParseDuration(got); err != nil || d > 11*time.Minute {
				t.Errorf("alloydb-rdkit-%s's budget %s leaves too little of 15 minutes", n, got)
			}
		}
		if got != want {
			t.Errorf("alloydb-rdkit-%s's budget %q, want %q", n, got, want)
		}
		if !strings.Contains(job, "name: alloydb-rdkit\n") || !strings.Contains(job, "actions/cache/save@") {
			t.Errorf("alloydb-rdkit-%s does not upload and cache the libraries when it completes them", n)
		}
		if i == 0 {
			if !strings.Contains(job, "actions/cache/restore@") || !strings.Contains(job, "key: alloydb-rdkit-${{ steps.tag.outputs.tag }}") {
				t.Error("alloydb-rdkit-1 does not restore the libraries from the cache by their tag")
			}
			continue
		}
		prev := string(rune('0' + i))
		if !strings.Contains(job, "needs.alloydb-rdkit-"+prev+".result == 'success' && needs.alloydb-rdkit-"+prev+".outputs.done != 'true'") ||
			!strings.Contains(job, "name: alloydb-rdkit-step-"+prev+"\n") || !strings.Contains(job, "docker load") {
			t.Errorf("alloydb-rdkit-%s does not continue alloydb-rdkit-%s's step image when that did not finish", n, prev)
		}
		if want != "" && !strings.Contains(job, "name: alloydb-rdkit-step-"+n+"\n") {
			t.Errorf("alloydb-rdkit-%s does not upload its step image", n)
		}
	}

	images := jobs["alloydb-images"]
	if !regexp.MustCompile(`needs: \[[^\]]*\balloydb-rdkit-1, alloydb-rdkit-2, alloydb-rdkit-3\b`).MatchString(images) {
		t.Error("alloydb-images does not need alloydb-rdkit-1 to 3")
	}
	req := regexp.MustCompile(`(?s)- name: Require RDKit's libraries\n.*?::error title=alloydb-rdkit::.*?exit 1`)
	if !req.MatchString(images) || strings.Index(images, "Require RDKit's libraries") > strings.Index(images, "actions/checkout@") {
		t.Error("alloydb-images does not fail at once, naming the RDKit steps, when none built the libraries")
	}
	if !strings.Contains(images, "name: alloydb-rdkit\n") || !strings.Contains(images, `docker load -i "$RUNNER_TEMP/alloydb-rdkit/alloydb-rdkit.tar"`) {
		t.Error("alloydb-images does not load RDKit's libraries")
	}
	if !regexp.MustCompile(`needs: \[[^\]]*\balloydb-rdkit-1, alloydb-rdkit-2, alloydb-rdkit-3\b`).MatchString(jobs["ci-green"]) {
		t.Error("ci-green does not need alloydb-rdkit-1 to 3")
	}
}
