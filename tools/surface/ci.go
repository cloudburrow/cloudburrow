package main

import (
	"bufio"
	"bytes"
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// A method is only tested by a compat test that runs on main CI. A test can
// be in test/compat, drive the official SDK and claim the method, and still
// never run there: no shard of ci.yml's compat job (nor of the nightly
// workflow's) selects it, or every shard that selects it skips it, because
// it waits for a switch no CI job sets: a licence only the end user may
// accept (CLOUDBURROW_ACCEPT_MSSQL_EULA), a Mac's GPU (CLOUDBURROW_TEST_METAL
// and runtime.GOOS), an endpoint that shard's instance does not serve.
//
// ciRuns answers which, from the shard planner itself: scripts/compat-shards.sh
// is sourced by bash, as ci.yml's compat job and nightly-sql-ephemeral.yml
// source it, and asked, for every shard, which compat tests it selects
// (compat_part_candidates and its STEP_TESTS) and which variables its
// instance exports (TEST_VARS, through scripts/compat-env.sh) or the shard
// exports itself. Each selected test is then read, with every helper it
// calls first, for a skip it cannot get past under that shard's
// environment: an `if` on os.Getenv or runtime.GOOS that is true there and
// skips, or a Harness.Endpoint of a variable the shard does not export.
// Only a skip that is certain counts: a condition this reader cannot decide
// is taken to let the test run.
type ciRuns struct {
	// never maps a compat test that runs on no CI shard to why.
	never map[string]neverRun
}

// neverRun is why a test never runs on CI.
type neverRun struct {
	// Why, for the docs: "no CI shard selects it", or the guard's
	// variables ("CLOUDBURROW_ACCEPT_MSSQL_EULA is never set on CI").
	Why string
	// Licence is the CLOUDBURROW_ACCEPT_* variable the test waits for,
	// when a licence or terms only the end user may accept gate it: an
	// opt-in CloudBurrow builds but never accepts, so never runs on CI.
	Licence string
}

// runs reports whether the named compat test runs on main CI; with no
// ciRuns, every test does.
func (c *ciRuns) runs(test string) bool {
	if c == nil {
		return true
	}
	_, never := c.never[test]
	return !never
}

func (c *ciRuns) anyRuns(tests []string) bool {
	for _, t := range tests {
		if c.runs(t) {
			return true
		}
	}
	return false
}

// running are the tests that run on CI, in order.
func (c *ciRuns) running(tests []string) []string {
	var out []string
	for _, t := range tests {
		if c.runs(t) {
			out = append(out, t)
		}
	}
	return out
}

// licence is the CLOUDBURROW_ACCEPT_* variable one of the tests waits
// for, when one does.
func (c *ciRuns) licence(tests []string) string {
	if c == nil {
		return ""
	}
	for _, t := range tests {
		if l := c.never[t].Licence; l != "" {
			return l
		}
	}
	return ""
}

// ciShard is one shard's selection and environment.
type ciShard struct {
	name  string
	tests map[string]bool
	env   map[string]string // variable → value; "\x00" where only set is known
}

// valueUnknown: set, to a value this reader does not know; valueMaybe:
// perhaps set, perhaps not (a variable a workflow assigns on some step).
const (
	valueUnknown = "\x00"
	valueMaybe   = "\x01"
)

// ciWorkflows are the workflows whose compat jobs run main's tests: ci.yml
// on every push to main, nightly-sql-ephemeral.yml on main every night
// (COMPAT_NIGHTLY_SHARDS).
var ciWorkflows = []string{".github/workflows/ci.yml", ".github/workflows/nightly-sql-ephemeral.yml"}

// shardProgram prints, for every shard, its selected compat tests and the
// variables it sets. $1 is compat-shards.sh, $2 the test list.
const shardProgram = `set -eu
. "$1"
for v in $(compat_probe_expect present /probe | cut -d= -f1); do echo "g	$v"; done
for s in $COMPAT_SHARDS $COMPAT_NIGHTLY_SHARDS; do
  echo "s	$s"
  ( : > "$3"
    compat_part_candidates "$s" "$2" "$3" | awk -F '\t' '$1 == "c" { print "c\t" $2 }'
    compat_shard "$s"
    for x in $STEP_TESTS; do echo "c	$x"; done
    for v in $(echo "$TEST_VARS" | tr ',' ' '); do echo "v	CLOUDBURROW_TEST_$v"; done
    compat_setup_exports "$s" /probe
    env | grep '^CLOUDBURROW_' | sed 's/^/e	/' || true )
done
`

func loadCIRuns(root string, code *compatCode) (*ciRuns, error) {
	tests := code.testNames()
	tmp, err := os.MkdirTemp("", "surface-ci")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	list := filepath.Join(tmp, "compat.list")
	if err := os.WriteFile(list, []byte(strings.Join(tests, "\n")+"\n"), 0o644); err != nil {
		return nil, err
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		return nil, fmt.Errorf("bash is needed to read scripts/compat-shards.sh, the CI shard planner: %w", err)
	}
	script, err := filepath.Abs(filepath.Join(root, "scripts", "compat-shards.sh"))
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bash, "-c", shardProgram, "bash", script, list, filepath.Join(tmp, "browser.list"))
	// A clean environment: the developer's own CLOUDBURROW_* variables
	// are not CI's.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + tmp, "LC_ALL=C"}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("scripts/compat-shards.sh: %v\n%s", err, stderr.String())
	}
	global, err := workflowVars(root)
	if err != nil {
		return nil, err
	}
	var shards []*ciShard
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		kind, val, ok := strings.Cut(sc.Text(), "\t")
		if !ok {
			continue
		}
		if kind == "g" {
			global[val] = valueMaybe
			continue
		}
		if kind == "s" {
			shards = append(shards, &ciShard{name: val, tests: map[string]bool{}, env: map[string]string{}})
			continue
		}
		if len(shards) == 0 {
			continue
		}
		s := shards[len(shards)-1]
		switch kind {
		case "c":
			s.tests[val] = true
		case "v":
			if _, ok := s.env[val]; !ok {
				s.env[val] = valueUnknown
			}
		case "e":
			k, v, _ := strings.Cut(val, "=")
			s.env[k] = v
		}
	}
	if len(shards) == 0 {
		return nil, fmt.Errorf("scripts/compat-shards.sh lists no shards")
	}
	for _, s := range shards {
		for k, v := range global {
			if _, ok := s.env[k]; !ok {
				s.env[k] = v
			}
		}
	}
	return code.ciRuns(tests, shards), nil
}

