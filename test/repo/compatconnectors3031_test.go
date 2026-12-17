package repo

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// A local run of the sql shard dialled the demo instance's Cloud SQL
// connector on 127.0.0.1:3307 (#3031): the shard did not export
// CLOUDSQL_CONNECTOR, so the tests never learned that the instance under
// test listened elsewhere, and fell back to the default port. Two checks
// keep every compat test's connector address coming from its shard:
//
//   - every shard (nightly ones included) whose instance serves Cloud SQL or
//     AlloyDB exports the connector listener's variable: a test can dial a
//     connector only where its service is served (it skips elsewhere);
//   - test/compat reads those variables, `env`'s names for them, and the
//     default addresses only through connectorlisteners_test.go, which
//     dials a default port only when the instance under test holds it.

// connectorShardVars are the services whose connectors dial a fixed port,
// with the compat-env.sh variable naming their listener.
var connectorShardVars = []struct {
	services []string
	testVar  string
}{
	{[]string{"cloudsql", "cloudsql-mysql"}, "CLOUDSQL_CONNECTOR"},
	{[]string{"alloydb"}, "ALLOYDB_CONNECTOR"},
}

func TestCompatShardsExportTheirConnectorListeners(t *testing.T) {
	all := compatShard(t, "")
	shards := strings.Fields(all["COMPAT_SHARDS"] + " " + all["COMPAT_NIGHTLY_SHARDS"])
	served := map[string]int{}
	for _, shard := range shards {
		v := compatShard(t, shard)
		services := strings.Split(v["SERVICES"], ",")
		vars := strings.Split(v["TEST_VARS"], ",")
		for _, c := range connectorShardVars {
			if !slices.ContainsFunc(c.services, func(s string) bool { return slices.Contains(services, s) }) {
				continue
			}
			served[c.testVar]++
			if !slices.Contains(vars, c.testVar) {
				t.Errorf("shard %s serves %s but its TEST_VARS do not name %s: its connector tests cannot tell "+
					"the instance's listener from another instance's on the default port (#3031)",
					shard, strings.Join(c.services, "/"), c.testVar)
			}
		}
	}
	// The check means nothing if no shard serves them.
	for _, c := range connectorShardVars {
		if served[c.testVar] == 0 {
			t.Errorf("no shard serves %s: the check above checked nothing", strings.Join(c.services, "/"))
		}
	}
}

// The one file of test/compat that reads the connector listeners, and the
// files that only name them: target.go's target check, and the decision's
// own unit test.
var connectorReaders = map[string]bool{
	"connectorlisteners_test.go": true,
	"connectorlistener.go":       true,
	"connectorlistener_test.go":  true,
	"target.go":                  true,
}

// connectorNames are what a test could read a connector address by: the
// harness's constants and variables, `cloudburrow env`'s variables, and
// the default addresses a test fell back to.
var connectorNames = []string{
	"EnvCloudSQLConnector", "EnvAlloyDBConnector",
	"CLOUDBURROW_TEST_CLOUDSQL_CONNECTOR", "CLOUDBURROW_TEST_ALLOYDB_CONNECTOR",
	"CLOUDBURROW_CLOUDSQL_CONNECTOR_ENDPOINT", "CLOUDBURROW_ALLOYDB_CONNECTOR_ENDPOINT",
	"127.0.0.1:3307", "localhost:3307", "127.0.0.1:5433", "localhost:5433",
}

// connectorReadProblems is one line per read of a connector name outside
// connectorReaders, in srcs (file name to Go source).
func connectorReadProblems(t *testing.T, srcs map[string][]byte) []string {
	t.Helper()
	fset := token.NewFileSet()
	var problems []string
	names := make([]string, 0, len(srcs))
	for n := range srcs {
		names = append(names, n)
	}
	slices.Sort(names)
	for _, name := range names {
		if connectorReaders[name] {
			continue
		}
		f, err := parser.ParseFile(fset, name, srcs[name], parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			var what string
			switch x := n.(type) {
			case *ast.Ident:
				if slices.Contains(connectorNames, x.Name) {
					what = x.Name
				}
			case *ast.BasicLit:
				if x.Kind != token.STRING {
					break
				}
				s, err := strconv.Unquote(x.Value)
				if err != nil {
					break
				}
				for _, c := range connectorNames {
					if strings.Contains(s, c) {
						what = strconv.Quote(c)
						break
					}
				}
			}
			if what != "" {
				problems = append(problems, fset.Position(n.Pos()).String()+": "+what+
					" read outside connectorlisteners_test.go; take the listener from cloudSQLConnectorRedirect, "+
					"cloudSQLConnectorAddress or alloyDBConnectorRedirect, which use the default port only when "+
					"the instance under test holds it (#3031)")
			}
			return true
		})
	}
	return problems
}

func TestCompatConnectorListenersReadInOnePlace(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("..", "compat", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	srcs := map[string][]byte{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		srcs[filepath.Base(f)] = b
	}
	for name := range connectorReaders {
		if srcs[name] == nil {
			t.Errorf("test/compat/%s is gone: update connectorReaders", name)
		}
	}
	for _, p := range connectorReadProblems(t, srcs) {
		t.Error(p)
	}
}

func TestConnectorReadCheckFindsPlantedReads(t *testing.T) {
	const header = "package compat\n\nimport \"os\"\n\nfunc dial(string) {}\n\n"
	for _, c := range []struct{ name, body, want string }{
		{"harness constant", `func f() { dial(os.Getenv(EnvCloudSQLConnector)) }`, "EnvCloudSQLConnector"},
		{"harness variable", `func f() { dial(os.Getenv("CLOUDBURROW_TEST_ALLOYDB_CONNECTOR")) }`, "CLOUDBURROW_TEST_ALLOYDB_CONNECTOR"},
		{"env's variable", `func f(vars map[string]string) { dial(vars["CLOUDBURROW_CLOUDSQL_CONNECTOR_ENDPOINT"]) }`, "CLOUDBURROW_CLOUDSQL_CONNECTOR_ENDPOINT"},
		{"default fallback", `func f(c string) { if c == "" { c = "127.0.0.1:3307" }; dial(c) }`, "127.0.0.1:3307"},
		{"through the helper", `func f() { dial(cloudSQLConnectorAddress(nil)) }`, ""},
		{"in a comment", "// dials 127.0.0.1:3307 via EnvCloudSQLConnector\nfunc f() {}", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := connectorReadProblems(t, map[string][]byte{"planted_test.go": []byte(header + c.body + "\n")})
			switch {
			case c.want == "" && len(got) != 0:
				t.Errorf("problems %q, want none", got)
			case c.want != "" && (len(got) != 1 || !strings.Contains(got[0], c.want)):
				t.Errorf("problems %q, want one naming %q", got, c.want)
			}
		})
	}
	// The allowed file is not checked.
	if got := connectorReadProblems(t, map[string][]byte{"connectorlisteners_test.go": []byte(header + `const EnvCloudSQLConnector = "CLOUDBURROW_TEST_CLOUDSQL_CONNECTOR"` + "\n")}); len(got) != 0 {
		t.Errorf("connectorlisteners_test.go: problems %q, want none", got)
	}
}
