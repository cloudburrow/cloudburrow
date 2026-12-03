package repo

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// listensOutsideTheRange names every non-test file that binds a TCP or UDP
// socket itself rather than through internal/portrange, and why that
// socket is not one of an instance's host listeners whose port the
// instance chooses (#2376). A host listener on a port the instance picks
// (port 0, or an endpoint set to 0) must come from portrange, so that an
// instance with --port-base or --port-range listens only on ports of its
// range: one bound with net.Listen on port 0 gets a port from the OS's
// ephemeral range instead (49152 and up on macOS), as the Compute API's
// listener with --port-compute 0 and Managed Kafka's mTLS listener did.
var listensOutsideTheRange = map[string]string{
	"internal/portrange/portrange.go": "the allocator itself",
	// Binaries that run inside the instance's pods, at their pod's own
	// fixed ports, never on the host.
	"internal/storageserver/storageserver.go": "cloudburrow-storage's in-pod Cloud Storage server (--listen, a fixed pod port)",
	"internal/bigtablefront/run.go":           "in-pod Bigtable front (--listen, a fixed pod port)",
	"internal/mysqlpool/front.go":             "in-pod MySQL thread pool (--listen and --status, fixed pod ports)",
	"internal/pubsubfront/run.go":             "in-pod Pub/Sub front (--listen and --relay, fixed pod ports)",
	"internal/callfront/callfront.go":         "in-pod call front (--listen and --mongo-listen, fixed pod ports)",
	"internal/bigqueryfront/run.go":           "in-pod BigQuery front (--listen and --read-listen, fixed pod ports)",
	"internal/redistlsfront/front.go":         "in-pod Memorystore TLS front (--listen, fixed pod ports)",
	"internal/dmstunnel/dmstunnel.go":         "in-pod Database Migration Service tunnel (--listen, a fixed pod port)",
	// Addresses the user names outright.
	"internal/debugpprof/debugpprof.go": "CLOUDBURROW_DEBUG_PPROF's address, which the user names, port and all",
	"internal/netfwd/gate.go":           "listenRetrying binds a published host port that was already chosen (from the range, or an explicit --port-*)",
	"internal/doctor/env.go":            "portFree checks that a given fixed port can be bound, and closes it at once",
	// Not TCP or UDP.
	"internal/filestorecsi/node.go":       "a unix socket (the CSI node plugin's)",
	"internal/remotecompute/keysource.go": "a unix socket (the SSH agent's)",
	// BYOC (#2209): ports on the remote machine's side.
	"internal/remotecompute/masters.go": "a fixed port given by the caller, for a BYOC host's SSH master",
	// Test helpers, built only into tests.
	"internal/firestoreadmin/fstest/fstest.go":                "test helper",
	"internal/grpchttp/grpchttptest/grpchttptest.go":          "test helper",
	"internal/httpfetch/httpfetchtest/httpfetchtest.go":       "test helper",
	"internal/marketplace/marketplacetest/charts.go":          "test helper",
	"internal/marketplace/marketplacetest/marketplacetest.go": "test helper",
	"internal/byoc/awsprov/awsfake/fake.go":                   "test helper (a fake AWS API)",
	"internal/byoc/azureprov/azurefake/fake.go":               "test helper (a fake Azure API)",
}

// TestEveryHostListenerTakesItsPortFromTheRange (#2376) fails when a file
// binds a socket with net.Listen, net.ListenPacket, net.ListenTCP,
// net.ListenUDP, a net.ListenConfig, ListenAndServe or an httptest server
// without being listed above: a new host listener goes through
// portrange.Listen, ListenPacket or Reserve.
func TestEveryHostListenerTakesItsPortFromTheRange(t *testing.T) {
	root, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Skipf("not a git checkout: %v", err)
	}
	dir := strings.TrimSpace(string(root))
	fset := token.NewFileSet()
	found := map[string][]string{}
	for _, top := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(dir, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && (d.Name() == "testdata" || d.Name() == "vendor" || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, _ := filepath.Rel(dir, path)
			rel = filepath.ToSlash(rel)
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			ast.Inspect(f, func(n ast.Node) bool {
				var what string
				switch x := n.(type) {
				case *ast.SelectorExpr:
					id, _ := x.X.(*ast.Ident)
					switch {
					case id != nil && id.Name == "net" && slices.Contains([]string{"Listen", "ListenPacket", "ListenTCP", "ListenUDP", "ListenConfig", "ListenMulticastUDP"}, x.Sel.Name):
						what = "net." + x.Sel.Name
					case id != nil && id.Name == "httptest" && strings.HasPrefix(x.Sel.Name, "New") && strings.HasSuffix(x.Sel.Name, "Server"):
						what = "httptest." + x.Sel.Name
					case x.Sel.Name == "ListenAndServe" || x.Sel.Name == "ListenAndServeTLS":
						// http.ListenAndServe and a server's own: each binds
						// its Addr with net.Listen.
						what = x.Sel.Name
					}
				}
				if what != "" {
					found[rel] = append(found[rel], fmt.Sprintf("%s at line %d", what, fset.Position(n.Pos()).Line))
				}
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var bad []string
	for file, at := range found {
		if _, ok := listensOutsideTheRange[file]; !ok {
			bad = append(bad, file+": "+strings.Join(at, ", "))
		}
	}
	slices.Sort(bad)
	if len(bad) > 0 {
		t.Errorf("these bind sockets without internal/portrange, so a port 0 there is the OS's, outside the instance's range (#2376); use portrange.Listen, ListenPacket or Reserve, or list the file in listensOutsideTheRange with the reason:\n  %s", strings.Join(bad, "\n  "))
	}
	for file := range listensOutsideTheRange {
		if _, ok := found[file]; !ok {
			t.Errorf("listensOutsideTheRange lists %s, which no longer binds a socket itself; remove it", file)
		}
	}
}
