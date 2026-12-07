package repo

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// alloyDBVersionsFile is the AlloyDB server versions each test starts
// (#2621), which the AlloyDB parts load the images of and no others.
var alloyDBVersionsFile = filepath.Join("..", "alloydb-versions.tsv")

// alloyDBVersionsRow is a row of test/alloydb-versions.tsv.
type alloyDBVersionsRow struct {
	kind, test string
	// starts are the versions of the servers the test starts (none for
	// "-"); clusters those its code names that no part needs to load: a
	// cluster it starts no server of, a refused or validate-only request,
	// AlloyDB Omni's servers (whose images are Google's), or servers of a
	// branch that never runs in CI (Omni's terms accepted).
	starts, clusters []string
	line             int
}

// readAlloyDBVersions reads test/alloydb-versions.tsv, failing on a row
// that is not "<kind>\t<test>\t<versions>[\t<named-only versions>]"
// with kinds c, b or w and versions 14 to 18 ("-" for none started).
func readAlloyDBVersions(t *testing.T) map[string]alloyDBVersionsRow {
	t.Helper()
	raw, err := os.ReadFile(alloyDBVersionsFile)
	if err != nil {
		t.Fatal(err)
	}
	major := regexp.MustCompile(`^1[4-8]$`)
	split := func(n int, s string) []string {
		var out []string
		for _, v := range strings.Split(s, ",") {
			if !major.MatchString(v) {
				t.Errorf("test/alloydb-versions.tsv:%d: version %q is not 14 to 18", n, v)
				continue
			}
			out = append(out, v)
		}
		sort.Strings(out)
		if len(slices.Compact(slices.Clone(out))) != len(out) {
			t.Errorf("test/alloydb-versions.tsv:%d: a version twice: %s", n, s)
		}
		return out
	}
	rows := map[string]alloyDBVersionsRow{}
	for i, line := range strings.Split(string(raw), "\n") {
		n := i + 1
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) < 3 || len(f) > 4 {
			t.Errorf("test/alloydb-versions.tsv:%d: want kind, test, versions and optionally the versions of clusters it starts no server of, tab-separated: %q", n, line)
			continue
		}
		if f[0] != "c" && f[0] != "b" && f[0] != "w" {
			t.Errorf("test/alloydb-versions.tsv:%d: kind %q is not c, b or w", n, f[0])
		}
		r := alloyDBVersionsRow{kind: f[0], test: f[1], line: n}
		if f[2] != "-" {
			r.starts = split(n, f[2])
		}
		if len(f) == 4 {
			r.clusters = split(n, f[3])
		}
		key := f[0] + "\t" + f[1]
		if _, dup := rows[key]; dup {
			t.Errorf("test/alloydb-versions.tsv:%d: %s is listed twice", n, f[1])
		}
		rows[key] = r
	}
	return rows
}

// alloyDBPackage is a test package's parsed functions.
type alloyDBPackage struct {
	fset  *token.FileSet
	funcs map[string]*ast.FuncDecl
	src   map[*ast.FuncDecl]string
	// pb are the names each function's file imports AlloyDB's protos as
	// (alloydbpb, and the v1beta ones' betapb).
	pb    map[*ast.FuncDecl][]string
	tests []string
}

// parseAlloyDBPackage parses test/<dir>'s Go files, whatever their build
// tags, keeping its package-level functions (methods are left out).
func parseAlloyDBPackage(t *testing.T, dir string) *alloyDBPackage {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("..", dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	p := &alloyDBPackage{fset: token.NewFileSet(), funcs: map[string]*ast.FuncDecl{}, src: map[*ast.FuncDecl]string{},
		pb: map[*ast.FuncDecl][]string{}}
	proto := regexp.MustCompile(`^cloud\.google\.com/go/alloydb/apiv1[a-z0-9]*/alloydbpb$`)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		af, err := parser.ParseFile(p.fset, f, b, 0)
		if err != nil {
			t.Fatal(err)
		}
		var pb []string
		for _, im := range af.Imports {
			if path, _ := strconv.Unquote(im.Path.Value); proto.MatchString(path) {
				name := "alloydbpb"
				if im.Name != nil {
					name = im.Name.Name
				}
				pb = append(pb, name)
			}
		}
		for _, d := range af.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv != nil {
				continue
			}
			p.funcs[fd.Name.Name] = fd
			p.pb[fd] = pb
			p.src[fd] = string(b[p.fset.Position(fd.Pos()).Offset:p.fset.Position(fd.End()).Offset])
			if strings.HasPrefix(fd.Name.Name, "Test") && strings.HasSuffix(f, "_test.go") && len(fd.Type.Params.List) == 1 {
				p.tests = append(p.tests, fd.Name.Name)
			}
		}
	}
	sort.Strings(p.tests)
	return p
}

