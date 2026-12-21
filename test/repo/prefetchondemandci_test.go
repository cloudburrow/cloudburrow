package repo

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// ci.yml's compat prefetches, the instance-images job's and each part's,
// store the on-demand groups CI_PREFETCH_ON_DEMAND names (#2696), and no
// group the parts get from an artifact of their own: mysql and postgres
// come from node-images (kindblock), compute from vm-images. With every
// default group, main run 49075073682's sql parts downloaded 5.6 GB
// against 1.9 GB and sql 32/32 ran out of its time, and the
// instance-images jobs of sqlreplicas and alloydb failed building VM
// images from a slow mirror.
func TestCIPrefetchesStoreOnlyTheOnDemandGroupsNoArtifactBrings(t *testing.T) {
	sh, err := os.ReadFile(filepath.Join("..", "..", "scripts", "compat-shards.sh"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^CI_PREFETCH_ON_DEMAND=--on-demand=([a-z,]+)$`).FindSubmatch(sh)
	if m == nil {
		t.Fatal("scripts/compat-shards.sh sets no CI_PREFETCH_ON_DEMAND=--on-demand=<groups>")
	}
	for _, g := range strings.Split(string(m[1]), ",") {
		switch g {
		case "mysql", "postgres", "compute", "default", "all":
			t.Errorf("CI_PREFETCH_ON_DEMAND stores %s, which the parts get from node-images or vm-images", g)
		}
	}
	ci := readWorkflow(t, "ci.yml")
	if n := strings.Count(ci, `./bin/cloudburrow prefetch "${CB[@]}" "$CI_PREFETCH_ON_DEMAND"`); n != 2 {
		t.Errorf("ci.yml passes CI_PREFETCH_ON_DEMAND to %d prefetches, want 2 (instance-images' and the parts')", n)
	}
	if n := strings.Count(ci, `./bin/cloudburrow prefetch "${CB[@]}" >`); n != 0 {
		t.Errorf("ci.yml has %d prefetches of the parts' flags without CI_PREFETCH_ON_DEMAND", n)
	}
	i := strings.Index(ci, "\n  instance-images:\n")
	j := strings.Index(ci[i+1:], "\n  # ")
	if i < 0 || j < 0 {
		t.Fatal("ci.yml has no instance-images job; update this test")
	}
	job := ci[i : i+1+j]
	for _, want := range []string{"needs: [changes, build, build-onnx, vm-images, test-binaries, kind-node-image]", "vm-image-debian-12 vm-image-ubuntu-2404-lts vm-image-rocky-linux-9", "CLOUDBURROW_VM_IMAGES=$RUNNER_TEMP/vm-images"} {
		if !strings.Contains(job, want) {
			t.Errorf("ci.yml's instance-images job has no %q: its prefetch builds VM images from the mirrors", want)
		}
	}
}

// The Cloud SQL ephemeral nightly's prefetches, its instance-images job's
// and its sql-ephemeral, spark and dataflow parts', store the same groups
// as ci.yml's (#3290): with every default group the dataflow shard's plan
// was 70 artifacts, 8.2 GB, and its instance-images job's 6-minute tries
// were stopped by timeout mid-pull (nightly run 50627798866: the emulators'
// Cloud SDK image, "signal: killed"), and all 50 dataflow parts prefetched
// it all themselves and ran out of time. Its parts that serve Cloud SQL or
// Compute Engine get the groups left out from node-images and vm-images,
// as ci.yml's do.
func TestNightlyPrefetchesStoreOnlyTheOnDemandGroupsNoArtifactBrings3290(t *testing.T) {
	_, jobs := workflowJobs(t, nightlySQLWorkflow)
	wf := readWorkflow(t, nightlySQLWorkflow)
	if n := strings.Count(wf, `timeout 6m ./bin/cloudburrow prefetch "${CB[@]}" "$CI_PREFETCH_ON_DEMAND" >`); n != 1 {
		t.Errorf("%s's instance-images prefetch passes CI_PREFETCH_ON_DEMAND %d times, want 1", nightlySQLWorkflow, n)
	}
	if n := strings.Count(wf, `./bin/cloudburrow prefetch "${CB[@]}" "$CI_PREFETCH_ON_DEMAND"`); n != 4 {
		t.Errorf("%s passes CI_PREFETCH_ON_DEMAND to %d prefetches, want 4 (instance-images' and the sql-ephemeral, spark and dataflow parts')", nightlySQLWorkflow, n)
	}
	if n := strings.Count(wf, `./bin/cloudburrow prefetch "${CB[@]}" >`); n != 0 {
		t.Errorf("%s has %d prefetches of the parts' flags without CI_PREFETCH_ON_DEMAND", nightlySQLWorkflow, n)
	}
	for _, name := range []string{"instance-images", "sql-ephemeral", "spark", "dataflow"} {
		if !strings.Contains(jobs[name], `"$CI_PREFETCH_ON_DEMAND"`) {
			t.Errorf("%s's %s job prefetches every default on-demand group", nightlySQLWorkflow, name)
		}
	}
	// The parts whose instance serves Cloud SQL and Compute Engine.
	for _, name := range []string{"sql-ephemeral", "dataflow"} {
		j := jobs[name]
		for _, want := range []string{
			"node-images, vm-images,",
			"(needs.node-images.result == 'success' || needs.node-images.result == 'failure')",
			"(needs.vm-images.result == 'success' || needs.vm-images.result == 'failure')",
			`echo "vm=$vm" | tee -a "$GITHUB_OUTPUT"`,
			"- name: Require Compute Engine's VM images\n        if: steps.part.outputs.vm == 'true' && needs.vm-images.result != 'success'",
			".github/scripts/fetch-artifact.sh \"$RUNNER_TEMP/vm-images\" vm-image-debian-12 vm-image-ubuntu-2404-lts vm-image-rocky-linux-9",
			`echo "CLOUDBURROW_VM_IMAGES=$RUNNER_TEMP/vm-images" >> "$GITHUB_ENV"`,
		} {
			if !strings.Contains(j, want) {
				t.Errorf("%s's %s parts lack %q: without the groups instance-images leaves out they build or pull them", nightlySQLWorkflow, name, want)
			}
		}
		vm := strings.Index(j, "CLOUDBURROW_VM_IMAGES=$RUNNER_TEMP/vm-images")
		drop := strings.Index(j, "- name: Drop the artifact service token")
		if vm < 0 || drop < 0 || vm > drop {
			t.Errorf("%s's %s parts do not download the VM images before the artifact service token is dropped", nightlySQLWorkflow, name)
		}
	}
}
