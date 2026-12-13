package repo

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// connectorFamily is one of Google's Go database connectors: the calls that
// make a dialer, and the options that keep the dialer's built-in telemetry
// from being exported to Google.
type connectorFamily struct {
	name string
	// root is the connector's own package, which declares the options.
	root string
	// sinks are the functions, by import path, that make a dialer.
	sinks map[string][]string
	// optOuts are the root's options every dialer must be given, each
	// with the literal arguments it needs ("" for any).
	optOuts map[string]string
	why     string
}

var connectorFamilies = []connectorFamily{
	{
		name: "cloudsqlconn",
		root: "cloud.google.com/go/cloudsqlconn",
		sinks: map[string][]string{
			"cloud.google.com/go/cloudsqlconn":                {"NewDialer"},
			"cloud.google.com/go/cloudsqlconn/postgres/pgxv4": {"RegisterDriver"},
			"cloud.google.com/go/cloudsqlconn/postgres/pgxv5": {"RegisterDriver"},
			"cloud.google.com/go/cloudsqlconn/mysql/mysql":    {"RegisterDriver"},
			"cloud.google.com/go/cloudsqlconn/sqlserver/mssql": {
				"RegisterDriver"},
		},
		optOuts: map[string]string{"WithBuiltInMetrics": "false"},
		why: "cloudsqlconn v1.27 exports built-in metrics to monitoring.googleapis.com unless it is given " +
			"cloudsqlconn.WithBuiltInMetrics(false) (Landing 208: a unit test sent CreateServiceTimeSeries to Google)",
	},
	{
		name: "alloydbconn",
		root: "cloud.google.com/go/alloydbconn",
		sinks: map[string][]string{
			"cloud.google.com/go/alloydbconn":              {"NewDialer"},
			"cloud.google.com/go/alloydbconn/driver/pgxv4": {"RegisterDriver"},
			"cloud.google.com/go/alloydbconn/driver/pgxv5": {"RegisterDriver"},
		},
		optOuts: map[string]string{"WithOptOutOfBuiltInTelemetry": "", "WithHTTPClient": ""},
		why: "alloydbconn exports built-in telemetry to monitoring.googleapis.com unless it is given " +
			"alloydbconn.WithOptOutOfBuiltInTelemetry(), and NewDialer still opens a Cloud Monitoring gRPC client " +
			"unless alloydbconn.WithHTTPClient makes it fail to start",
	},
}

// goFilesForChecks is every Go file of the repository outside third_party,
// tracked or new (untracked and not ignored), so a check sees a file before
// it is committed.
func goFilesForChecks(t *testing.T, root string) []string {
	t.Helper()
	out, err := exec.Command("git", "-C", root, "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", "*.go").Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}
	seen := map[string]bool{}
	var files []string
	for _, f := range strings.Split(strings.TrimRight(string(out), "\x00"), "\x00") {
		rel := filepath.ToSlash(f)
		if rel == "" || seen[rel] || strings.HasPrefix(rel, "third_party/") {
			continue
		}
		if _, err := os.Stat(filepath.Join(root, rel)); err != nil {
			continue // deleted in the worktree
		}
		seen[rel] = true
		files = append(files, rel)
	}
	sort.Strings(files)
	return files
}

// TestSQLConnectorsOptOutOfTelemetry: every Cloud SQL and AlloyDB Go
// connector dialer in the repository, product, tools and tests alike, is made
// with its built-in telemetry export off. A dialer's options are checked
// where they are written: in the call, in a helper of the same package that
// returns them (connectorOptions, alloyDBIAMDialerOptions), or in the local
// variable the call spreads; a function that only passes its own variadic
// options through is checked at its callers instead.
func TestSQLConnectorsOptOutOfTelemetry(t *testing.T) {
	root := repoRoot(t)
	files := goFilesForChecks(t, root)
	if len(files) < 100 {
		t.Fatalf("found only %d Go files: is this the repository?", len(files))
	}
	srcs := map[string][]byte{}
	for _, rel := range files {
		src, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		srcs[rel] = src
	}
	sinks := 0
	for _, p := range connectorTelemetryProblems(t, srcs, &sinks) {
		t.Error(p)
	}
	if sinks < 10 {
		t.Errorf("found only %d connector dialers; the check is not finding them", sinks)
	}
}