// closure is test and every package-level function it reaches, by any
// reference to one's name (a call, or a function value passed on).
func (p *alloyDBPackage) closure(test string) []*ast.FuncDecl {
	var out []*ast.FuncDecl
	seen := map[*ast.FuncDecl]bool{}
	queue := []*ast.FuncDecl{p.funcs[test]}
	for len(queue) > 0 {
		fd := queue[0]
		queue = queue[1:]
		if fd == nil || seen[fd] {
			continue
		}
		seen[fd] = true
		out = append(out, fd)
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				if g := p.funcs[id.Name]; g != nil && !seen[g] && !strings.HasPrefix(id.Name, "Test") {
					queue = append(queue, g)
				}
			}
			return true
		})
	}
	return out
}

// alloyDBStarts is what, in a compat test's code, starts an AlloyDB
// server (test/alloydb-versions.tsv's header): an instance created through
// Terraform or gcloud (with "alloydb" put before its arguments in the
// same function, as TestGcloudAlloyDB's run does), and a Database
// Migration Service AlloyDB destination profile, which creates its
// cluster's primary. alloyDBRequests are the API's, through any of the
// AlloyDB protos' import names: an instance created, and a restored
// cluster, whose primary the tests create.
var (
	alloyDBStarts   = regexp.MustCompile(`google_alloydb_instance|"alloydb", "instances", "create"|"connection-profiles", "create", "alloydb"|Alloydb: &(clouddms|datamigration)pb\.AlloyDbConnectionProfile|AlloyDbSettings\{`)
	alloyDBRequests = `\.(CreateInstanceRequest|BatchCreateInstancesRequest|CreateSecondaryInstanceRequest|RestoreClusterRequest)\{`
)

// starts reports whether fd's code starts an AlloyDB server
// (alloyDBStarts, alloyDBRequests).
func (p *alloyDBPackage) starts(fd *ast.FuncDecl) bool {
	src := p.src[fd]
	if alloyDBStarts.MatchString(src) || (strings.Contains(src, `"alloydb"`) && strings.Contains(src, `"instances", "create"`)) {
		return true
	}
	for _, pb := range p.pb[fd] {
		if regexp.MustCompile(`\b` + regexp.QuoteMeta(pb) + alloyDBRequests).MatchString(src) {
			return true
		}
	}
	return false
}

// alloyDBBrowserStarts is the browser tests' equivalent: the console's
// Create cluster form (alloyDBSubmitCluster), which creates the cluster's
// primary, and its Database Migration Service AlloyDB destination profile;
// and alloyDBBrowserForm the same form submitted by a function's own
// steps, on a page of /alloydb/ (Managed Kafka's form has a clusterId too).
var (
	alloyDBBrowserStarts = regexp.MustCompile(`alloyDBSubmitCluster\(|"kind": +"alloydb"`)
	alloyDBBrowserForm   = regexp.MustCompile(`submitForm\([^)]*"clusterId"\)`)
)

// alloyDBVersionsOf is the AlloyDB versions fns name, as a compat test
// names them: a Cluster literal's DatabaseVersion, an UpgradeClusterRequest's
// Version, and a version passed to a package function (alloyDBNewCluster,
// alloyDBOmniCluster, alloyDBExtensionsOf and the like).
func alloyDBVersionsOf(p *alloyDBPackage, fns []*ast.FuncDecl) map[string]bool {
	out := map[string]bool{}
	for _, fd := range fns {
		version := func(e ast.Expr) string {
			s, ok := e.(*ast.SelectorExpr)
			if !ok {
				return ""
			}
			if x, ok := s.X.(*ast.Ident); !ok || !slices.Contains(p.pb[fd], x.Name) {
				return ""
			}
			v, _ := strings.CutPrefix(s.Sel.Name, "DatabaseVersion_POSTGRES_")
			if v == s.Sel.Name {
				return ""
			}
			return v
		}
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CompositeLit:
				typ := ""
				if s, ok := n.Type.(*ast.SelectorExpr); ok {
					if x, ok := s.X.(*ast.Ident); ok && slices.Contains(p.pb[fd], x.Name) {
						typ = s.Sel.Name
					}
				}
				for _, el := range n.Elts {
					kv, ok := el.(*ast.KeyValueExpr)
					if !ok {
						continue
					}
					k, _ := kv.Key.(*ast.Ident)
					if k == nil {
						continue
					}
					if (typ == "Cluster" && k.Name == "DatabaseVersion") || (typ == "UpgradeClusterRequest" && k.Name == "Version") {
						if v := version(kv.Value); v != "" {
							out[v] = true
						}
					}
				}
			case *ast.CallExpr:
				id, ok := n.Fun.(*ast.Ident)
				if !ok || p.funcs[id.Name] == nil {
					return true
				}
				for _, a := range n.Args {
					if v := version(a); v != "" {
						out[v] = true
					}
				}
			}
			return true
		})
	}
	return out
}

