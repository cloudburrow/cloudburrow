package repo

import (
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// guardedElsewhere names every http.Server whose Handler does not say
// hostguard itself, and why that is safe. A new server is either wrapped
// with hostguard.Wrap (the Host check of #676 and the Origin check of
// #1586) or listed here with its reason.
var guardedElsewhere = map[string]string{
	"internal/console/console.go":               "s.Handler() returns hostguard.Wrap(sameOriginOnly(...))",
	"internal/metadata/server.go":               "s.Handler() returns hostguard.Wrap, except for a pod's own workload host",
	"internal/service/secrets/server.go":        "s.handler() returns h2c.NewHandler(hostguard.Wrap(...))",
	"internal/service/resourcemanager/api.go":   "top serves hostguard.Wrap(both), except for HandleUnguarded's matches: Kourier's invoke check (#1879), which forwards any routed Host and answers only allow or deny",
	"internal/service/vertexai/lifecycle.go":    "mixedHandler serves hostguard.Wrap'd REST and gRPC",
	"internal/netfwd/guard.go":                  "the guard itself: guardHandler checks Host and Origin",
	"internal/beamrun/authfront.go":             "a Dataflow job's credential front (#3413): it forwards on loopback to one instance listener, which applies hostguard to the Host the relay names (a Google host's, which hostguard here would refuse), and refuses cross-site browser requests itself",
	"internal/service/compute/lbplane.go":       "a load balancer's forwarding rule (#2153) is the user's own front end, which on Google any client on the internet reaches under any Host; it serves only what the user's URL map routes to their backends, holds no CloudBurrow API and no credential, and listens on 127.0.0.1 only",
	"internal/service/compute/mdsmtls.go":       "a Shielded VM's HTTPS metadata server (#2179): it has no listener of its own, only connections the guest's relay opened with its instance's guest token, over mutual TLS that a browser cannot complete (a client certificate of that instance's root is required), and serves only that instance's metadata",
	"internal/service/networkservices/proxy.go": "a secure web proxy's listener (#2160) is the user's own forward proxy, which on Google its clients reach under any Host: it answers only CONNECT (a browser page cannot send one) and absolute-URI requests (a page's fetch to it sends origin-form, refused with 400), forwards only what the user's policy allows, through the egress guard, never to Google, holds no CloudBurrow API and no credential",
	"internal/service/managedkafka/apirelay.go": "Managed Kafka Connect's Google API relay (#2358): it has no plain listener, only TLS for pubsub, storage, bigquery and www.googleapis.com with a certificate of the instance's Kafka CA, which no browser trusts (any other name is refused at the handshake), and proxies only those Hosts' API paths to the instance's own services, which are hostguarded themselves",
	"internal/service/alloydb/omnirelay.go":     "the AlloyDB Omni engine's model relay (#2290): it has no plain listener, only TLS for oauth2.googleapis.com and *aiplatform.googleapis.com with a certificate of the instance's AlloyDB CA (any other name is refused at the handshake), a Host that must be the connection's name, and no request with an Origin; it issues tokens only for the keys it made and serves a Vertex AI call only with one, from the instance's local endpoint, which is hostguarded itself",
	"internal/googlerelay/googlerelay.go":       "the instance cluster's shared Google API relay (#2689): it has no plain listener, only TLS for names under googleapis.com with certificates of its own CA, name-constrained to googleapis.com, which no browser trusts (any other name is refused at the handshake); an HTTP/1.1 request must have its connection's name as Host and no Origin, and goes only to a served API's own port, which is hostguarded itself, or is refused",
	"internal/service/trace/googlerelay.go":     "Cloud Trace's relay for Google's names (#2620): it has no plain listener, only TLS for cloudtrace.googleapis.com and telemetry.googleapis.com with a certificate of its own name-constrained CA, which no browser trusts (any other name is refused at the handshake); an HTTP/1.1 request must have one of those names as its Host, the connection's, and no Origin, and goes to the instance's Cloud Trace port, which is hostguarded itself",
	"cmd/cloudburrow/intercept.go":              "the per-process intercept proxy (terraform --intercept-hardcoded, #1578; cloudburrow node, #2040) lives for one wrapped run and answers only CONNECT to an intercepted host (a browser cannot send CONNECT); the inner server has no listener, only those tunnels, and serves only an intercepted Host",
}

// TestEveryHTTPListenerIsGuarded (#1586): three in-process REST APIs
// (Service Usage, Cloud SQL Admin, Backup and DR) were served without the
// Host check every other listener has, so a DNS-rebound page could drive
// them. This fails when an http.Server is added without it.
func TestEveryHTTPListenerIsGuarded(t *testing.T) {
	root, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Skipf("not a git checkout: %v", err)
	}
	dir := strings.TrimSpace(string(root))
	fset := token.NewFileSet()
	seen := map[string]bool{}
	for _, top := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(dir, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && (d.Name() == "testdata" || strings.HasPrefix(d.Name(), ".")) {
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
				lit, ok := n.(*ast.CompositeLit)
				if !ok || !isHTTPServer(lit.Type) {
					return true
				}
				handler := ""
				for _, e := range lit.Elts {
					if kv, ok := e.(*ast.KeyValueExpr); ok {
						if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "Handler" {
							var b strings.Builder
							_ = printer.Fprint(&b, fset, kv.Value)
							handler = b.String()
						}
					}
				}
				if strings.Contains(handler, "hostguard.") {
					return true
				}
				if _, ok := guardedElsewhere[rel]; ok {
					seen[rel] = true
					return true
				}
				t.Errorf("%s: an http.Server with Handler %q is not behind hostguard.Wrap; wrap it, or add it to guardedElsewhere with the reason it is safe (ADR-0004, #1586)",
					fset.Position(lit.Pos()), handler)
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for rel := range guardedElsewhere {
		if !seen[rel] {
			t.Errorf("guardedElsewhere names %s, which has no unwrapped http.Server any more; remove the entry", rel)
		}
	}
}

func isHTTPServer(e ast.Expr) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == "http" && sel.Sel.Name == "Server"
}
