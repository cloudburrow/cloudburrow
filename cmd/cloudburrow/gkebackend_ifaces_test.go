package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

func implements[T any](v any) bool {
	_, ok := v.(T)
	return ok
}

// gkeBackendInterfaces are the optional interfaces the Kubernetes Engine
// service looks for on its Backend (s.backend.(X)), each with whether
// gkeBackend has it. Every one must: the service skips a step silently
// when its Backend lacks the method, as SettleSystemPods was skipped until
// main run 49165304090 (kube-dns stayed on the control plane's range).
var gkeBackendInterfaces = map[string]bool{
	"CertSANner":             implements[gke.CertSANner](gkeBackend{}),
	"Controller":             implements[gke.Controller](gkeBackend{}),
	"ControlPlanePodRanger":  implements[gke.ControlPlanePodRanger](gkeBackend{}),
	"ControlPlaneRollbacker": implements[gke.ControlPlaneRollbacker](gkeBackend{}),
	"EmulatingUpgrader":      implements[gke.EmulatingUpgrader](gkeBackend{}),
	"Emulator":               implements[gke.Emulator](gkeBackend{}),
	"EndpointKeeper":         implements[gke.EndpointKeeper](gkeBackend{}),
	"KubeletConfigurer":      implements[gke.KubeletConfigurer](gkeBackend{}),
	"MachineConfigurer":      implements[gke.MachineConfigurer](gkeBackend{}),
	"NodeConfigurer":         implements[gke.NodeConfigurer](gkeBackend{}),
	"NodeDNSer":              implements[gke.NodeDNSer](gkeBackend{}),
	"NodeLocalSyncer":        implements[gke.NodeLocalSyncer](gkeBackend{}),
	"Placer":                 implements[gke.Placer](gkeBackend{}),
	"PodRanger":              implements[gke.PodRanger](gkeBackend{}),
	"PodsPerNodeConfigurer":  implements[gke.PodsPerNodeConfigurer](gkeBackend{}),
	"PoolPodRanger":          implements[gke.PoolPodRanger](gkeBackend{}),
	"Rotator":                implements[gke.Rotator](gkeBackend{}),
	"ServiceRanger":          implements[gke.ServiceRanger](gkeBackend{}),
	"ServiceRangeSetter":     implements[gke.ServiceRangeSetter](gkeBackend{}),
	"SystemPodsSettler":      implements[gke.SystemPodsSettler](gkeBackend{}),
	"Upgrader":               implements[gke.Upgrader](gkeBackend{}),
}

// TestGKEBackendHasEveryOptionalInterface: gkeBackend, which wraps
// cluster.GKE for the Kubernetes Engine service, has every optional
// interface the service asserts on its Backend, and the list above names
// every one the service's code asserts (so a new one cannot be missed).
func TestGKEBackendHasEveryOptionalInterface(t *testing.T) {
	dir := filepath.Join("..", "..", "internal", "service", "gke")
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	asserted := map[string]bool{}
	fset := token.NewFileSet()
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, e.Name()), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			ta, ok := n.(*ast.TypeAssertExpr)
			if !ok {
				return true
			}
			id, ok := ta.Type.(*ast.Ident)
			if !ok {
				return true
			}
			// s.backend.(X), and an Upgrader's u.(EmulatingUpgrader).
			switch x := ta.X.(type) {
			case *ast.SelectorExpr:
				if x.Sel.Name == "backend" {
					asserted[id.Name] = true
				}
			case *ast.Ident:
				if id.Name == "EmulatingUpgrader" {
					asserted[id.Name] = true
				}
			}
			return true
		})
	}
	if len(asserted) == 0 {
		t.Fatal("found no s.backend.(X) assertion in internal/service/gke")
	}
	var missing []string
	for name := range asserted {
		has, listed := gkeBackendInterfaces[name]
		switch {
		case !listed:
			missing = append(missing, name+" (add it to gkeBackendInterfaces)")
		case !has:
			missing = append(missing, name+" (gkeBackend lacks its methods)")
		}
	}
	for name, has := range gkeBackendInterfaces {
		if !has && !asserted[name] {
			missing = append(missing, name+" (gkeBackend lacks its methods)")
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("the Kubernetes Engine service asserts interfaces gkeBackend does not have:\n  %s", strings.Join(missing, "\n  "))
	}
}