// alloyDBBrowserVersionsOf is the AlloyDB versions a browser test's fns
// name: a Create cluster form's version (POSTGRES_18, the form's default,
// when it names none) and any "POSTGRES_N" it types or picks (an upgrade).
func alloyDBBrowserVersionsOf(fns []*ast.FuncDecl) map[string]bool {
	out := map[string]bool{}
	lit := regexp.MustCompile(`^"POSTGRES_(1[4-8])"$`)
	for _, fd := range fns {
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.BasicLit:
				if m := lit.FindStringSubmatch(n.Value); m != nil {
					out[m[1]] = true
				}
			case *ast.CallExpr:
				if id, ok := n.Fun.(*ast.Ident); !ok || id.Name != "alloyDBSubmitCluster" || len(n.Args) != 2 {
					return true
				}
				m, ok := n.Args[1].(*ast.CompositeLit)
				if !ok {
					return true
				}
				named := false
				for _, el := range m.Elts {
					if kv, ok := el.(*ast.KeyValueExpr); ok {
						if k, ok := kv.Key.(*ast.BasicLit); ok && k.Value == `"version"` {
							named = true
						}
					}
				}
				if !named {
					out["18"] = true
				}
			}
			return true
		})
	}
	return out
}

// TestAlloyDBVersionsCoverTheTests (#2621): CI's AlloyDB parts load only
// the AlloyDB server images of the versions test/alloydb-versions.tsv
// gives their tests, and their instances build none
// (CLOUDBURROW_ALLOYDB_PREBUILT_IMAGES): a server of a version its part
// did not load fails its start. So every test whose code starts an AlloyDB
// server has a row, every version its code names (a cluster's, an
// upgrade's, one passed to a helper, a console form's, the form's default)
// is in its row, as one it starts servers of or, in the fourth column, one
// it starts no server of in CI (a cluster without an instance, a refused
// request, a branch that needs terms CI never accepts), and every row
// names a test of its kind that still touches AlloyDB. The versions a test starts by default (no version
// named: POSTGRES_18) its row must give too; this test cannot see those,
// and a part that misses one fails loudly at the server's start.
func TestAlloyDBVersionsCoverTheTests(t *testing.T) {
	rows := readAlloyDBVersions(t)
	listed := map[string]bool{}
	check := func(kinds []string, test string, src string, starts bool, named map[string]bool) {
		var r alloyDBVersionsRow
		found := false
		for _, k := range kinds {
			if row, ok := rows[k+"\t"+test]; ok {
				r, found = row, true
				listed[k+"\t"+test] = true
			}
		}
		if !found {
			if starts {
				t.Errorf("%s starts AlloyDB servers, but test/alloydb-versions.tsv has no row for it: add one with the versions it starts (POSTGRES_18 when it names none), or its part will not load them", test)
			}
			return
		}
		if !strings.Contains(strings.ToLower(src), "alloydb") {
			t.Errorf("test/alloydb-versions.tsv:%d: %s no longer touches AlloyDB: remove its row", r.line, test)
		}
		for _, v := range sortedKeys(named) {
			if !slices.Contains(r.starts, v) && !slices.Contains(r.clusters, v) {
				t.Errorf("test/alloydb-versions.tsv:%d: %s names POSTGRES_%s, which its row does not give: add it to the versions it starts servers of (third column), or, when it starts no server of it in CI, to the fourth", r.line, test, v)
			}
		}
		for _, v := range r.clusters {
			if !named[v] {
				t.Errorf("test/alloydb-versions.tsv:%d: %s names no POSTGRES_%s, which its fourth column gives", r.line, test, v)
			}
			if slices.Contains(r.starts, v) {
				t.Errorf("test/alloydb-versions.tsv:%d: %s gives POSTGRES_%s as both started and cluster-only", r.line, test, v)
			}
		}
	}

	compat := parseAlloyDBPackage(t, "compat")
	for _, test := range compat.tests {
		fns := compat.closure(test)
		var src strings.Builder
		starts := false
		for _, fd := range fns {
			src.WriteString(compat.src[fd])
			starts = starts || compat.starts(fd)
		}
		check([]string{"c"}, test, src.String(), starts, alloyDBVersionsOf(compat, fns))
	}
	browser := parseAlloyDBPackage(t, "browser")
	for _, test := range browser.tests {
		fns := browser.closure(test)
		var src strings.Builder
		for _, fd := range fns {
			src.WriteString(browser.src[fd])
		}
		starts := alloyDBBrowserStarts.MatchString(src.String())
		for _, fd := range fns {
			if f := browser.src[fd]; alloyDBBrowserForm.MatchString(f) && strings.Contains(f, `"/alloydb/`) {
				starts = true
			}
		}
		named := map[string]bool{}
		if starts {
			named = alloyDBBrowserVersionsOf(fns)
		}
		check([]string{"b", "w"}, test, src.String(), starts, named)
	}
	for key, r := range rows {
		if !listed[key] {
			t.Errorf("test/alloydb-versions.tsv:%d: no test %s in test/%s", r.line, r.test, map[string]string{"c": "compat", "b": "browser", "w": "browser"}[r.kind])
		}
	}
}

