package main

import (
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/kafkaconnectimage"
)

// notYetPrefetched are the OnDemandNodeImages groups whose images
// `cloudburrow prefetch` does not store yet, each with its follow-up:
// `up --offline` (or an instance behind an egress block without the
// harness's on-demand cache) cannot run a resource that asks for one.
// A group leaves this list when offlinePlan covers it; the test fails
// while a listed group is covered, so the list never goes stale.
var notYetPrefetched = map[string]string{
	"postgres":    "#2696: Cloud SQL for PostgreSQL's other databaseVersion servers and the managed connection pooler",
	"mysql":       "#2696: Cloud SQL for MySQL's other databaseVersion servers and the physical sync's XtraBackup",
	"modelgarden": "#2696: Model Garden's engines (Text Embeddings Inference, llama.cpp, the PyTorch runtimes' Python)",
	"gke":         "#2696: the kubeadm images a Kubernetes Engine node of the other served version needs",
}

// runtimePinsNotPrefetched are the source files outside internal/components
// that pin images `cloudburrow prefetch` does not store, each with why: an
// image built from (prefetch stores the build), or one something pulls at
// runtime that the cache lacks yet (#2696). A pin in any other file must be
// in the offline plan of an instance of every service.
var runtimePinsNotPrefetched = map[string]string{
	"cmd/cloudburrow/dataform.go":           "#2696: Dataform's compiler image",
	"cmd/cloudburrow/dataprocecosystem.go":  "#2696: Dataproc's optional components' images",
	"cmd/cloudburrow/runbuild.go":           "#2696: Cloud Run's source-deploy build image",
	"cmd/cloudburrow/sparkrunner.go":        "#2696: Dataproc's Spark runner images",
	"internal/beamrun/beamrun.go":           "#2696: Dataflow's Beam SDK harness images",
	"internal/beamrun/provided.go":          "#2696: Dataflow's provided-template launcher image",
	"internal/buildpacks/buildpacks.go":     "#2696: Cloud Build's and Cloud Run's buildpacks builder and run images",
	"internal/cluster/gpu.go":               "#2696: the GPU device plugin image",
	"internal/modelgarden/cuda.go":          "#2696: Model Garden's CUDA engine builds",
	"internal/modelgarden/engines.go":       "#2696: Model Garden's engines (also OnDemandNodeImages' modelgarden group)",
	"internal/modelgarden/runtimes.go":      "#2696: Model Garden's runtime images",
	"internal/service/compute/images.go":    "#2696: Compute Engine's VM boot images",
	"internal/storageimage/storageimage.go": "built by this CLI: prefetch stores the built image (Plan.StorageImage), not its base",
	"internal/spannerimage/spannerimage.go": "built by this CLI: prefetch stores the built image (Plan.SpannerImage), not its base",
	"internal/config/config.go":             "#2696: Kubernetes Engine's previous version's kind node image (the default is Plan.NodeImage)",
}