// connectorTelemetryProblems checks srcs (path -> Go source) and returns one
// line per dialer made without its family's opt-outs. sinks counts the
// dialer calls it checked.
func connectorTelemetryProblems(t *testing.T, srcs map[string][]byte, sinks *int) []string {
	t.Helper()
	type pfile struct {
		rel   string
		fset  *token.FileSet
		file  *ast.File
		local map[string]string // local import name -> path
	}
	byDir := map[string][]*pfile{}
	var names []string
	for rel := range srcs {
		names = append(names, rel)
	}
	sort.Strings(names)
	for _, rel := range names {
		src := srcs[rel]
		if !strings.Contains(string(src), "cloudsqlconn") && !strings.Contains(string(src), "alloydbconn") {
			continue
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}
		local := map[string]string{}
		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			n := path.Base(p)
			if imp.Name != nil {
				n = imp.Name.Name
			}
			local[n] = p
		}
		byDir[path.Dir(rel)] = append(byDir[path.Dir(rel)], &pfile{rel, fset, f, local})
	}
	var problems []string
	dirs := make([]string, 0, len(byDir))
	for d := range byDir {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	for _, fam := range connectorFamilies {
		for _, dir := range dirs {
			pfs := byDir[dir]
			// found is the set of fam's opt-outs n contains, given the
			// package's helpers that return all of them.
			var helpers map[string]bool
			found := func(pf *pfile, n ast.Node) map[string]bool {
				got := map[string]bool{}
				ast.Inspect(n, func(n ast.Node) bool {
					c, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					switch fn := c.Fun.(type) {
					case *ast.SelectorExpr:
						id, ok := fn.X.(*ast.Ident)
						if !ok || pf.local[id.Name] != fam.root {
							return true
						}
						want, ok := fam.optOuts[fn.Sel.Name]
						if !ok {
							return true
						}
						if want == "" {
							got[fn.Sel.Name] = true
						} else if len(c.Args) == 1 {
							if a, ok := c.Args[0].(*ast.Ident); ok && a.Name == want {
								got[fn.Sel.Name] = true
							}
						}
					case *ast.Ident:
						if helpers[fn.Name] {
							for o := range fam.optOuts {
								got[o] = true
							}
						}
					}
					return true
				})
				return got
			}
			complete := func(pf *pfile, ns ...ast.Expr) bool {
				got := map[string]bool{}
				for _, n := range ns {
					for o := range found(pf, n) {
						got[o] = true
					}
				}
				return len(got) == len(fam.optOuts)
			}
			// Helpers: functions of the package whose body has every
			// opt-out, directly or through another helper.
			helpers = map[string]bool{}
			for changed := true; changed; {
				changed = false
				for _, pf := range pfs {
					for _, d := range pf.file.Decls {
						fd, ok := d.(*ast.FuncDecl)
						if !ok || fd.Body == nil || helpers[fd.Name.Name] {
							continue
						}
						if len(found(pf, fd.Body)) == len(fam.optOuts) {
							helpers[fd.Name.Name] = true
							changed = true
						}
					}
				}
			}
			// Derived sinks: names of functions that pass their own
			// variadic options through to a sink, checked at their calls.
			derived := map[string]bool{}
			isSink := func(pf *pfile, c *ast.CallExpr) (string, bool) {
				switch fn := c.Fun.(type) {
				case *ast.SelectorExpr:
					if id, ok := fn.X.(*ast.Ident); ok {
						for _, s := range fam.sinks[pf.local[id.Name]] {
							if s == fn.Sel.Name {
								return id.Name + "." + s, true
							}
						}
					}
					if derived[fn.Sel.Name] {
						return fn.Sel.Name, true
					}
				case *ast.Ident:
					if derived[fn.Name] {
						return fn.Name, true
					}
				}
				return "", false
			}
			reported := map[string]bool{}
			dirSinks := 0
			for changed := true; changed; {
				changed = false
				dirSinks = 0
				for _, pf := range pfs {
					var stack []ast.Node
					ast.Inspect(pf.file, func(n ast.Node) bool {
						if n == nil {
							stack = stack[:len(stack)-1]
							return true
						}
						stack = append(stack, n)
						c, ok := n.(*ast.CallExpr)
						if !ok {
							return true
						}
						name, ok := isSink(pf, c)
						if !ok {
							return true
						}
						dirSinks++
						if complete(pf, c.Args...) {
							return true
						}
						pos := pf.fset.Position(c.Pos())
						key := pos.String()
						fail := func(what string) {
							if !reported[key] {
								reported[key] = true
								problems = append(problems, pf.rel+":"+strconv.Itoa(pos.Line)+": "+name+" "+what+": "+fam.why)
							}
						}
						var spread *ast.Ident
						if c.Ellipsis.IsValid() && len(c.Args) > 0 {
							spread, _ = c.Args[len(c.Args)-1].(*ast.Ident)
						}
						if spread == nil {
							fail("is called without the opt-out")
							return true
						}
						// The innermost function, and the outermost
						// declaration, around the call.
						var inner ast.Node
						var innerIdx int
						var outer *ast.FuncDecl
						for i := len(stack) - 1; i >= 0; i-- {
							switch fn := stack[i].(type) {
							case *ast.FuncLit:
								if inner == nil {
									inner, innerIdx = fn, i
								}
							case *ast.FuncDecl:
								if inner == nil {
									inner, innerIdx = fn, i
								}
								outer = fn
							}
						}
						var params *ast.FieldList
						switch fn := inner.(type) {
						case *ast.FuncLit:
							params = fn.Type.Params
						case *ast.FuncDecl:
							params = fn.Type.Params
						}
						isParam := false
						if params != nil {
							for _, f := range params.List {
								for _, n := range f.Names {
									if n.Name == spread.Name {
										isParam = true
									}
								}
							}
						}
						if isParam {
							// A pass-through: its callers are checked.
							var bound []string
							switch fn := inner.(type) {
							case *ast.FuncDecl:
								bound = append(bound, fn.Name.Name)
							case *ast.FuncLit:
								bound = bindingNames(stack[:innerIdx], fn)
							}
							if len(bound) == 0 {
								fail("passes through options from a function whose callers cannot be found")
								return true
							}
							for _, b := range bound {
								if !derived[b] {
									derived[b] = true
									changed = true
								}
							}
							return true
						}
						if outer == nil {
							fail("spreads options defined outside any function")
							return true
						}
						defs := 0
						bad := false
						ast.Inspect(outer.Body, func(n ast.Node) bool {
							var rhs []ast.Expr
							var lhs []ast.Expr
							switch s := n.(type) {
							case *ast.AssignStmt:
								lhs, rhs = s.Lhs, s.Rhs
							case *ast.ValueSpec:
								for _, nm := range s.Names {
									lhs = append(lhs, nm)
								}
								rhs = s.Values
							default:
								return true
							}
							for i, l := range lhs {
								id, ok := l.(*ast.Ident)
								if !ok || id.Name != spread.Name {
									continue
								}
								if len(rhs) != len(lhs) {
									bad = true
									continue
								}
								r := rhs[i]
								if ap, ok := r.(*ast.CallExpr); ok {
									if f, ok := ap.Fun.(*ast.Ident); ok && f.Name == "append" && len(ap.Args) > 0 {
										if x, ok := ap.Args[0].(*ast.Ident); ok && x.Name == spread.Name {
											continue // adds to the list it was given
										}
									}
								}
								defs++
								if !complete(pf, r) {
									bad = true
								}
							}
							return true
						})
						if defs == 0 || bad {
							fail("spreads " + spread.Name + ", which is not always made with the opt-out")
						}
						return true
					})
				}
				// Derived sinks bound to other names (register: pgRegister).
				for _, pf := range pfs {
					ast.Inspect(pf.file, func(n ast.Node) bool {
						switch s := n.(type) {
						case *ast.KeyValueExpr:
							if v, ok := s.Value.(*ast.Ident); ok && derived[v.Name] {
								if k, ok := s.Key.(*ast.Ident); ok && !derived[k.Name] {
									derived[k.Name] = true
									changed = true
								}
							}
						case *ast.AssignStmt:
							for i, r := range s.Rhs {
								if v, ok := r.(*ast.Ident); ok && derived[v.Name] && i < len(s.Lhs) {
									if k := lastName(s.Lhs[i]); k != "" && !derived[k] {
										derived[k] = true
										changed = true
									}
								}
							}
						}
						return true
					})
				}
			}
			*sinks += dirSinks
			// A sink used as a value escapes the check.
			for _, pf := range pfs {
				calls := map[ast.Expr]bool{}
				ast.Inspect(pf.file, func(n ast.Node) bool {
					if c, ok := n.(*ast.CallExpr); ok {
						calls[c.Fun] = true
					}
					return true
				})
				ast.Inspect(pf.file, func(n ast.Node) bool {
					sel, ok := n.(*ast.SelectorExpr)
					if !ok || calls[sel] {
						return true
					}
					if id, ok := sel.X.(*ast.Ident); ok {
						for _, s := range fam.sinks[pf.local[id.Name]] {
							if s == sel.Sel.Name {
								problems = append(problems, pf.rel+":"+strconv.Itoa(pf.fset.Position(sel.Pos()).Line)+": "+
									id.Name+"."+s+" is used as a value; call it with the opt-out: "+fam.why)
							}
						}
					}
					return true
				})
			}
		}
	}
	sort.Strings(problems)
	return problems
}