// TestEveryAlloyDBPartLoadsItsTestsVersions (#2621): each part of every
// shard whose instance serves AlloyDB loads the versions of every test it
// runs (compat_part_alloydb_majors over compat_part_items, the part step's
// alloydb_majors), and only those: the union of its items' rows in
// test/alloydb-versions.tsv, nothing for a part none of whose tests starts
// an AlloyDB server.
func TestEveryAlloyDBPartLoadsItsTestsVersions(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "compat-shards.sh"))
	if err != nil {
		t.Fatal(err)
	}
	rows := readAlloyDBVersions(t)
	dir := t.TempDir()
	lists := map[string]map[string]bool{"compat.list": compatTestNames(t), "browser.list": browserTestNames(t)}
	for name, tests := range lists {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Join(sortedKeys(tests), "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var shards []string
	all := compatShard(t, "")
	for _, s := range append(strings.Fields(all["COMPAT_SHARDS"]), strings.Fields(all["COMPAT_NIGHTLY_SHARDS"])...) {
		if servesAlloyDB(t, s) {
			shards = append(shards, s)
		}
	}
	if len(shards) == 0 {
		t.Fatal("no shard serves AlloyDB")
	}
	prog := `set -eu; . "$1"; shift; d=$1; shift
for s in "$@"; do
  n=$(compat_parts "$s")
  for p in $(seq 1 "$n"); do
    compat_part_items "$s" "$p" "$n" "$d/compat.list" "$d/browser.list" > "$d/items"
    echo "== $s $p $(compat_part_alloydb_majors "$d/items")"
    cut -f1,2 "$d/items"
  done
done`
	out, err := exec.Command(bash, append([]string{"-c", prog, "bash", script, dir}, shards...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("compat_part_alloydb_majors: %v\n%s", err, out)
	}
	type part struct {
		name   string
		majors []string
		want   map[string]bool
	}
	var parts []*part
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if f := strings.Fields(line); len(f) >= 3 && f[0] == "==" {
			parts = append(parts, &part{name: f[1] + " " + f[2], majors: f[3:], want: map[string]bool{}})
			continue
		}
		if len(parts) == 0 {
			t.Fatalf("output before the first part: %q", line)
		}
		for _, v := range rows[line].starts {
			parts[len(parts)-1].want[v] = true
		}
	}
	loading := 0
	for _, p := range parts {
		want := sortedKeys(p.want)
		if !slices.Equal(p.majors, want) {
			t.Errorf("part %s loads AlloyDB versions %v; its tests start servers of %v", p.name, p.majors, want)
		}
		for _, v := range p.majors {
			if n, err := strconv.Atoi(v); err != nil || n < 14 || n > 18 {
				t.Errorf("part %s loads version %q", p.name, v)
			}
		}
		if len(p.majors) > 0 {
			loading++
		}
	}
	t.Logf("%d of %d parts whose instance serves AlloyDB load AlloyDB server images", loading, len(parts))
}
