package repo

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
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
	"internal/mysqlvector/front.go":           "in-pod Cloud SQL for MySQL vector front (--listen, a fixed pod port)",
	"internal/pubsubfront/run.go":             "in-pod Pub/Sub front (--listen and --relay, fixed pod ports)",
	"internal/callfront/callfront.go":         "in-pod call front (--listen and --mongo-listen, fixed pod ports)",
	"internal/bigqueryfront/run.go":           "in-pod BigQuery front (--listen and --read-listen, fixed pod ports)",
	"internal/bigqueryfront/storageproxy.go":  "in-pod BigQuery front's Cloud Storage proxy for its emulator (--storage-proxy-listen, a fixed port on the pod's loopback, #3413)",
	"internal/redistlsfront/front.go":         "in-pod Memorystore TLS front (--listen, fixed pod ports)",
	"internal/dmstunnel/dmstunnel.go":         "in-pod Database Migration Service tunnel (--listen, a fixed pod port)",
	"internal/ipsec/main.go":                  "cloudburrow-ipsec, the Cloud VPN gateway's in-pod IKEv2 daemon (#2383): UDP 500 and 4500, fixed pod ports",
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
			if at := listenCalls(fset, f); len(at) > 0 {
				found[rel] = append(found[rel], at...)
			}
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

// listenCalls are the places in f that bind a socket themselves:
// net.Listen, ListenPacket, ListenTCP, ListenUDP, ListenMulticastUDP, a
// net.ListenConfig, an httptest server, or ListenAndServe (http's and a
// server's own, each of which binds its Addr with net.Listen).
func listenCalls(fset *token.FileSet, f *ast.File) []string {
	var at []string
	ast.Inspect(f, func(n ast.Node) bool {
		x, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		var what string
		id, _ := x.X.(*ast.Ident)
		switch {
		case id != nil && id.Name == "net" && slices.Contains([]string{"Listen", "ListenPacket", "ListenTCP", "ListenUDP", "ListenConfig", "ListenMulticastUDP"}, x.Sel.Name):
			what = "net." + x.Sel.Name
		case id != nil && id.Name == "httptest" && strings.HasPrefix(x.Sel.Name, "New") && strings.HasSuffix(x.Sel.Name, "Server"):
			what = "httptest." + x.Sel.Name
		case x.Sel.Name == "ListenAndServe" || x.Sel.Name == "ListenAndServeTLS":
			what = x.Sel.Name
		}
		if what != "" {
			at = append(at, fmt.Sprintf("%s at line %d", what, fset.Position(n.Pos()).Line))
		}
		return true
	})
	return at
}

// librariesThatListen names every package outside cmd/ and internal/ that
// the CLI links and that binds a socket itself, by import path, and why
// that socket is in the instance's range or never bound (#2376). A
// library binding port 0 gets a port from the OS's ephemeral range, which
// TestEveryHostListenerTakesItsPortFromTheRange cannot see: it reads only
// this repository's own code. A library whose listener is never reached
// names, in imports, the packages through which code would reach it; no
// file in cmd/ or internal/ but those listed in importedBy may import
// them.
var librariesThatListen = map[string]struct {
	reason     string
	imports    []string
	importedBy []string
}{
	"github.com/AzureAD/microsoft-authentication-library-for-go/apps/internal/local": {
		reason:     "MSAL's interactive sign-in redirect listener: the Azure sign-in gives it a port of the range (public.WithRedirectURI, signInPort)",
		imports:    []string{"github.com/AzureAD/microsoft-authentication-library-for-go/apps/public"},
		importedBy: []string{"internal/byoc/azureprov/auth.go"},
	},
	"github.com/miekg/dns": {
		reason: "Server.ListenAndServe binds its Addr; Cloud DNS hands each Server a PacketConn and Listener from portrange and calls ActivateAndServe (a ListenAndServe in cmd/ or internal/ fails TestEveryHostListenerTakesItsPortFromTheRange)",
	},
	"github.com/apache/arrow-go/v18/arrow/flight": {
		reason:  "linked for parquet/pqarrow's schema helpers; its listener is a Flight server's (Server.Init), which nothing starts",
		imports: []string{"github.com/apache/arrow-go/v18/arrow/flight"},
	},
	"github.com/apache/thrift/lib/go/thrift": {
		reason:  "linked for Parquet's Thrift metadata codec; its listener is TServerSocket's, which nothing makes",
		imports: []string{"github.com/apache/thrift/lib/go/thrift"},
	},
	"github.com/tetratelabs/wazero/internal/sock": {
		reason:  "WASI sockets, bound only for a module given experimental/sock.WithTCPListener; the OCR module is given none",
		imports: []string{"github.com/tetratelabs/wazero/experimental/sock"},
	},
	"k8s.io/utils/net": {
		reason:  "linked through apimachinery's and client-go's address helpers; its listeners are MultiListen's and LocalPort's, which nothing calls",
		imports: []string{"k8s.io/utils/net"},
		// ParseIPNets only: ingress-gce's parse of a Service's source ranges (#2587).
		importedBy: []string{"internal/gkelb/usererror.go"},
	},
}

