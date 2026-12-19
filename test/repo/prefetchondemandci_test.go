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