// bindingNames is the name fn is bound to, from the nodes around it
// (stack, outermost first): a struct field key, or an assigned variable or
// field.
func bindingNames(stack []ast.Node, fn *ast.FuncLit) []string {
	if len(stack) == 0 {
		return nil
	}
	switch p := stack[len(stack)-1].(type) {
	case *ast.KeyValueExpr:
		if p.Value == fn {
			if k, ok := p.Key.(*ast.Ident); ok {
				return []string{k.Name}
			}
		}
	case *ast.AssignStmt:
		for i, r := range p.Rhs {
			if r == fn && i < len(p.Lhs) {
				if n := lastName(p.Lhs[i]); n != "" {
					return []string{n}
				}
			}
		}
	case *ast.ValueSpec:
		for i, r := range p.Values {
			if r == fn && i < len(p.Names) {
				return []string{p.Names[i].Name}
			}
		}
	}
	return nil
}

func lastName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return x.Sel.Name
	}
	return ""
}

// The check accepts each way the repository writes a dialer's options and
// refuses a dialer made without them, through a pass-through too.
func TestConnectorTelemetryProblemsFindsMissingOptOuts(t *testing.T) {
	src := `package p

import (
	"net/http"

	"cloud.google.com/go/alloydbconn"
	sqlc "cloud.google.com/go/cloudsqlconn"
	"cloud.google.com/go/cloudsqlconn/postgres/pgxv5"
)

func helper() []sqlc.Option { return []sqlc.Option{sqlc.WithBuiltInMetrics(false)} }

func wrapped(extra ...sqlc.Option) []sqlc.Option { return append(helper(), extra...) }

func passThrough(n string, o ...sqlc.Option) { _, _ = pgxv5.RegisterDriver(n, o...) }

type eng struct{ register func(string, ...sqlc.Option) }

var e = eng{register: func(n string, o ...sqlc.Option) { _, _ = pgxv5.RegisterDriver(n, o...) }}
var e2 = eng{register: passThrough}

func f() {
	_, _ = sqlc.NewDialer(nil, sqlc.WithBuiltInMetrics(false))
	_, _ = sqlc.NewDialer(nil, helper()...)
	_, _ = sqlc.NewDialer(nil, wrapped(sqlc.WithIAMAuthN())...)
	opts := helper()
	opts = append(opts, sqlc.WithIAMAuthN())
	_, _ = sqlc.NewDialer(nil, opts...)
	_, _ = sqlc.NewDialer(nil)
	_, _ = sqlc.NewDialer(nil, sqlc.WithBuiltInMetrics(true))
	bare := []sqlc.Option{sqlc.WithIAMAuthN()}
	_, _ = sqlc.NewDialer(nil, bare...)
	passThrough("a", helper()...)
	passThrough("b")
	e.register("c", helper()...)
	e2.register("d", sqlc.WithIAMAuthN())
	reg := pgxv5.RegisterDriver
	_ = reg
	_, _ = alloydbconn.NewDialer(nil, alloydbconn.WithOptOutOfBuiltInTelemetry(), alloydbconn.WithHTTPClient(&http.Client{}))
	_, _ = alloydbconn.NewDialer(nil, alloydbconn.WithOptOutOfBuiltInTelemetry())
}
`
	n := 0
	got := connectorTelemetryProblems(t, map[string][]byte{"p/p.go": []byte(src)}, &n)
	var lines []string
	for _, p := range got {
		lines = append(lines, strings.SplitN(p, " ", 3)[0]+" "+strings.SplitN(p, " ", 3)[1])
	}
	want := []string{
		"p/p.go:29: sqlc.NewDialer",
		"p/p.go:30: sqlc.NewDialer",
		"p/p.go:32: sqlc.NewDialer",
		"p/p.go:34: passThrough",
		"p/p.go:36: register",
		"p/p.go:37: pgxv5.RegisterDriver",
		"p/p.go:40: alloydbconn.NewDialer",
	}
	sort.Strings(want)
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Errorf("problems:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
