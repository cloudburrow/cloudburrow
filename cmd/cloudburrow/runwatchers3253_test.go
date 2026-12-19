package main

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	runadapter "github.com/cloudburrow/cloudburrow/internal/adapter/run"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
	"github.com/cloudburrow/cloudburrow/internal/lifecycle"
)

// watchKube records the shutdown watch's kubectl streams.
type watchKube struct {
	mu      sync.Mutex
	runs    int
	streams int
}

func (k *watchKube) Run(context.Context, string, ...string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.runs++
	return "", errors.New("exit status 1")
}

func (k *watchKube) Pipe(context.Context, io.Reader, io.Writer, io.Writer, ...string) error {
	return k8s.ErrCannotStream
}

func (k *watchKube) Stream(context.Context, ...string) (io.ReadCloser, func() error, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.streams++
	return io.NopCloser(strings.NewReader("")), func() error { return nil }, nil
}

func (k *watchKube) counts() (int, int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.runs, k.streams
}

// callPositions returns where, in file, each call whose source text is one
// of calls appears.
func callPositions(t *testing.T, file string, calls ...string) map[string][]token.Pos {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	src := map[string]bool{}
	for _, c := range calls {
		src[c] = true
	}
	found := map[string][]token.Pos{}
	ast.Inspect(f, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if s := exprString(c); src[s] {
				found[s] = append(found[s], c.Pos())
			}
		}
		return true
	})
	return found
}

// exprString is a call's source as written, for the simple selector calls
// callPositions looks for.
func exprString(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return exprString(e.X) + "." + e.Sel.Name
	case *ast.CallExpr:
		args := make([]string, len(e.Args))
		for i, a := range e.Args {
			args[i] = exprString(a)
		}
		return exprString(e.Fun) + "(" + strings.Join(args, ", ") + ")"
	}
	return "?"
}

// TestRunWatchersRegisteredAfterKnative (#3253): up starts the Cloud Run
// adapter before the cluster exists, so its cluster watchers (the CPU
// driver and the instance shutdown watch) must not start with it, or a
// fresh start warns that it could not watch shutdowns (no cluster) and
// could not scale on CPU (no Knative Service type). They start from a
// component registered after Knative is ready.
func TestRunWatchersRegisteredAfterKnative(t *testing.T) {
	const knative, watchers = "coord.Register(comps.KnativeReady())", "runSvc.registerWatchers(coord)"
	pos := callPositions(t, "up.go", knative, watchers)
	if len(pos[knative]) != 1 || len(pos[watchers]) != 1 {
		t.Fatalf("up.go has %d %s and %d %s; want one of each", len(pos[knative]), knative, len(pos[watchers]), watchers)
	}
	if pos[watchers][0] < pos[knative][0] {
		t.Errorf("up.go registers the Cloud Run watchers before Knative is ready")
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "cloudrun.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	checked := false
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || fn.Name.Name != "Start" {
			continue
		}
		if star, ok := fn.Recv.List[0].Type.(*ast.StarExpr); !ok || exprString(star.X) != "runService" {
			continue
		}
		checked = true
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if s, ok := n.(*ast.SelectorExpr); ok && (s.Sel.Name == "StartCPUScaling" || s.Sel.Name == "StartInstanceShutdown") {
				t.Errorf("runService.Start calls %s: it runs before the cluster and Knative exist", s.Sel.Name)
			}
			return true
		})
	}
	if !checked {
		t.Error("cloudrun.go has no (*runService).Start")
	}
}

// TestRunWatchersStartTheWatchersOnlyWhenStarted (#3253): until the
// run-watchers component starts, the adapter calls no kubectl; once it
// does, the shutdown watch runs.
func TestRunWatchersStartTheWatchersOnlyWhenStarted(t *testing.T) {
	k := &watchKube{}
	node := &runadapter.NodeRuntime{
		Containers: func(context.Context, string, string) ([]runadapter.NodeContainer, error) { return nil, nil },
		Kill:       func(context.Context, string, []string) error { return nil },
	}
	adapter := runadapter.NewServer(&runadapter.Knative{Kube: k8s.NewWith(k, "k", "", "default")}, "inst", time.Second).
		WithNodeRuntime(node)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &runService{watchCtx: ctx}
	r.adapter.Store(adapter)
	coord := lifecycle.New(time.Second)
	r.registerWatchers(coord)
	if names := coord.ComponentNames(); len(names) != 1 || names[0] != "run-watchers" {
		t.Fatalf("components %q; want run-watchers", names)
	}
	time.Sleep(20 * time.Millisecond)
	if runs, streams := k.counts(); runs != 0 || streams != 0 {
		t.Fatalf("%d kubectl calls and %d watches before run-watchers started; want none", runs, streams)
	}
	if err := coord.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = coord.Stop(context.Background()) }()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		if _, streams := k.counts(); streams > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("run-watchers did not start the instance shutdown watch")
		}
	}
}

// TestRunWatchersWithoutCloudRun: without Cloud Run nothing is registered,
// and a watcher component whose adapter never started does nothing.
func TestRunWatchersWithoutCloudRun(t *testing.T) {
	coord := lifecycle.New(time.Second)
	var r *runService
	r.registerWatchers(coord)
	if names := coord.ComponentNames(); len(names) != 0 {
		t.Errorf("components %q without Cloud Run; want none", names)
	}
	if err := (runWatchers{r: &runService{}}).Start(context.Background()); err != nil {
		t.Errorf("Start with no adapter: %v", err)
	}
}
