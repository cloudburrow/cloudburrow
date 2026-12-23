package repo

import (
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// variableBinaryAllowed are the exec.Command / exec.CommandContext calls in
// cmd/ and internal/ whose program is not a literal and does not go through
// internal/hostdocker. Each runs a program that is not the Docker CLI and
// drives neither docker nor kind, so it cannot reach the user's Docker
// credential helpers. Keyed by file and the program expression.
var variableBinaryAllowed = map[string]string{
	"cmd/cloudburrow/terraform.go|binary":            "the user's terraform/tofu, run by `cloudburrow terraform` on the user's behalf",
	"cmd/cloudburrow/node.go|node":                   "the user's node, asked for --version",
	"cmd/cloudburrow/node.go|binary":                 "the user's node/npm, run by `cloudburrow node` on the user's behalf",
	"cmd/cloudburrow/detach.go|exe":                  "cloudburrow itself (up --detach's child), whose docker calls go through hostdocker",
	"cmd/cloudburrow/cloudmove.go|exe":               "cloudburrow itself (cloud create/delete children), whose docker calls go through hostdocker",
	"internal/osvscan/scan.go|d.BinaryPath()":        "osv-scanner scanning a local image archive with --offline",
	"internal/filestorecsi/node.go|args[0]":          "mount/umount inside a kind node (the Filestore CSI node plugin)",
	"internal/hooks/hooks.go|path":                   "the user's own trusted lifecycle hook script",
	"internal/hostai/supervisor.go|p.spec.Path":      "the host AI runtime (llama.cpp server)",
	"internal/hostai/llamacpp.go|name":               "llama.cpp's installer steps (tar, xattr, the server binary)",
	"internal/remotecompute/transport.go|s.ssh":      "ssh to the user's BYOC VM",
	"internal/rediscmek/rediscmek.go|cmd[0]":         "redis-server inside the Memorystore CMEK container",
	"internal/supervisor/supervisor.go|c.Command[0]": "an emulator process inside a component container",
}

// TestHostDockerGoesThroughHelper3377 (#3377): every host Docker CLI or
// kind invocation in cmd/ and internal/ goes through internal/hostdocker,
// which runs it with a DOCKER_CONFIG that has no registry credentials and no
// credential helpers. A direct exec.Command("docker", ...) would run the
// user's docker-credential-gcloud (or ecr-login, acr, desktop) and read their
// cloud credentials. No literal docker or kind call is allowed, and a call
// whose program is a variable must be in variableBinaryAllowed with the
// reason it never runs docker.
func TestHostDockerGoesThroughHelper3377(t *testing.T) {
	root := repoRoot(t)
	seen := map[string]bool{}
	var bad []string
	for _, top := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			if d.IsDir() {
				if rel == "internal/hostdocker" || d.Name() == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return nil
			}
			src, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, path, src, 0)
			if err != nil {
				return err
			}
			ast.Inspect(f, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				pkg, ok := sel.X.(*ast.Ident)
				if !ok || pkg.Name != "exec" || (sel.Sel.Name != "Command" && sel.Sel.Name != "CommandContext") {
					return true
				}
				i := 0
				if sel.Sel.Name == "CommandContext" {
					i = 1
				}
				if len(call.Args) <= i {
					return true
				}
				at := rel + ":" + strconv.Itoa(fset.Position(call.Pos()).Line)
				arg := call.Args[i]
				if lit, ok := arg.(*ast.BasicLit); ok && lit.Kind == token.STRING {
					prog, _ := strconv.Unquote(lit.Value)
					if base := filepath.Base(prog); base == "docker" || base == "kind" || strings.HasPrefix(base, "docker-") {
						bad = append(bad, at+": exec."+sel.Sel.Name+"("+lit.Value+", ...): use hostdocker."+sel.Sel.Name)
					}
					return true
				}
				var b strings.Builder
				_ = printer.Fprint(&b, fset, arg)
				key := rel + "|" + b.String()
				if _, ok := variableBinaryAllowed[key]; !ok {
					bad = append(bad, at+": exec."+sel.Sel.Name+"("+b.String()+", ...): a program chosen at run time; "+
						"if it can be docker or kind use hostdocker."+sel.Sel.Name+", otherwise add "+strconv.Quote(key)+
						" to variableBinaryAllowed with the reason it never runs docker")
				}
				seen[key] = true
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, b := range bad {
		t.Error(b)
	}
	for k := range variableBinaryAllowed {
		if !seen[k] {
			t.Errorf("variableBinaryAllowed has %q, which no longer occurs: remove it", k)
		}
	}
}
