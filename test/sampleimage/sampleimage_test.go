package sampleimage

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Every image this package pins is one CI puts in reach of a node behind
// the egress block (test/tools/kindblock, #2390): preloaded (All) or in an
// on-demand group (OnDemandGroups), which the block imports when a node
// asks for it. A pin that is neither would be pulled at test time, and
// the node cannot (PR #2456's run 47207823942: UNPREFETCHED volume/nfs).
func TestEveryPinnedTestImageReachesTheBlockedNodes(t *testing.T) {
	reach := map[string]bool{}
	for _, r := range All() {
		reach[r] = true
	}
	for _, refs := range OnDemandGroups() {
		for _, r := range refs {
			reach[r] = true
		}
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "sampleimage.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	ast.Inspect(file, func(node ast.Node) bool {
		vs, ok := node.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, v := range vs.Values {
			lit, ok := v.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING || i >= len(vs.Names) {
				continue
			}
			s, err := strconv.Unquote(lit.Value)
			if err != nil || !strings.Contains(s, "@sha256:") {
				continue
			}
			n++
			if !reach[s] {
				t.Errorf("%s (%s) is neither in All nor in an OnDemandGroups group: a node behind the egress block cannot pull it", vs.Names[i].Name, s)
			}
		}
		return true
	})
	if n < 4 {
		t.Fatalf("read only %d pinned constants from sampleimage.go", n)
	}
	for _, g := range TestOnlyGroups() {
		if len(OnDemandGroups()[g]) == 0 {
			t.Errorf("test-only group %s is empty", g)
		}
	}
}

// The suites pin a workload that a node pulls (Kubernetes' e2e images at
// registry.k8s.io) here, not in their own source, so the test above
// covers it.
func TestSuitesPinNodeWorkloadsHere(t *testing.T) {
	pinned := regexp.MustCompile(`"registry\.k8s\.io/[^"]*@sha256:[0-9a-f]{64}"`)
	for _, dir := range []string{"../compat", "../browser", "../k8s", "../e2e"} {
		files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range pinned.FindAll(b, -1) {
				t.Errorf("%s pins %s: pin it in test/sampleimage, in All or an on-demand group", f, m)
			}
		}
	}
}

// PipelineTaskImage is dependencies.json's realTools.pipelineTaskImage,
// the image ci.yml pulls as CLOUDBURROW_TEST_PIPELINE_IMAGE: a node that
// runs the tests' model container finds the digest they deploy.
func TestPipelineTaskImageIsThePinnedOne(t *testing.T) {
	b, err := os.ReadFile("../../dependencies.json")
	if err != nil {
		t.Fatal(err)
	}
	var inv struct {
		Components struct {
			RealTools struct {
				PipelineTaskImage struct{ Image, Digest string }
			}
		}
	}
	if err := json.Unmarshal(b, &inv); err != nil {
		t.Fatal(err)
	}
	pin := inv.Components.RealTools.PipelineTaskImage
	repo, _, _ := strings.Cut(pin.Image, ":")
	if want := "docker.io/library/" + repo + "@" + pin.Digest; pin.Digest == "" || PipelineTaskImage != want {
		t.Errorf("PipelineTaskImage = %s; want %s, dependencies.json's realTools.pipelineTaskImage", PipelineTaskImage, want)
	}
}
