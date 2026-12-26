package repo

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// A compat test skips where a variable it needs is not set, so one that
// needs a variable no shard it is given to exports runs nowhere and is
// green everywhere. ci.yml's "every compat test ran in a shard" finds that,
// from the logs at the end of a full run: five tests were found that way in
// run 51976378119, two of them the only checks that a credential is asked
// for. This finds it from the source: the variables each test asks for
// whatever happens (its own statements and its helpers', in order, not
// those in a branch, a loop, a closure or a subtest) against the TEST_VARS
// of each shard whose patterns give it the test.
//
// It is a lower bound: a requirement in a branch or in a type's method, a
// skip for another reason (Docker, the platform), and a variable
// compat-env.sh does not know are the coverage job's to find.

// compatNeed is one requirement: any of vars satisfies it.
type compatNeed struct {
	vars []string
	pos  token.Position
	// stmt is the index of the test's top-level statement that asks.
	stmt int
}

func (n compatNeed) String() string {
	return fmt.Sprintf("%s (%s:%d)", strings.Join(n.vars, " or "), filepath.Base(n.pos.Filename), n.pos.Line)
}

// compatSource is test/compat parsed for what its tests require.
type compatSource struct {
	fset   *token.FileSet
	funcs  map[string]*ast.FuncDecl
	consts map[string]string
}

func parseCompatSource(t *testing.T, srcs map[string][]byte) *compatSource {
	t.Helper()
	c := &compatSource{fset: token.NewFileSet(), funcs: map[string]*ast.FuncDecl{}, consts: map[string]string{}}
	for name, src := range srcs {
		f, err := parser.ParseFile(c.fset, name, src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Recv == nil && d.Body != nil {
					c.funcs[d.Name.Name] = d
				}
			case *ast.GenDecl:
				if d.Tok != token.CONST {
					continue
				}
				for _, s := range d.Specs {
					vs := s.(*ast.ValueSpec)
					for i, n := range vs.Names {
						if i < len(vs.Values) {
							if l, ok := vs.Values[i].(*ast.BasicLit); ok && l.Kind == token.STRING {
								c.consts[n.Name], _ = strconv.Unquote(l.Value)
							}
						}
					}
				}
			}
		}
	}
	return c
}

// needWalk follows one test. set has the variables the test has set itself
// (shardEndpoint, t.Setenv).
type needWalk struct {
	c     *compatSource
	set   map[string]bool
	needs []compatNeed
	stmt  int
}

// needs is what test asks for unconditionally.
func (c *compatSource) needs(test string) []compatNeed {
	w := &needWalk{c: c, set: map[string]bool{}}
	fn := c.funcs[test]
	w.body(fn.Body.List, map[string]string{}, 0)
	return w.needs
}

func (w *needWalk) add(pos token.Pos, vars ...string) {
	for _, v := range vars {
		if v == "" || w.set[v] {
			return
		}
	}
	w.needs = append(w.needs, compatNeed{vars: vars, pos: w.c.fset.Position(pos), stmt: w.stmt})
}

// str is a string expression's value: a literal, a constant, or a
// parameter whose argument was one (env); "" when not known.
func (w *needWalk) str(e ast.Expr, env map[string]string) string {
	switch e := e.(type) {
	case *ast.BasicLit:
		s, _ := strconv.Unquote(e.Value)
		return s
	case *ast.Ident:
		if v, ok := env[e.Name]; ok {
			return v
		}
		return w.c.consts[e.Name]
	}
	return ""
}

// body walks statements in order, up to the first branch that may return.
func (w *needWalk) body(list []ast.Stmt, env map[string]string, depth int) {
	reads := map[string]string{} // a local variable to the variable it was read from
	for i, s := range list {
		if depth == 0 {
			w.stmt = i
		}
		switch s := s.(type) {
		case *ast.IfStmt:
			if s.Init != nil {
				w.simple(s.Init, env, reads, depth)
			}
			w.calls(s.Cond, env, depth)
			if endsInSkip(s.Body) {
				for _, v := range w.emptyIn(s.Cond, env, reads) {
					w.add(s.Pos(), v)
				}
			}
			w.setenvs(s, env)
			if mayReturn(s) {
				return
			}
		case *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt, *ast.LabeledStmt, *ast.BlockStmt:
			w.setenvs(s, env)
			if mayReturn(s) {
				return
			}
		case *ast.DeferStmt, *ast.GoStmt:
		case *ast.ReturnStmt:
			w.calls(s, env, depth)
			return
		default:
			w.simple(s, env, reads, depth)
		}
	}
}

