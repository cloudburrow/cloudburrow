package components

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// neverPulledInTests are the pinned images no test or CI run may pull,
// and why: each needs terms only the end user accepts.
var neverPulledInTests = map[string]string{
	"CloudSQLServer2017Image": "Microsoft's SQL Server EULA",
	"CloudSQLServer2019Image": "Microsoft's SQL Server EULA",
	"CloudSQLServer2022Image": "Microsoft's SQL Server EULA",
	"CloudSQLServer2025Image": "Microsoft's SQL Server EULA",
	"AlloyDBOmni15Image":      "Google's AlloyDB Omni terms",
	"AlloyDBOmni16Image":      "Google's AlloyDB Omni terms",
	"AlloyDBOmni17Image":      "Google's AlloyDB Omni terms",
	// internal/modelgarden's engines no CI part deploys: vLLM is
	// TestModelGardenDeploysHuggingFaceModels', which is opt-in; the
	// CUDA builds need a GPU node, the arm64 one an arm64 node.
	"modelgarden.VLLMImage":         "deployed only by an opt-in test",
	"modelgarden.VLLMCUDAImage":     "a GPU node's",
	"modelgarden.LlamaCppCUDAImage": "a GPU node's",
	"modelgarden.TEIArm64Image":     "an arm64 node's",
}

// pinnedConsts are the string constants pinned by digest in this package's
// source and internal/modelgarden's (prefixed "modelgarden."): every image
// a node of an instance's cluster can be asked to pull.
func pinnedConsts(t *testing.T) map[string]string {
	t.Helper()
	out := pinnedConstsIn(t, ".", "")
	for k, v := range pinnedConstsIn(t, "../modelgarden", "modelgarden.") {
		out[k] = v
	}
	return out
}

func pinnedConstsIn(t *testing.T, dir, prefix string) map[string]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			vs, ok := n.(*ast.ValueSpec)
			if !ok {
				return true
			}
			for i, v := range vs.Values {
				lit, ok := v.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING || i >= len(vs.Names) {
					continue
				}
				s, err := strconv.Unquote(lit.Value)
				if err == nil && strings.Contains(s, "@sha256:") {
					out[prefix+vs.Names[i].Name] = s
				}
			}
			return true
		})
	}
	return out
}

// Every image this package pins is one the instance's backends run (which
// `cloudburrow prefetch` stores and `up` loads), one of
// OnDemandNodeImages (which a harness behind an egress block caches and
// imports when a node asks), or one no test may pull. A new pin that is
// none of them would be pulled by a node at test time, which the CI's
// egress block refuses (#2390).
func TestEveryPinnedNodeImageIsPrefetchedOrOnDemand(t *testing.T) {
	c := NewLifecycleComponent("", config.Config{Services: config.KnownServices()}, io.Discard)
	started := map[string]bool{MetricsServerImage: true} // Cloud Run's, with Knative's (offlinePlan)
	for _, b := range c.Backends() {
		started[b.Image] = true
	}
	onDemand := map[string]string{}
	for group, refs := range OnDemandNodeImages() {
		for _, ref := range refs {
			if started[ref] {
				t.Errorf("%s is in OnDemandNodeImages[%s] and a backend's image: prefetch stores it already", ref, group)
			}
			onDemand[ref] = group
		}
	}
	consts := pinnedConsts(t)
	if len(consts) < 30 {
		t.Fatalf("read only %d pinned constants from the package's source", len(consts))
	}
	for name, ref := range consts {
		_, never := neverPulledInTests[name]
		switch {
		case started[ref], onDemand[ref] != "":
			if never {
				t.Errorf("%s is in neverPulledInTests but a node pulls it", name)
			}
		case never:
		default:
			t.Errorf("%s (%s) is neither a backend's image, nor in OnDemandNodeImages, nor in neverPulledInTests: a node behind the CI's egress block cannot pull it", name, ref)
		}
	}
}

// kubeadmPause is the pause image `kubeadm config images list` names for
// each Kubernetes minor a Kubernetes Engine control plane is upgraded to
// (`docker run --rm --entrypoint kubeadm kindest/node:vX.Y.Z config images
// list --kubernetes-version vX.Y.Z`): kubeadm's upgrade health check Job
// runs it. A new DefaultNodeImage minor needs its row here, and
// GKEUpgradeHealthCheckImage repinned to it.
var kubeadmPause = map[string]string{
	"1.36": "registry.k8s.io/pause:3.10.2",
}

// The upgrade health check's image is the one kubeadm of the instance's
// Kubernetes version (the version a cluster is upgraded to) runs, pinned,
// and in the gke group a harness behind an egress block imports.
func TestGKEUpgradeHealthCheckImageIsKubeadms(t *testing.T) {
	tag := config.DefaultNodeImage[strings.Index(config.DefaultNodeImage, ":v")+2 : strings.Index(config.DefaultNodeImage, "@")]
	minor := tag[:strings.LastIndex(tag, ".")]
	want, ok := kubeadmPause[minor]
	if !ok {
		t.Fatalf("no kubeadm pause image for Kubernetes %s (DefaultNodeImage %s): add kubeadmPause's row and repin GKEUpgradeHealthCheckImage", minor, config.DefaultNodeImage)
	}
	if name, _, _ := strings.Cut(GKEUpgradeHealthCheckImage, "@"); name != want || !strings.Contains(GKEUpgradeHealthCheckImage, "@sha256:") {
		t.Errorf("GKEUpgradeHealthCheckImage is %s, want %s pinned by digest", GKEUpgradeHealthCheckImage, want)
	}
	if g := OnDemandNodeImages()["gke"]; len(g) != 1 || g[0] != GKEUpgradeHealthCheckImage {
		t.Errorf("the gke group is %v", g)
	}
}
