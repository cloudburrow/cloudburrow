package repo

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// clientConstructors are the official Go client constructors whose clients
// export built-in metrics to Google (Cloud Monitoring) whatever endpoint they
// are given, by import path. internal/localclient wraps each with the export
// off; see its package comment for where each library turns it on.
var clientConstructors = map[string][]string{
	"cloud.google.com/go/spanner":  {"NewClient", "NewClientWithConfig", "NewMultiEndpointClient", "NewMultiEndpointClientWithConfig"},
	"cloud.google.com/go/bigtable": {"NewClient", "NewClientWithConfig"},
	// the JSON client exports too when GCP_STORAGE_GO_ENABLE_OTEL_METRICS
	// is set in the shell; a NewClient call given
	// storage.WithDisabledClientMetrics() itself is fine (inlineOptOuts)
	"cloud.google.com/go/storage": {"NewGRPCClient", "NewClient"},
	// the database/sql driver makes a spanner client per connector (#2029)
	"github.com/googleapis/go-sql-spanner": {"CreateConnector"},
	// sql.Open("spanner", dsn) reaches the same driver; directClientCalls
	// reports it only with that driver name
	"database/sql": {"Open"},
}

// inlineOptOuts are, by import path and constructor, the option that turns
// the export off when the call is given it directly.
var inlineOptOuts = map[string]map[string]string{
	"cloud.google.com/go/storage": {"NewClient": "WithDisabledClientMetrics"},
}

// packageNames are the package names of the paths above whose last element
// is not their name.
var packageNames = map[string]string{"github.com/googleapis/go-sql-spanner": "spannerdriver"}

// TestOfficialClientsGoThroughLocalclient: every Spanner and Bigtable data
// client and every Cloud Storage gRPC client in the repository is made by
// internal/localclient, which turns their built-in metrics off. A test that
// made a Spanner client with option.WithEndpoint alone exported to
// monitoring.googleapis.com every minute; a new direct call would again.
func TestOfficialClientsGoThroughLocalclient(t *testing.T) {
	root := repoRoot(t)
	checked := 0
	for _, rel := range goFilesForChecks(t, root) {
		if strings.HasPrefix(rel, "internal/localclient/") {
			continue
		}
		src, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatal(err)
		}
		for _, call := range directClientCalls(t, rel, src) {
			t.Errorf("%s: %s: make it with internal/localclient, which turns the client's built-in metrics export to Google off "+
				"(a storage.NewClient call may pass storage.WithDisabledClientMetrics() itself instead)", rel, call)
		}
		checked++
	}
	if checked < 100 {
		t.Fatalf("checked only %d Go files: is this the repository?", checked)
	}
}

// directClientCalls is each call in src of a constructor in
// clientConstructors, as "line N: pkg.Func".
func directClientCalls(t *testing.T, name string, src []byte) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, name, src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	local := map[string]string{} // the name a file uses for an import -> its path
	for _, imp := range file.Imports {
		path, _ := strconv.Unquote(imp.Path.Value)
		if _, ok := clientConstructors[path]; !ok {
			continue
		}
		n := filepath.Base(path)
		if pn, ok := packageNames[path]; ok {
			n = pn
		}
		if imp.Name != nil {
			n = imp.Name.Name
		}
		local[n] = path
	}
	if len(local) == 0 {
		return nil
	}
	// sql.Open calls whose driver name is "spanner"
	opensSpanner := map[*ast.SelectorExpr]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok && len(c.Args) > 0 {
			if sel, ok := c.Fun.(*ast.SelectorExpr); ok {
				if lit, ok := c.Args[0].(*ast.BasicLit); ok && lit.Value == `"spanner"` {
					opensSpanner[sel] = true
				}
			}
		}
		return true
	})
	// constructor calls given their inline opt-out
	optedOut := map[*ast.SelectorExpr]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := c.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		want := inlineOptOuts[local[id.Name]][sel.Sel.Name]
		if want == "" {
			return true
		}
		for _, a := range c.Args {
			ast.Inspect(a, func(n ast.Node) bool {
				if oc, ok := n.(*ast.CallExpr); ok {
					if osel, ok := oc.Fun.(*ast.SelectorExpr); ok && osel.Sel.Name == want {
						if ox, ok := osel.X.(*ast.Ident); ok && ox.Name == id.Name {
							optedOut[sel] = true
						}
					}
				}
				return true
			})
		}
		return true
	})
	var calls []string
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		if optedOut[sel] {
			return true
		}
		for _, fn := range clientConstructors[local[id.Name]] {
			if sel.Sel.Name == fn && (local[id.Name] != "database/sql" || opensSpanner[sel]) {
				calls = append(calls, "line "+strconv.Itoa(fset.Position(sel.Pos()).Line)+": "+id.Name+"."+fn)
			}
		}
		return true
	})
	return calls
}

// The check finds a direct call, under an import alias too, and leaves a
// call through localclient alone.
func TestDirectClientCallsFindsAliases(t *testing.T) {
	src := []byte(`package p

import (
	"database/sql"

	sp "cloud.google.com/go/spanner"
	"cloud.google.com/go/bigtable"
	"cloud.google.com/go/storage"
	"github.com/googleapis/go-sql-spanner"

	"github.com/cloudburrow/cloudburrow/internal/localclient"
)

func f() {
	_, _ = sp.NewClient(nil, "")
	_, _ = bigtable.NewClientWithConfig(nil, "", "", bigtable.ClientConfig{})
	_, _ = storage.NewClient(nil)
	_, _ = storage.NewClient(nil, storage.WithDisabledClientMetrics())
	_, _ = storage.NewClient(nil, append(opts, storage.WithDisabledClientMetrics())...)
	_, _ = localclient.StorageGRPC(nil)
	g := storage.NewGRPCClient
	_ = g
	_, _ = spannerdriver.CreateConnector(spannerdriver.ConnectorConfig{})
	_, _ = sql.Open("spanner", "projects/p/instances/i/databases/d")
	_, _ = sql.Open("pgx", "")
	_, _ = localclient.SpannerSQL(spannerdriver.ConnectorConfig{})
}
`)
	got := directClientCalls(t, "p.go", src)
	want := []string{"line 15: sp.NewClient", "line 16: bigtable.NewClientWithConfig", "line 17: storage.NewClient",
		"line 21: storage.NewGRPCClient", "line 23: spannerdriver.CreateConnector", "line 24: sql.Open"}
	if strings.Join(got, ";") != strings.Join(want, ";") {
		t.Errorf("directClientCalls = %q, want %q", got, want)
	}
}
