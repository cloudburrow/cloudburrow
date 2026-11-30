package repo

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"sort"
	"testing"
)

// A Terraform apply, plan or destroy takes seconds to tens of seconds, and a
// compat test runs several. h.Context() ends 60 seconds after it is taken,
// so a test that takes ctx := h.Context() before Terraform runs and passes
// it to a client call after has spent that minute on Terraform: the call
// fails with DeadlineExceeded without reaching the server.
// TestTerraformRunIAM (#1872) and TestTerraformRunWorkerPoolIAM (main run
// 46370230558, 63 s) failed that way. A call after Terraform, or in a
// closure (a reader the phases call, a cleanup), takes h.Context() itself.
func TestCompatTerraformTestsTakeAContextPerCall(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "compat", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no files in test/compat")
	}
	fset := token.NewFileSet()
	for _, f := range files {
		// Object resolution on: a closure's own ctx parameter is not the
		// test's.
		file, err := parser.ParseFile(fset, f, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			for _, pos := range harnessContextsUsedAfterTerraform(fn.Body) {
				t.Errorf("%s: %s passes a ctx taken from h.Context() before Terraform ran, whose minute Terraform has spent; pass h.Context() here",
					fset.Position(pos), fn.Name.Name)
			}
		}
	}
}

// tfRunners are the tfModule methods that run Terraform; write does not.
var tfRunners = map[string]bool{"apply": true, "must": true, "planClean": true, "stdout": true, "tf": true}

// harnessContextsUsedAfterTerraform finds, in a function body that runs
// Terraform through a tfModule (newTFModule, newTFModuleWith), each use of a
// variable defined as h.Context(), h from New, that comes after the first
// Terraform run (a runner method on the module, or any call handed the
// module), or that is inside a function literal, which runs whenever it is
// called.
func harnessContextsUsedAfterTerraform(body *ast.BlockStmt) []token.Pos {
	harness, modules, ctxs := map[*ast.Object]bool{}, map[*ast.Object]bool{}, map[*ast.Object]token.Pos{}
	ast.Inspect(body, func(n ast.Node) bool {
		a, ok := n.(*ast.AssignStmt)
		if !ok || a.Tok != token.DEFINE || len(a.Lhs) != 1 || len(a.Rhs) != 1 {
			return true
		}
		id, ok := a.Lhs[0].(*ast.Ident)
		call, cok := a.Rhs[0].(*ast.CallExpr)
		if !ok || !cok || id.Obj == nil {
			return true
		}
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			switch fun.Name {
			case "New":
				harness[id.Obj] = true
			case "newTFModule", "newTFModuleWith":
				modules[id.Obj] = true
			}
		case *ast.SelectorExpr:
			if x, ok := fun.X.(*ast.Ident); ok && x.Obj != nil && harness[x.Obj] && fun.Sel.Name == "Context" && len(call.Args) == 0 {
				ctxs[id.Obj] = id.Pos()
			}
		}
		return true
	})
	if len(modules) == 0 || len(ctxs) == 0 {
		return nil
	}
	first := token.NoPos
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		runs := false
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
			if x, ok := sel.X.(*ast.Ident); ok && x.Obj != nil && modules[x.Obj] && tfRunners[sel.Sel.Name] {
				runs = true
			}
		}
		for _, arg := range call.Args {
			if id, ok := arg.(*ast.Ident); ok && id.Obj != nil && modules[id.Obj] {
				runs = true
			}
		}
		if runs && (first == token.NoPos || call.Pos() < first) {
			first = call.Pos()
		}
		return true
	})
	if first == token.NoPos {
		return nil
	}
	var out []token.Pos
	var visit func(n ast.Node, inLit bool)
	visit = func(n ast.Node, inLit bool) {
		ast.Inspect(n, func(c ast.Node) bool {
			if lit, ok := c.(*ast.FuncLit); ok {
				visit(lit.Body, true)
				return false
			}
			id, ok := c.(*ast.Ident)
			if !ok || id.Obj == nil {
				return true
			}
			if decl, isCtx := ctxs[id.Obj]; isCtx && id.Pos() != decl && (inLit || id.Pos() > first) {
				out = append(out, id.Pos())
			}
			return true
		})
	}
	visit(body, false)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func TestHarnessContextsUsedAfterTerraform(t *testing.T) {
	for _, c := range []struct {
		name, body string
		want       int
	}{
		{"a read after destroy", `h := New(t)
	m := newTFModule(t)
	ctx := h.Context()
	m.apply()
	m.must("destroy")
	_, _ = c.Get(ctx, name)`, 1},
		{"a reader closure the phases call", `h := New(t)
	ctx := h.Context()
	m := newTFModule(t)
	read := func() { _, _ = c.GetIamPolicy(ctx, name) }
	runTFIAMPhases(t, m, base, roles, read)`, 1},
		{"a cleanup", `h := New(t)
	ctx := h.Context()
	m := newTFModule(t)
	t.Cleanup(func() { _ = c.Delete(ctx, name) })
	m.apply()`, 1},
		{"used before Terraform only", `h := New(t)
	ctx := h.Context()
	c, _ := NewClient(ctx)
	m := newTFModule(t)
	m.apply()
	_, _ = c.Get(h.Context(), name)`, 0},
		{"a closure's own ctx", `h := New(t)
	ctx := h.Context()
	_ = ctx
	m := newTFModule(t)
	read := func(ctx context.Context) { _, _ = c.Get(ctx, name) }
	m.apply()
	read(h.Context())`, 0},
		{"no Terraform", `h := New(t)
	ctx := h.Context()
	_, _ = c.Create(ctx, name)
	_, _ = c.Get(ctx, name)`, 0},
		{"a context of its own", `h := New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	m := newTFModule(t)
	m.apply()
	_, _ = c.Get(ctx, name)`, 0},
	} {
		file, err := parser.ParseFile(token.NewFileSet(), "x.go", "package x\nfunc f() {\n\t"+c.body+"\n}\n", 0)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := harnessContextsUsedAfterTerraform(file.Decls[0].(*ast.FuncDecl).Body); len(got) != c.want {
			t.Errorf("%s: %d uses found, want %d", c.name, len(got), c.want)
		}
	}
}