// setenvs takes a variable set in a branch as set: whether it is depends
// on the run, and only what is certain is reported.
func (w *needWalk) setenvs(n ast.Node, env map[string]string) {
	ast.Inspect(n, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok || len(c.Args) != 2 {
			return true
		}
		if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Setenv" {
			w.set[w.str(c.Args[0], env)] = true
		}
		return true
	})
}

// simple is a statement with no body: its calls, and the reads it keeps.
func (w *needWalk) simple(s ast.Stmt, env, reads map[string]string, depth int) {
	w.calls(s, env, depth)
	as, ok := s.(*ast.AssignStmt)
	if !ok || len(as.Lhs) != len(as.Rhs) {
		return
	}
	for i, l := range as.Lhs {
		if id, ok := l.(*ast.Ident); ok {
			reads[id.Name] = w.getenv(as.Rhs[i], env)
		}
	}
}

// getenv is X in os.Getenv(X), trimmed or not.
func (w *needWalk) getenv(e ast.Expr, env map[string]string) string {
	if c, ok := unwrapTrim(e).(*ast.CallExpr); ok && isSel(c.Fun, "os", "Getenv") && len(c.Args) == 1 {
		return w.str(c.Args[0], env)
	}
	return ""
}

// emptyIn are the variables whose emptiness alone makes cond true.
func (w *needWalk) emptyIn(cond ast.Expr, env, reads map[string]string) []string {
	switch e := cond.(type) {
	case *ast.ParenExpr:
		return w.emptyIn(e.X, env, reads)
	case *ast.BinaryExpr:
		switch e.Op {
		case token.LOR:
			return append(w.emptyIn(e.X, env, reads), w.emptyIn(e.Y, env, reads)...)
		case token.EQL:
			if !isEmptyString(e.Y) {
				return nil
			}
			if v := w.getenv(e.X, env); v != "" {
				return []string{v}
			}
			if id, ok := unwrapTrim(e.X).(*ast.Ident); ok && reads[id.Name] != "" {
				return []string{reads[id.Name]}
			}
		}
	}
	return nil
}

// calls follows the calls n makes, in order, outside closures and the
// right of && and ||.
func (w *needWalk) calls(n ast.Node, env map[string]string, depth int) {
	ast.Inspect(n, func(n ast.Node) bool {
		switch e := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.BinaryExpr:
			if e.Op == token.LAND || e.Op == token.LOR {
				w.calls(e.X, env, depth)
				return false
			}
		case *ast.CallExpr:
			for _, a := range e.Args {
				w.calls(a, env, depth)
			}
			w.call(e, env, depth)
			return false
		}
		return true
	})
}

func (w *needWalk) call(e *ast.CallExpr, env map[string]string, depth int) {
	arg := func(i int) string {
		if i < len(e.Args) {
			return w.str(e.Args[i], env)
		}
		return ""
	}
	if sel, ok := e.Fun.(*ast.SelectorExpr); ok {
		w.calls(sel.X, env, depth)
		if sel.Sel.Name == "Setenv" && len(e.Args) == 2 {
			w.set[arg(0)] = true
		}
		if sel.Sel.Name == "Endpoint" && len(e.Args) == 1 {
			w.add(e.Pos(), arg(0))
		}
		return
	}
	id, ok := e.Fun.(*ast.Ident)
	if !ok {
		return
	}
	switch id.Name {
	case "runShardEndpoint":
		w.add(e.Pos(), arg(1), arg(2))
		return
	case "shardEndpoint":
		w.add(e.Pos(), arg(1), arg(2))
		w.set[arg(2)] = true
		return
	case "scaleShardEndpoint":
		w.add(e.Pos(), arg(1))
		w.set[arg(2)] = true
		return
	}
	fn := w.c.funcs[id.Name]
	if fn == nil || depth > 12 {
		return
	}
	inner := map[string]string{}
	i := 0
	for _, f := range fn.Type.Params.List {
		for _, n := range f.Names {
			inner[n.Name] = arg(i)
			i++
		}
	}
	w.body(fn.Body.List, inner, depth+1)
}

// endsInSkip reports a block whose last statement is t.Skip or t.Skipf.
func endsInSkip(b *ast.BlockStmt) bool {
	if len(b.List) == 0 {
		return false
	}
	x, ok := b.List[len(b.List)-1].(*ast.ExprStmt)
	if !ok {
		return false
	}
	c, ok := x.X.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := c.Fun.(*ast.SelectorExpr)
	return ok && (sel.Sel.Name == "Skip" || sel.Sel.Name == "Skipf")
}