// workflowVars are the CLOUDBURROW_* variables the CI workflows, and the
// scripts they run, assign anywhere outside a comment (`X=...`, `X: ...`):
// perhaps set on every shard, so a guard on one is never certain.
func workflowVars(root string) (map[string]string, error) {
	assign := regexp.MustCompile(`\b(CLOUDBURROW_[A-Z0-9_]*[A-Z0-9])(=|: )`)
	script := regexp.MustCompile(`(?:\.github/)?scripts/[A-Za-z0-9_.-]+\.sh`)
	out := map[string]string{}
	seen := map[string]bool{}
	queue := append([]string{}, ciWorkflows...)
	queue = append(queue, "scripts/compat-shards.sh")
	for len(queue) > 0 {
		f := queue[0]
		queue = queue[1:]
		if seen[f] {
			continue
		}
		seen[f] = true
		b, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			if os.IsNotExist(err) && !slices.Contains(ciWorkflows, f) {
				continue // a script named in a comment or a message
			}
			return nil, err
		}
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			for _, m := range assign.FindAllStringSubmatch(line, -1) {
				out[m[1]] = valueMaybe
			}
			queue = append(queue, script.FindAllString(line, -1)...)
		}
	}
	return out, nil
}

// testNames are package compat's test functions: TestX(t *testing.T).
func (c *compatCode) testNames() []string {
	var out []string
	for name, fns := range c.funcs {
		if !strings.HasPrefix(name, "Test") || name == "TestMain" {
			continue
		}
		for _, fn := range fns {
			if fn.Recv == nil && fn.Type.Params != nil && len(fn.Type.Params.List) == 1 {
				out = append(out, name)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

func (c *compatCode) ciRuns(tests []string, shards []*ciShard) *ciRuns {
	// The variables some shard certainly sets: a skip on one of the
	// others says more about the test than a shard's missing endpoint.
	exported := map[string]bool{"runtime.GOOS": false}
	for _, s := range shards {
		for k, v := range s.env {
			if v != valueMaybe {
				exported[k] = true
			}
		}
	}
	r := &ciRuns{never: map[string]neverRun{}}
	for _, t := range tests {
		selected, ran := false, false
		var reasons [][]string
		for _, s := range shards {
			if !s.tests[t] {
				continue
			}
			selected = true
			env := make(map[string]string, len(s.env))
			for k, v := range s.env {
				env[k] = v
			}
			g := &guardReader{c: c, env: env}
			skip, vars := g.skips(t, nil, 0)
			if !skip {
				ran = true
				break
			}
			sort.Strings(vars)
			reasons = append(reasons, dedupe(vars))
		}
		switch {
		case !selected:
			r.never[t] = neverRun{Why: "no CI shard selects it (scripts/compat-shards.sh)"}
		case !ran:
			r.never[t] = neverReason(reasons, exported)
		}
	}
	return r
}

// neverReason picks, of the guards that skipped a test on each shard
// that selects it, the one that says most: a licence's acceptance, then a
// switch or platform no shard sets, then any.
func neverReason(reasons [][]string, exported map[string]bool) neverRun {
	best, score := reasons[0], -1
	for _, vars := range reasons {
		sc := 0
		for _, v := range vars {
			switch {
			case strings.HasPrefix(v, "CLOUDBURROW_ACCEPT_"):
				sc = max(sc, 2)
			case !exported[v]:
				sc = max(sc, 1)
			}
		}
		if sc > score {
			best, score = vars, sc
		}
	}
	nr := neverRun{}
	for _, v := range best {
		if strings.HasPrefix(v, "CLOUDBURROW_ACCEPT_") {
			nr.Licence = v
		}
	}
	switch {
	case nr.Licence != "":
		nr.Why = nr.Licence + " is never set on CI: the end user accepts those terms, CloudBurrow never does"
	case len(best) == 0:
		nr.Why = "skips on every CI shard that selects it"
	default:
		nr.Why = "skips on every CI shard that selects it: its guard on " + strings.Join(best, ", ")
	}
	return nr
}

// guardReader reads a test, and the helpers it calls first, for a skip it
// is certain to take under one shard's environment.
type guardReader struct {
	c   *compatCode
	env map[string]string
}

// sval is a string a guard compares: known, or only known to be non-empty
// (a variable the shard sets to a value this reader does not know).
type sval struct {
	known    bool
	s        string
	nonEmpty bool
}

type tri int

const (
	triUnknown tri = iota
	triFalse
	triTrue
)

// skips reports whether the named function, called with args under
// g.env, certainly skips before it does anything else, and the variables
// behind the skip.
func (g *guardReader) skips(name string, args []sval, depth int) (bool, []string) {
	if depth > 4 {
		return false, nil
	}
	for _, fn := range g.c.funcs[name] {
		if fn.Recv != nil {
			continue
		}
		locals := map[string]sval{}
		i := 0
		for _, f := range fn.Type.Params.List {
			for _, n := range f.Names {
				if i < len(args) && (args[i].known || args[i].nonEmpty) {
					locals[n.Name] = args[i]
				}
				i++
			}
		}
		r, vars := g.scan(fn.Body.List, locals, nil, depth)
		return r == scanSkip, vars
	}
	return false, nil
}

type scanResult int

const (
	scanOn   scanResult = iota // went through: the next statement runs
	scanStop                   // returned, or this reader cannot tell
	scanSkip                   // certainly skipped
)

// scan reads statements in order until one certainly skips, returns or
// does what this reader does not follow. conds are the variables of the
// conditions that led here.
func (g *guardReader) scan(list []ast.Stmt, locals map[string]sval, conds []string, depth int) (scanResult, []string) {
	for _, st := range list {
		switch s := st.(type) {
		case *ast.IfStmt:
			if s.Init != nil {
				if skip, vars := g.callsSkip(s.Init, locals, depth); skip {
					return scanSkip, append(conds, vars...)
				}
				g.bind(s.Init, locals)
			}
			var vars []string
			switch g.evalBool(s.Cond, locals, &vars, depth) {
			case triTrue:
				if r, v := g.scan(s.Body.List, locals, append(append([]string{}, conds...), vars...), depth); r != scanOn {
					return r, v
				}
			case triFalse:
				if s.Else != nil {
					if r, v := g.scan(elseList(s.Else), locals, append(append([]string{}, conds...), vars...), depth); r != scanOn {
						return r, v
					}
				}
			default:
				if hasReturn(s.Body) || (s.Else != nil && hasReturn(s.Else)) {
					return scanStop, nil
				}
			}
		case *ast.ReturnStmt:
			if skip, vars := g.callsSkip(s, locals, depth); skip {
				return scanSkip, append(conds, vars...)
			}
			return scanStop, nil
		case *ast.ExprStmt:
			if c, ok := s.X.(*ast.CallExpr); ok {
				if sel, ok := c.Fun.(*ast.SelectorExpr); ok {
					switch sel.Sel.Name {
					case "Skip", "Skipf", "SkipNow":
						return scanSkip, conds
					}
				}
			}
			if skip, vars := g.callsSkip(s, locals, depth); skip {
				return scanSkip, append(conds, vars...)
			}
		case *ast.AssignStmt, *ast.DeclStmt:
			if skip, vars := g.callsSkip(s, locals, depth); skip {
				return scanSkip, append(conds, vars...)
			}
			g.bind(s, locals)
		case *ast.DeferStmt:
		default:
			return scanStop, nil
		}
	}
	return scanOn, nil
}

func elseList(s ast.Stmt) []ast.Stmt {
	if b, ok := s.(*ast.BlockStmt); ok {
		return b.List
	}
	return []ast.Stmt{s}
}

// callsSkip looks at the calls a statement makes, outside function
// literals: a Harness.Endpoint of a variable not set, or a helper that
// certainly skips. A Setenv sets its variable for the rest of the test.
func (g *guardReader) callsSkip(n ast.Node, locals map[string]sval, depth int) (bool, []string) {
	var (
		skip bool
		why  []string
	)
	ast.Inspect(n, func(x ast.Node) bool {
		if skip {
			return false
		}
		switch x := x.(type) {
		case *ast.FuncLit:
			return false
		case *ast.CallExpr:
			switch f := x.Fun.(type) {
			case *ast.SelectorExpr:
				switch {
				case f.Sel.Name == "Endpoint" && len(x.Args) == 1:
					if v := g.evalStr(x.Args[0], locals, nil, depth); v.known {
						if _, set := g.env[v.s]; !set {
							skip, why = true, []string{v.s}
						}
					}
				case f.Sel.Name == "Setenv" && len(x.Args) == 2:
					if v := g.evalStr(x.Args[0], locals, nil, depth); v.known {
						if val := g.evalStr(x.Args[1], locals, nil, depth); val.known {
							g.env[v.s] = val.s
						} else {
							g.env[v.s] = valueUnknown
						}
					}
				}
			case *ast.Ident:
				var args []sval
				for _, a := range x.Args {
					args = append(args, g.evalStr(a, locals, nil, depth))
				}
				if s, vars := g.skips(f.Name, args, depth+1); s {
					skip, why = true, vars
				}
			}
		}
		return true
	})
	return skip, why
}

// bind records `x := <string>` and `x, ok := os.LookupEnv(...)` forms a
// later guard may compare.
func (g *guardReader) bind(n ast.Stmt, locals map[string]sval) {
	a, ok := n.(*ast.AssignStmt)
	if !ok || len(a.Rhs) != 1 {
		return
	}
	if len(a.Lhs) == 1 {
		if id, ok := a.Lhs[0].(*ast.Ident); ok {
			v := g.evalStr(a.Rhs[0], locals, nil, 0)
			if v.known || v.nonEmpty {
				locals[id.Name] = v
			} else {
				delete(locals, id.Name)
			}
		}
	}
}

func (g *guardReader) lookup(name string, vars *[]string) sval {
	if !strings.HasPrefix(name, "CLOUDBURROW_") {
		// Not a variable the shards set or this reader follows (a
		// runner's tool, as CB_OCI_TOOLS): unknown.
		return sval{}
	}
	if vars != nil {
		*vars = append(*vars, name)
	}
	v, ok := g.env[name]
	switch {
	case !ok:
		return sval{known: true}
	case v == valueUnknown:
		return sval{nonEmpty: true}
	case v == valueMaybe:
		return sval{}
	default:
		return sval{known: true, s: v, nonEmpty: v != ""}
	}
}

func (g *guardReader) evalStr(e ast.Expr, locals map[string]sval, vars *[]string, depth int) sval {
	switch e := e.(type) {
	case *ast.ParenExpr:
		return g.evalStr(e.X, locals, vars, depth)
	case *ast.BasicLit:
		if e.Kind == token.STRING {
			if s, err := strconv.Unquote(e.Value); err == nil {
				return sval{known: true, s: s, nonEmpty: s != ""}
			}
		}
	case *ast.Ident:
		if v, ok := locals[e.Name]; ok {
			return v
		}
		if s, ok := g.c.consts[e.Name]; ok {
			return sval{known: true, s: s, nonEmpty: s != ""}
		}
	case *ast.SelectorExpr:
		if id, ok := e.X.(*ast.Ident); ok && id.Name == "runtime" && e.Sel.Name == "GOOS" {
			// The compat jobs run on Linux runners.
			if vars != nil {
				*vars = append(*vars, "runtime.GOOS")
			}
			return sval{known: true, s: "linux", nonEmpty: true}
		}
	case *ast.CallExpr:
		sel, ok := e.Fun.(*ast.SelectorExpr)
		if !ok {
			break
		}
		pkg, ok := sel.X.(*ast.Ident)
		if !ok || len(e.Args) != 1 {
			break
		}
		switch pkg.Name + "." + sel.Sel.Name {
		case "os.Getenv":
			if n := g.evalStr(e.Args[0], locals, nil, depth); n.known {
				return g.lookup(n.s, vars)
			}
		case "strings.TrimSpace":
			return g.evalStr(e.Args[0], locals, vars, depth)
		}
	}
	return sval{}
}

func (g *guardReader) evalBool(e ast.Expr, locals map[string]sval, vars *[]string, depth int) tri {
	switch e := e.(type) {
	case *ast.ParenExpr:
		return g.evalBool(e.X, locals, vars, depth)
	case *ast.Ident:
		switch e.Name {
		case "true":
			return triTrue
		case "false":
			return triFalse
		}
	case *ast.UnaryExpr:
		if e.Op == token.NOT {
			switch g.evalBool(e.X, locals, vars, depth) {
			case triTrue:
				return triFalse
			case triFalse:
				return triTrue
			}
		}
	case *ast.BinaryExpr:
		switch e.Op {
		case token.LAND, token.LOR:
			x, y := g.evalBool(e.X, locals, vars, depth), g.evalBool(e.Y, locals, vars, depth)
			if e.Op == token.LAND {
				switch {
				case x == triFalse || y == triFalse:
					return triFalse
				case x == triTrue && y == triTrue:
					return triTrue
				}
			} else {
				switch {
				case x == triTrue || y == triTrue:
					return triTrue
				case x == triFalse && y == triFalse:
					return triFalse
				}
			}
		case token.EQL, token.NEQ:
			x, y := g.evalStr(e.X, locals, vars, depth), g.evalStr(e.Y, locals, vars, depth)
			eq := triUnknown
			switch {
			case x.known && y.known:
				eq = triFalse
				if x.s == y.s {
					eq = triTrue
				}
			case x.known && x.s == "" && y.nonEmpty, y.known && y.s == "" && x.nonEmpty:
				eq = triFalse
			}
			if e.Op == token.NEQ && eq != triUnknown {
				eq = triTrue + triFalse - eq
			}
			return eq
		}
	case *ast.CallExpr:
		// A helper of no arguments that returns one condition, as
		// mssqlOptedIn() returns os.Getenv(EnvAcceptMSSQLEULA) == "Y".
		id, ok := e.Fun.(*ast.Ident)
		if !ok || len(e.Args) != 0 || depth > 4 {
			break
		}
		for _, fn := range g.c.funcs[id.Name] {
			if fn.Recv != nil || len(fn.Body.List) != 1 {
				continue
			}
			if ret, ok := fn.Body.List[0].(*ast.ReturnStmt); ok && len(ret.Results) == 1 {
				return g.evalBool(ret.Results[0], map[string]sval{}, vars, depth+1)
			}
		}
	}
	return triUnknown
}

func hasReturn(b ast.Node) bool {
	found := false
	ast.Inspect(b, func(n ast.Node) bool {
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
