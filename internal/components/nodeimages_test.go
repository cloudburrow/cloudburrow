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
	// Cloud Run's, with Knative's, and the managed connection pooler, which
	// offlinePlan stores with the backends.
	started := map[string]bool{MetricsServerImage: true, PgBouncerImage: true}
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

// kubeadmImages are the CoreDNS and pause images `kubeadm config images
// list` names for each Kubernetes minor a Kubernetes Engine node runs
// (`docker run --rm --entrypoint kubeadm kindest/node:vX.Y.Z config images
// list --kubernetes-version vX.Y.Z`); its kube-proxy is the version's own.
// A new DefaultNodeImage or GKEPreviousNodeImage minor needs its row here
// and its images pinned in GKENodeImages.
var kubeadmImages = map[string][2]string{
	"1.36": {"registry.k8s.io/coredns/coredns:v1.14.2", "registry.k8s.io/pause:3.10.2"},
	"1.35": {"registry.k8s.io/coredns/coredns:v1.13.1", "registry.k8s.io/pause:3.10.1"},
}

// nodeImageVersion is a kind node image's Kubernetes version, vX.Y.Z.
func nodeImageVersion(image string) string {
	return image[strings.Index(image, ":v")+1 : strings.Index(image, "@")]
}

// Every version a Kubernetes Engine node can be made at or upgraded to
// (DefaultNodeImage's and GKEPreviousNodeImage's; cmd/cloudburrow's
// TestGKEVersionsHaveTheirNodeImages holds gkeVersions to them) has the
// kube-proxy, CoreDNS and pause its kubeadm names, pinned, in the gke
// group a harness behind an egress block imports.
func TestGKENodeImagesAreKubeadms(t *testing.T) {
	versions := map[string]bool{nodeImageVersion(config.DefaultNodeImage): true, nodeImageVersion(config.GKEPreviousNodeImage): true}
	for v := range GKENodeImages {
		if !versions[v] {
			t.Errorf("GKENodeImages has %s, which is neither DefaultNodeImage's nor GKEPreviousNodeImage's version", v)
		}
	}
	group := map[string]bool{}
	for _, r := range OnDemandNodeImages()["gke"] {
		group[r] = true
	}
	for v := range versions {
		minor := v[1:strings.LastIndex(v, ".")]
		k, ok := kubeadmImages[minor]
		if !ok {
			t.Errorf("no kubeadm images for Kubernetes %s: add kubeadmImages' row and pin them in GKENodeImages[%q]", minor, v)
			continue
		}
		want := []string{"registry.k8s.io/kube-proxy:" + v, k[0], k[1]}
		got := GKENodeImages[v]
		if len(got) != len(want) {
			t.Errorf("GKENodeImages[%q] is %v, want %v pinned by digest", v, got, want)
			continue
		}
		for i, ref := range got {
			if name, _, _ := strings.Cut(ref, "@"); name != want[i] || !strings.Contains(ref, "@sha256:") {
				t.Errorf("GKENodeImages[%q][%d] is %s, want %s pinned by digest", v, i, ref, want[i])
			}
			if !group[ref] {
				t.Errorf("%s is not in the gke group", ref)
			}
		}
	}
	if name, _, _ := strings.Cut(GKEUpgradeHealthCheckImage, "@"); name != kubeadmImages[nodeImageVersion(config.DefaultNodeImage)[1:strings.LastIndex(nodeImageVersion(config.DefaultNodeImage), ".")]][1] {
		t.Errorf("GKEUpgradeHealthCheckImage is %s, not DefaultNodeImage's kubeadm pause", GKEUpgradeHealthCheckImage)
	}
}