// allServicesPlan is the offline plan of an instance of every service,
// the console's terminal with it.
func allServicesPlan(t *testing.T) map[string]bool {
	t.Helper()
	cfg, err := config.Load(config.Options{Args: []string{"--state-dir", t.TempDir(), "--name", "plan-2695",
		"--services", strings.Join(knownServiceNames(), ",")}, Output: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	plan := offlinePlan(context.Background(), cfg, fixedArchRunner("arm64"))
	in := map[string]bool{plan.NodeImage: true, plan.Terminal: true}
	for ref := range plan.Images {
		in[ref] = true
	}
	for _, ref := range plan.Releases {
		in[ref] = true
	}
	return in
}

func knownServiceNames() []string {
	var out []string
	for _, s := range config.KnownServices() {
		out = append(out, string(s))
	}
	return out
}

// Every image a served resource runs on the instance's nodes is in the
// offline cache (#2695). OnDemandNodeImages lists the images a node pulls
// only when a resource asks for one; TestEveryPinnedNodeImageIsPrefetchedOrOnDemand
// accepted such an image without asking whether prefetch stores it, and
// CI's egress-blocked shards pass either way, since their harness
// (test/tools/kindblock) caches the groups itself and imports an image
// when a node asks. So Managed Kafka's brokers were never prefetched, and
// `up --offline --services managedkafka` could not start a cluster.
func TestEveryOnDemandImageIsPrefetched2695(t *testing.T) {
	in := allServicesPlan(t)
	groups := components.OnDemandNodeImages()
	for group, refs := range groups {
		why, exempt := notYetPrefetched[group]
		missing := 0
		for _, ref := range refs {
			if !in[ref] {
				missing++
				if !exempt {
					t.Errorf("%s (OnDemandNodeImages[%s]) is not in the offline plan of an instance of every service: "+
						"`cloudburrow prefetch` does not store it, so `up --offline` cannot run what asks for it", ref, group)
				}
			}
		}
		if exempt && missing == 0 {
			t.Errorf("notYetPrefetched[%s] (%s): the offline plan has every image of the group; remove it from the list", group, why)
		}
	}
	for group := range notYetPrefetched {
		if _, ok := groups[group]; !ok {
			t.Errorf("notYetPrefetched names %s, which is not a group of OnDemandNodeImages", group)
		}
	}
}

// Managed Kafka Connect's workers' image is built at runtime, on the
// first Connect cluster, from the brokers' image: each image its
// Dockerfile starts FROM must be in the offline cache too, for the build
// to load it rather than pull it (#2695).
func TestKafkaConnectBaseIsPrefetched2695(t *testing.T) {
	in := allServicesPlan(t)
	froms := 0
	for _, line := range strings.Split(kafkaconnectimage.Dockerfile(), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "FROM" {
			continue
		}
		froms++
		if !in[f[1]] {
			t.Errorf("Managed Kafka Connect's image is built FROM %s, which is not in the offline plan", f[1])
		}
	}
	if froms == 0 {
		t.Fatal("read no FROM line in kafkaconnectimage.Dockerfile()")
	}
}

var pinnedImage = regexp.MustCompile(`"([a-z0-9][a-z0-9._/:-]*@sha256:[0-9a-f]{64})"`)

// Every source file that pins an image is either one whose pins are in the
// offline plan of an instance of every service, or listed in
// runtimePinsNotPrefetched with its reason (#2695): a new runtime image in
// a new file cannot go unnoticed by `cloudburrow prefetch`.
func TestEveryRuntimeImagePinIsPrefetchedOrListed2695(t *testing.T) {
	in := allServicesPlan(t)
	root := filepath.Join("..", "..")
	files := map[string][]string{}
	for _, dir := range []string{"cmd/cloudburrow", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && filepath.Base(p) == "components" {
				// TestEveryPinnedNodeImageIsPrefetchedOrOnDemand and
				// TestEveryOnDemandImageIsPrefetched2695 hold its pins.
				return filepath.SkipDir
			}
			if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			for _, m := range pinnedImage.FindAllStringSubmatch(string(b), -1) {
				files[filepath.ToSlash(rel)] = append(files[filepath.ToSlash(rel)], m[1])
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(files) < 10 {
		t.Fatalf("found pinned images in only %d files", len(files))
	}
	names := make([]string, 0, len(files))
	for f := range files {
		names = append(names, f)
	}
	sort.Strings(names)
	for _, f := range names {
		if _, listed := runtimePinsNotPrefetched[f]; listed {
			continue
		}
		for _, ref := range files[f] {
			if !in[ref] {
				t.Errorf("%s pins %s, which is not in the offline plan of an instance of every service: add it to offlinePlan "+
					"(or, for a group a resource asks for, OnDemandNodeImages and offlinePlan), or list the file in "+
					"runtimePinsNotPrefetched with its follow-up", f, ref)
			}
		}
	}
	for f := range runtimePinsNotPrefetched {
		if _, ok := files[f]; !ok {
			t.Errorf("runtimePinsNotPrefetched lists %s, which pins no image", f)
		}
	}
}