// mayReturn reports a return inside n, outside closures.
func mayReturn(n ast.Node) bool {
	found := false
	ast.Inspect(n, func(n ast.Node) bool {
		switch n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			found = true
		}
		return !found
	})
	return found
}

// missingNeeds is what needs asks for that vars, a shard's TEST_VARS, does
// not export; a variable known does not list is not judged.
func missingNeeds(needs []compatNeed, vars string, known map[string]bool) []compatNeed {
	has := map[string]bool{}
	for _, v := range strings.Split(vars, ",") {
		has["CLOUDBURROW_TEST_"+v] = true
	}
	var out []compatNeed
	for _, n := range needs {
		met := false
		for _, v := range n.vars {
			met = met || has[v] || !known[v]
		}
		if !met {
			out = append(out, n)
		}
	}
	return out
}

// compatNeverTests is the coverage job's list of tests no shard runs, each
// with its reason there.
func compatNeverTests(t *testing.T) *regexp.Regexp {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^\s+never='([^']+)'`).FindAllSubmatch(raw, -1)
	if len(m) != 1 {
		t.Fatalf("ci.yml sets never= %d times, want once", len(m))
	}
	return regexp.MustCompile(string(m[0][1]))
}

// TestEveryCompatTestHasAShardThatServesIt: every compat test is given to
// at least one shard, nightly ones included, that exports every variable
// the test requires.
func TestEveryCompatTestHasAShardThatServesIt(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	files, err := filepath.Glob(filepath.Join("..", "compat", "*.go"))
	if err != nil || len(files) == 0 {
		t.Fatalf("test/compat: %d files, %v", len(files), err)
	}
	srcs := map[string][]byte{}
	for _, f := range files {
		if srcs[f], err = os.ReadFile(f); err != nil {
			t.Fatal(err)
		}
	}
	c := parseCompatSource(t, srcs)

	var names []string
	for n := range compatTestNames(t) {
		names = append(names, n)
	}
	sort.Strings(names)
	list := filepath.Join(t.TempDir(), "compat.list")
	if err := os.WriteFile(list, []byte(strings.Join(names, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "compat-shards.sh"))
	if err != nil {
		t.Fatal(err)
	}
	// Each shard's variables, then its tests. The restart probes and the
	// tests a step of ci.yml runs by name have variables of their own.
	prog := `set -eu; . "$1"
for s in $COMPAT_SHARDS $COMPAT_NIGHTLY_SHARDS; do
  [ "$s" != acceptance ] || continue
  compat_shard "$s"
  echo "shard $s $TEST_VARS"
  for x in $SETUP_TESTS $PROBE_TESTS $STEP_TESTS; do echo "own $x"; done
  compat_part_candidates "$s" "$2" /dev/null | awk '$1 == "c" { print "test " $2 }'
done`
	cmd := exec.Command(bash, "-c", prog, "bash", script, list)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("the shards' tests: %v\n%s", err, stderr.String())
	}
	type shard struct{ name, vars string }
	given, own := map[string][]shard{}, map[string]bool{}
	var cur shard
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Fields(line)
		switch f[0] {
		case "shard":
			cur = shard{f[1], f[2]}
		case "own":
			own[f[1]] = true
		case "test":
			given[f[1]] = append(given[f[1]], cur)
		}
	}
	known := map[string]bool{}
	for v := range compatEnvVars(t) {
		known[v] = true
	}
	never := compatNeverTests(t)
	judged := 0
	for _, n := range names {
		if never.MatchString(n) || own[n] {
			continue
		}
		judged++
		needs := c.needs(n)
		if len(given[n]) == 0 {
			t.Errorf("%s: no shard's patterns (scripts/compat-shards.sh) give it the test, and ci.yml's never= does not list it", n)
			continue
		}
		var best []compatNeed
		where, ok := "", false
		for _, s := range given[n] {
			miss := missingNeeds(needs, s.vars, known)
			if len(miss) == 0 {
				ok = true
				break
			}
			if where == "" || len(miss) < len(best) {
				best, where = miss, s.name
			}
		}
		if !ok {
			t.Errorf("%s would skip in every shard it is given to (%d); nearest is %s, which does not export %v: export it there (TEST_VARS), or give the test to a shard that does (scripts/compat-shards.sh)",
				n, len(given[n]), where, best)
		}
	}
	if judged < 1000 {
		t.Errorf("judged %d tests; the shards' lists or the source were not read", judged)
	}
}