// TestNoLibraryListensOnAPortOfItsOwn (#2376) fails when a package the
// CLI links from outside cmd/ and internal/ (a module dependency, or this
// repository's third_party/) binds a socket and is not listed in
// librariesThatListen. Such a library's port 0 is the OS's: the 2026-12-02
// report of two loopback listeners at 54867 and 54868 asked whether one
// was. Only MSAL's is, and the Azure sign-in now gives it a port of the
// range.
func TestNoLibraryListensOnAPortOfItsOwn(t *testing.T) {
	root := repoRoot(t)
	cmd := exec.Command("go", "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}\t{{.Dir}}\t{{join .GoFiles \",\"}}{{end}}", "./cmd/cloudburrow")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("go list: %v", err)
	}
	own := []string{filepath.Join(root, "cmd") + string(filepath.Separator), filepath.Join(root, "internal") + string(filepath.Separator)}
	fset := token.NewFileSet()
	found := map[string][]string{}
	packages := 0
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		parts := strings.Split(line, "\t")
		if len(parts) != 3 || parts[2] == "" {
			continue
		}
		path, dir := parts[0], parts[1]
		if slices.ContainsFunc(own, func(p string) bool { return strings.HasPrefix(dir+string(filepath.Separator), p) }) {
			continue // TestEveryHostListenerTakesItsPortFromTheRange's
		}
		packages++
		for _, name := range strings.Split(parts[2], ",") {
			src, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(src, []byte("Listen")) && !bytes.Contains(src, []byte("httptest")) {
				continue
			}
			f, err := parser.ParseFile(fset, filepath.Join(dir, name), src, parser.SkipObjectResolution)
			if err != nil {
				t.Fatal(err)
			}
			for _, at := range listenCalls(fset, f) {
				found[path] = append(found[path], name+": "+at)
			}
		}
	}
	if packages < 100 {
		t.Fatalf("go list named %d packages outside cmd/ and internal/; want the CLI's dependencies", packages)
	}
	var bad []string
	for path, at := range found {
		if _, ok := librariesThatListen[path]; !ok {
			bad = append(bad, path+": "+strings.Join(at, ", "))
		}
	}
	slices.Sort(bad)
	if len(bad) > 0 {
		t.Errorf("these packages the CLI links bind sockets of their own, whose port 0 is the OS's, outside an instance's range (#2376); give each a port from internal/portrange (as the Azure sign-in does MSAL's), or list it in librariesThatListen with the reason:\n  %s", strings.Join(bad, "\n  "))
	}
	for path := range librariesThatListen {
		if _, ok := found[path]; !ok {
			t.Errorf("librariesThatListen lists %s, which the CLI no longer links or which no longer binds a socket; remove it", path)
		}
	}
	// The listeners said to be unreached stay so: the packages through
	// which code would reach them are imported only where listed.
	for _, top := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && (d.Name() == "testdata" || d.Name() == "vendor" || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			for _, imp := range f.Imports {
				ip, _ := strconv.Unquote(imp.Path.Value)
				for lib, l := range librariesThatListen {
					if slices.Contains(l.imports, ip) && !slices.Contains(l.importedBy, rel) {
						t.Errorf("%s imports %s, through which %s binds a socket of its own (%s): give it a port from internal/portrange and list the file in librariesThatListen", rel, ip, lib, l.reason)
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// unchosenPublish matches a Docker publish value (-p, --publish) that
// leaves the host port to Docker, which takes it from its own ephemeral
// range, outside the instance's (#2376): "127.0.0.1::8080", ":%d",
// "0:%d", or a bare container port, "8080" or "%d/udp".
var unchosenPublish = regexp.MustCompile(`^(?:[^:{}\s"]*::|(?:[^:{}\s"]*:)?0+:)|^(?:\d+|%[dsv])(?:/(?:tcp|udp|sctp))?$`)

// TestEveryForwardAndPublishTakesItsPortFromTheRange (#2376) covers the
// host ports other processes bind for an instance: kubectl's tunnels and
// Docker's published ports. Both pick a port of their own when given 0 or
// none, from the OS's or Docker's ephemeral range.
//
//   - kubectl port-forward runs only through k8s.Runner.PortForward, which
//     refuses a local port of 0 or none (k8s.ErrForwardPortUnchosen): the
//     "port-forward" verb appears in no other file.
//   - A Docker publish value written out after -p or --publish names its
//     host port; one from portrange.Publish or Pick is not a literal, and
//     --publish-all is never used.
func TestEveryForwardAndPublishTakesItsPortFromTheRange(t *testing.T) {
	root := repoRoot(t)
	fset := token.NewFileSet()
	var bad []string
	for _, top := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && (d.Name() == "testdata" || d.Name() == "vendor" || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			for _, at := range unrangedForwards(fset, f, rel) {
				bad = append(bad, rel+": "+at)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(bad)
	if len(bad) > 0 {
		t.Errorf("these let kubectl or Docker choose a host port, outside the instance's range (#2376); use k8s.Runner.PortForward with a port from internal/portrange, and portrange.Publish or RunPublishing for Docker:\n  %s", strings.Join(bad, "\n  "))
	}
}

// unrangedForwards are f's kubectl port-forwards started outside
// k8s.Runner.PortForward, and its Docker publish values that leave the
// host port to Docker.
func unrangedForwards(fset *token.FileSet, f *ast.File, rel string) []string {
	var at []string
	str := func(e ast.Expr) (string, bool) {
		if b, ok := e.(*ast.BasicLit); ok && b.Kind == token.STRING {
			v, err := strconv.Unquote(b.Value)
			return v, err == nil
		}
		return "", false
	}
	// value is a publish value's text when it is written out: a literal,
	// or fmt.Sprintf's format.
	value := func(e ast.Expr) (string, bool) {
		if v, ok := str(e); ok {
			return v, true
		}
		if c, ok := e.(*ast.CallExpr); ok && len(c.Args) > 0 {
			if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Sprintf" {
				return str(c.Args[0])
			}
		}
		return "", false
	}
	check := func(list []ast.Expr) {
		for i, e := range list {
			v, ok := str(e)
			if !ok {
				continue
			}
			line := fset.Position(e.Pos()).Line
			switch {
			case v == "port-forward" && rel != "internal/k8s/k8s.go":
				at = append(at, fmt.Sprintf("kubectl port-forward at line %d, not through k8s.Runner.PortForward", line))
			case v == "--publish-all":
				at = append(at, fmt.Sprintf("docker --publish-all at line %d", line))
			case (v == "-p" || v == "--publish") && i+1 < len(list):
				if pv, ok := value(list[i+1]); ok && unchosenPublish.MatchString(pv) {
					at = append(at, fmt.Sprintf("%s %q at line %d leaves the host port to Docker", v, pv, line))
				}
			case strings.HasPrefix(v, "--publish=") || strings.HasPrefix(v, "-p="):
				if _, pv, _ := strings.Cut(v, "="); unchosenPublish.MatchString(pv) {
					at = append(at, fmt.Sprintf("%q at line %d leaves the host port to Docker", v, line))
				}
			}
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			check(x.Args)
		case *ast.CompositeLit:
			check(x.Elts)
		}
		return true
	})
	return at
}
