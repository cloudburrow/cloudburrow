package main

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// blockingUpkeeper is an adapter whose start-time volume work never ends
// until released, as RefreshGCSFuse waiting minutes for the cluster's API
// and Cloud Trace's relay.
type blockingUpkeeper struct {
	started chan string
	release chan struct{}
}

func (b *blockingUpkeeper) CollectVolumes(ctx context.Context) (int, error) {
	b.started <- "collect"
	<-b.release
	return 0, nil
}

func (b *blockingUpkeeper) RefreshGCSFuse(ctx context.Context) (int, error) {
	b.started <- "refresh"
	<-b.release
	return 0, nil
}

// The start-time volume work never delays an instance's readiness
// (#2620): startVolumeUpkeep returns at once while it blocks, waits for
// the kubeconfig a first up writes only later, and then runs it.
func TestVolumeUpkeepNeverDelaysTheStart(t *testing.T) {
	kc := filepath.Join(t.TempDir(), "kubeconfig")
	b := &blockingUpkeeper{started: make(chan string, 2), release: make(chan struct{})}
	defer close(b.release)
	start := time.Now()
	startVolumeUpkeep(kc, b)
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("startVolumeUpkeep took %v; the start must not wait on the volume work", d)
	}
	select {
	case w := <-b.started:
		t.Fatalf("%s ran before the cluster's kubeconfig existed", w)
	case <-time.After(1500 * time.Millisecond):
	}
	if err := os.WriteFile(kc, []byte("apiVersion: v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case w := <-b.started:
		if w != "collect" {
			t.Errorf("first work = %s; want the collection", w)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the volume work never ran once the kubeconfig existed")
	}
}

// Nothing in the CLI replaces older mounters but startVolumeUpkeep, which
// runs it in the background, and no Start collects volumes: a call on Start's
// path would hold readiness for as long as RefreshGCSFuse waits (up to 8
// minutes) (#2620, the footprint workflow's cancelled run on land/201).
func TestOnlyVolumeUpkeepCallsTheStartTimeVolumeWork(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil || fn.Name.Name == "startVolumeUpkeep" {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				// A reset collects synchronously, as it should; Start
				// must not.
				if sel.Sel.Name == "RefreshGCSFuse" || (sel.Sel.Name == "CollectVolumes" && fn.Name.Name == "Start") {
					t.Errorf("%s: %s calls %s; only startVolumeUpkeep may, in the background", fset.Position(call.Pos()), fn.Name.Name, sel.Sel.Name)
				}
				return true
			})
		}
	}
}