// compatEnvVars is every variable compat-env.sh can export.
func compatEnvVars(t *testing.T) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "compat-env.sh"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)\nALL=\(\n(.*?)\n\)`).FindSubmatch(raw)
	if m == nil {
		t.Fatal("compat-env.sh has no ALL=( ... ) list")
	}
	vars := map[string]bool{}
	for _, v := range strings.Fields(string(m[1])) {
		vars["CLOUDBURROW_TEST_"+v] = true
	}
	return vars
}

// The check finds planted tests that no variables of their shard satisfy,
// and passes those it must.
func TestCompatNeedsFindPlantedTests(t *testing.T) {
	const header = `package compat

const EnvA = "CLOUDBURROW_TEST_A"
const EnvB = "CLOUDBURROW_TEST_B"

func clientB(t *testing.T, h *Harness) string { t.Helper(); return h.Endpoint(EnvB) }
func client(h *Harness, env string) string { return h.Endpoint(env) }
func optionalB(h *Harness) string {
	if os.Getenv(EnvB) == "" {
		return ""
	}
	return h.Endpoint(EnvB)
}
`
	known := map[string]bool{"CLOUDBURROW_TEST_A": true, "CLOUDBURROW_TEST_B": true, "CLOUDBURROW_TEST_RUN_B": true}
	for _, c := range []struct{ name, body, vars, want string }{
		{"asked", `h.Endpoint(EnvB)`, "A", "CLOUDBURROW_TEST_B"},
		{"exported", `h.Endpoint(EnvB)`, "A,B", ""},
		{"asked by a helper halfway", `h.Endpoint(EnvA); work(); if x := clientB(t, h); x == "" { t.Fatal() }`, "A", "CLOUDBURROW_TEST_B"},
		{"named to a helper", `client(h, EnvB)`, "A", "CLOUDBURROW_TEST_B"},
		{"asked in a condition", `if h.Endpoint(EnvB) != "" { work() }`, "A", "CLOUDBURROW_TEST_B"},
		{"skipped on", `b := strings.TrimSpace(os.Getenv(EnvB)); if b == "" { t.Skip() }`, "A", "CLOUDBURROW_TEST_B"},
		{"one of two skipped on", `if os.Getenv(EnvA) == "" || os.Getenv(EnvB) == "" { t.Skip() }`, "A", "CLOUDBURROW_TEST_B"},
		{"skipped on both empty", `if os.Getenv(EnvA) == "" && os.Getenv(EnvB) == "" { t.Skip() }`, "A", ""},
		{"the shard's own", `runShardEndpoint(h, "CLOUDBURROW_TEST_RUN_B", EnvB)`, "RUN_B", ""},
		{"the shard's own, read as the shared one", `runShardEndpoint(h, "CLOUDBURROW_TEST_RUN_B", EnvB); clientB(t, h)`, "RUN_B", "CLOUDBURROW_TEST_B"},
		{"the shard's own, set as the shared one", `shardEndpoint(h, "CLOUDBURROW_TEST_RUN_B", EnvB); clientB(t, h)`, "RUN_B", ""},
		{"set by the test", `if v := os.Getenv("CLOUDBURROW_TEST_RUN_B"); v != "" { t.Setenv(EnvB, v) }; clientB(t, h)`, "RUN_B", ""},
		{"set too late", `clientB(t, h); shardEndpoint(h, "CLOUDBURROW_TEST_RUN_B", EnvB)`, "RUN_B", "CLOUDBURROW_TEST_B"},
		{"in a branch", `if os.Getenv(EnvB) != "" { h.Endpoint(EnvB) }`, "A", ""},
		{"optional helper", `optionalB(h)`, "A", ""},
		{"in a subtest", `t.Run("x", func(t *testing.T) { h.For(t).Endpoint(EnvB) })`, "A", ""},
		{"unknown to compat-env.sh", `h.Endpoint("CLOUDBURROW_TEST_ELSEWHERE")`, "A", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := parseCompatSource(t, map[string][]byte{"planted_test.go": []byte(header + "func TestP(t *testing.T) { h := New(t); " + c.body + " }\n")})
			got := missingNeeds(src.needs("TestP"), c.vars, known)
			if c.want == "" && len(got) != 0 || c.want != "" && (len(got) != 1 || got[0].vars[0] != c.want) {
				t.Errorf("missing %v, want %q", got, c.want)
			}
		})
	}
}
