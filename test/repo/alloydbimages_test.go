package repo

import (
	"regexp"
	"strings"
	"testing"
)

// TestAlloyDBImagesFailLoudly (#2310): ci.yml's alloydb-images job builds
// AlloyDB's server images, a job a PostgreSQL version, and the alloydb*
// parts load them. A part that built them itself, as a developer's instance
// does, would run past the 15 minutes a job may take (about 5 minutes a
// version on a runner), so a failed build must fail the run, not fall back
// quietly: the job has no continue-on-error, ci-green needs it, the compat
// job's alloydb* parts fail at once, naming it, when it did not succeed,
// and the load step requires an artifact for every version the job's
// matrix builds. Since #2311, alloydb-ext-images builds the extensions
// images and alloydb-images the PostGIS images over them.
func TestAlloyDBImagesFailLoudly(t *testing.T) {
	_, jobs := workflowJobs(t, "ci.yml")
	images, ok := jobs["alloydb-images"]
	if !ok {
		t.Fatal("ci.yml has no alloydb-images job")
	}
	if strings.Contains(images, "continue-on-error") {
		t.Error("alloydb-images has continue-on-error: a failed build would let the AlloyDB parts build the images past 15 minutes")
	}
	m := regexp.MustCompile(`major: \[([^\]]*)\]`).FindStringSubmatch(images)
	if m == nil {
		t.Fatal("alloydb-images has no matrix.major list")
	}
	var majors []string
	for _, v := range strings.Split(m[1], ",") {
		majors = append(majors, strings.Trim(strings.TrimSpace(v), `"`))
	}

	compat := jobs["compat"]
	if !regexp.MustCompile(`needs: \[[^\]]*\balloydb-images\b`).MatchString(compat) {
		t.Error("the compat job does not need alloydb-images")
	}
	if !strings.Contains(compat, "needs.alloydb-images.result == 'failure'") || !strings.Contains(compat, "!cancelled()") {
		t.Error("the compat job does not run its other shards' parts when alloydb-images failed")
	}
	req := regexp.MustCompile(`(?s)- name: Require AlloyDB's server images\n\s+if: startsWith\(matrix\.shard, 'alloydb'\) && needs\.alloydb-images\.result != 'success'\n.*?exit 1`)
	step := req.FindString(compat)
	if step == "" {
		t.Error("the compat job's alloydb* parts do not fail at once when alloydb-images did not succeed")
	} else if !strings.Contains(step, "::error") || !strings.Contains(step, "alloydb-images") {
		t.Errorf("the alloydb* parts' failure does not name the alloydb-images job:\n%s", step)
	}
	if strings.Index(compat, "Require AlloyDB's server images") > strings.Index(compat, "actions/checkout@") {
		t.Error("the alloydb* parts check for alloydb-images after checking out, not at once")
	}
	load := regexp.MustCompile(`for major in ([0-9 ]+); do`).FindStringSubmatch(compat)
	if load == nil {
		t.Fatal("the compat job's load step does not require every version's artifact")
	}
	if got := strings.Fields(load[1]); strings.Join(got, ",") != strings.Join(majors, ",") {
		t.Errorf("the load step requires versions %v; alloydb-images builds %v", got, majors)
	}
	if regexp.MustCompile(`(?s)download-artifact@[^\n]*\n\s+if: [^\n]*alloydb[^\n]*\n\s+continue-on-error`).MatchString(compat) {
		t.Error("the AlloyDB images' download has continue-on-error")
	}

	green := jobs["ci-green"]
	if !regexp.MustCompile(`needs: \[[^\]]*\balloydb-images\b`).MatchString(green) {
		t.Error("ci-green does not need alloydb-images")
	}

	// #2311: the extensions images are built in a job of their own, which
	// alloydb-images needs, loads and fails at once without, so each stays
	// well under 15 minutes.
	ext, ok := jobs["alloydb-ext-images"]
	if !ok {
		t.Fatal("ci.yml has no alloydb-ext-images job")
	}
	if strings.Contains(ext, "continue-on-error") {
		t.Error("alloydb-ext-images has continue-on-error")
	}
	if em := regexp.MustCompile(`major: \[([^\]]*)\]`).FindStringSubmatch(ext); em == nil || em[1] != m[1] {
		t.Errorf("alloydb-ext-images's matrix.major is not alloydb-images's %s", m[1])
	}
	if !strings.Contains(ext, "-stage ext ") || !strings.Contains(images, "-stage postgis ") || !strings.Contains(images, "docker load") {
		t.Error("alloydb-ext-images does not build the extensions images (-stage ext), or alloydb-images does not load them and build PostGIS over them (-stage postgis)")
	}
	if !regexp.MustCompile(`needs: \[[^\]]*\balloydb-ext-images\b`).MatchString(images) || !strings.Contains(images, "!cancelled()") {
		t.Error("alloydb-images does not need alloydb-ext-images, or does not run (to fail) when it failed")
	}
	if !regexp.MustCompile(`(?s)- name: Require the extensions images\n\s+if: needs\.alloydb-ext-images\.result != 'success'\n.*?::error.*?exit 1`).MatchString(images) ||
		strings.Index(images, "Require the extensions images") > strings.Index(images, "actions/checkout@") {
		t.Error("alloydb-images does not fail at once, naming alloydb-ext-images, when that did not succeed")
	}
	if !regexp.MustCompile(`needs: \[[^\]]*\balloydb-ext-images\b`).MatchString(green) {
		t.Error("ci-green does not need alloydb-ext-images")
	}
}
