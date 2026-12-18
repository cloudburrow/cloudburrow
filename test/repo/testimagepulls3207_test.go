package repo

import (
	"bytes"
	"fmt"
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

	"github.com/cloudburrow/cloudburrow/internal/beamrun"
	"github.com/cloudburrow/cloudburrow/internal/components"
)

// dockerPullSite is one docker run, create or pull a test makes: the file
// and function it is in, the subcommand, and whether it passes
// --pull=never.
type dockerPullSite struct {
	file, fn, op string
	line         int
	never        bool
}

func (s dockerPullSite) String() string {
	return fmt.Sprintf("%s:%d (%s): docker %s", s.file, s.line, s.fn, s.op)
}

// testImagePullTrees are the test trees whose tests run under gocage's
// egress block in CI (compat.test and browser.test, test_bin) or start
// containers of their own (test/e2e).
var testImagePullTrees = []string{"test/compat", "test/browser", "test/e2e"}

// dockerPullAllowed are the docker pulls a test may make, each from no
// registry on the Internet: file and function, and why.
var dockerPullAllowed = map[string]string{
	// Inside the test's own Docker-in-Docker container, of the image the
	// test pushed to the instance's Artifact Registry a moment before: the
	// pull under test, from the local emulator (#2111).
	"artifactregistryclients2111_test.go:TestIAMEnforcementArtifactRegistryOCIClients": "the dind container's pull from the instance's Artifact Registry",
	// The function image the build just published to the test's own
	// registry container, from 127.0.0.1 (#678).
	"functions_test.go:buildFunction": "the pull of the build's result from the test's local registry",
}

// scanDockerPullSites lists every docker run, create and pull in the Go
// files of dir (recursively, testdata's programs excluded): exec.Command or
// exec.CommandContext with a "docker" argument, or a call of a function
// whose name has "docker" in it (a test's helper), whose next argument is
// "run", "create" or "pull", or a []string that starts with one, directly,
// as a variable assigned one in the same function, or through append. The
// constants of the package whose value is "--pull=never" count as the flag.
// It also answers the string literals with an image digest (@sha256:) and
// the sites whose argument list it could not resolve.
func scanDockerPullSites(t *testing.T, root, dir string) (sites []dockerPullSite, pins []string, unresolved []string) {
	t.Helper()
	fset := token.NewFileSet()
	type file struct {
		path string
		af   *ast.File
	}
	var files []file
	never := map[string]bool{}
	err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") {
			return nil
		}
		af, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			return err
		}
		files = append(files, file{p, af})
		for _, d := range af.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, s := range gd.Specs {
				vs := s.(*ast.ValueSpec)
				for i, n := range vs.Names {
					if i < len(vs.Values) && stringLit(vs.Values[i]) == "--pull=never" {
						never[n.Name] = true
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// A digest; not the placeholder of all zeros (a resource URI in a
	// Terraform fixture).
	digest := regexp.MustCompile(`@sha256:[0-9a-f]{64}`)
	placeholder := "@sha256:" + strings.Repeat("0", 64)
	for _, f := range files {
		rel, _ := filepath.Rel(root, f.path)
		ast.Inspect(f.af, func(n ast.Node) bool {
			if lit, ok := n.(*ast.BasicLit); ok && lit.Kind == token.STRING && digest.MatchString(strings.ReplaceAll(lit.Value, placeholder, "")) {
				pins = append(pins, fmt.Sprintf("%s:%d: %s", rel, fset.Position(lit.Pos()).Line, lit.Value))
			}
			return true
		})
		for _, d := range f.af.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			// The function's parameters and its closures': a docker
			// command whose arguments are one is a wrapper, whose callers
			// are the sites.
			params := map[string]bool{}
			addParams := func(ft *ast.FuncType) {
				for _, f := range ft.Params.List {
					for _, n := range f.Names {
						params[n.Name] = true
					}
				}
			}
			addParams(fd.Type)
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if fl, ok := n.(*ast.FuncLit); ok {
					addParams(fl.Type)
				}
				return true
			})
			// The []string variables the function assigns a list to.
			vars := map[string][]ast.Expr{}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				as, ok := n.(*ast.AssignStmt)
				if !ok || len(as.Lhs) != len(as.Rhs) {
					return true
				}
				for i, l := range as.Lhs {
					id, ok := l.(*ast.Ident)
					if !ok {
						continue
					}
					// The last assignment in the source wins: an append of
					// the variable carries what it held.
					if elts := flattenArgs(as.Rhs[i], vars); elts != nil {
						vars[id.Name] = elts
					}
				}
				return true
			})
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				c, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				var args []ast.Expr
				switch fun := c.Fun.(type) {
				case *ast.SelectorExpr:
					if x, ok := fun.X.(*ast.Ident); !ok || x.Name != "exec" || (fun.Sel.Name != "Command" && fun.Sel.Name != "CommandContext") {
						return true
					}
					for i, a := range c.Args {
						if stringLit(a) == "docker" {
							args = c.Args[i+1:]
							break
						}
					}
					if args == nil {
						return true
					}
				case *ast.Ident:
					if !strings.Contains(strings.ToLower(fun.Name), "docker") {
						return true
					}
					args = c.Args
					if len(args) > 0 && stringLit(args[0]) == "" {
						if _, isLit := args[0].(*ast.BasicLit); isLit {
							args = args[1:] // dockerIn's container, "" for the host
						}
					}
					if len(args) > 0 && stringLit(args[0]) == "docker" {
						args = args[1:]
					}
				default:
					return true
				}
				var flat []ast.Expr
				for _, a := range args {
					if e := flattenArgs(a, vars); e != nil {
						flat = append(flat, e...)
					} else {
						flat = append(flat, a)
					}
				}
				if len(flat) == 0 {
					return true
				}
				op := stringLit(flat[0])
				if id, ok := flat[0].(*ast.Ident); ok && op == "" && params[id.Name] {
					return true
				}
				if op == "" {
					if _, ok := c.Fun.(*ast.SelectorExpr); ok {
						unresolved = append(unresolved, fmt.Sprintf("%s:%d (%s)", rel, fset.Position(c.Pos()).Line, fd.Name.Name))
					}
					return true
				}
				if op != "run" && op != "create" && op != "pull" {
					return true
				}
				s := dockerPullSite{file: rel, fn: fd.Name.Name, op: op, line: fset.Position(c.Pos()).Line}
				for _, a := range flat {
					if stringLit(a) == "--pull=never" {
						s.never = true
					}
					if id, ok := a.(*ast.Ident); ok && never[id.Name] {
						s.never = true
					}
				}
				sites = append(sites, s)
				return true
			})
		}
	}
	sort.Slice(sites, func(i, j int) bool { return sites[i].String() < sites[j].String() })
	return sites, pins, unresolved
}

// stringLit is e's value when it is a string literal, else "".
func stringLit(e ast.Expr) string {
	lit, ok := e.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return ""
	}
	s, err := strconv.Unquote(lit.Value)
	if err != nil {
		return ""
	}
	return s
}

// flattenArgs is the elements of a []string{...}, an append of lists, or a
// variable assigned one (from vars), in order; nil when e is none of them.
func flattenArgs(e ast.Expr, vars map[string][]ast.Expr) []ast.Expr {
	switch e := e.(type) {
	case *ast.CompositeLit:
		if at, ok := e.Type.(*ast.ArrayType); ok {
			if id, ok := at.Elt.(*ast.Ident); ok && id.Name == "string" {
				return append([]ast.Expr{}, e.Elts...)
			}
		}
	case *ast.Ident:
		return vars[e.Name]
	case *ast.CallExpr:
		if id, ok := e.Fun.(*ast.Ident); ok && id.Name == "append" && len(e.Args) > 0 {
			out := flattenArgs(e.Args[0], vars)
			if out == nil {
				return nil
			}
			for _, a := range e.Args[1:] {
				if f := flattenArgs(a, vars); f != nil {
					out = append(out, f...)
				} else {
					out = append(out, a)
				}
			}
			return out
		}
	}
	return nil
}

// TestTestImagesAreNeverPulled3207: no test in test/compat, test/browser or
// test/e2e pulls an image from a registry (#3207, following #3203). Under
// gocage's block (CLOUDBURROW_REQUIRE_PREBUILT_TEST_IMAGES), Docker's pull
// of an image absent from the runner resolved Docker Hub inside the test:
// main run 50300018791's alloydb 21/24. So:
//
//   - every docker run and docker create passes --pull=never (a literal, or
//     a constant of the package with that value), so an image missing at
//     that point fails there, naming it, and is never fetched;
//   - no test runs docker pull, but for dockerPullAllowed's pulls from the
//     instance's own registry;
//   - no Go file of those trees names an image by its registry digest: a
//     Docker Hub image a test runs is a prebuilt test image
//     (test/compat/testdata/<name>/Dockerfile, a FROM of the pin and
//     nothing else, built by .github/scripts/test-image.sh and loaded by
//     the parts that run it), or an image CI loads otherwise (the
//     instance's components, the tools image).
func TestTestImagesAreNeverPulled3207(t *testing.T) {
	root := repoRoot(t)
	total := 0
	for _, dir := range testImagePullTrees {
		sites, pins, unresolved := scanDockerPullSites(t, root, dir)
		for _, s := range sites {
			total++
			switch {
			case s.op == "pull":
				if why, ok := dockerPullAllowed[filepath.Base(s.file)+":"+s.fn]; ok {
					t.Logf("%s: allowed, %s", s, why)
					continue
				}
				t.Errorf("%s: a test never pulls an image; make it a prebuilt test image (test/compat/testdata, .github/scripts/test-image.sh) and run it with --pull=never", s)
			case !s.never:
				t.Errorf("%s without --pull=never: Docker would pull an image the runner lacks, inside the test", s)
			}
		}
		for _, p := range pins {
			t.Errorf("%s: names an image by its registry digest; run it as a prebuilt test image (test/compat/testdata/<name>/Dockerfile: FROM the pin) with --pull=never", p)
		}
		for _, u := range unresolved {
			t.Errorf("%s: a docker command whose arguments the scan cannot read; build its argument list as a []string literal in the function", u)
		}
	}
	checkFromOnlyTestImages(t, root)

	t.Logf("%d docker run, create and pull sites in %v", total, testImagePullTrees)
	// The scan's own floor: it finds the sites it was written against.
	if total < 60 {
		t.Errorf("found %d docker run, create and pull sites in %v; want at least 60 (is the scan still reading them?)", total, testImagePullTrees)
	}
}

// fromOnlyTestImages are the test images that are a registry image
// unchanged (#3203, #3207): each Dockerfile is one FROM of the pin, by
// digest, and nothing else; where the instance runs the same image, the pin
// is the instance's own (the Go constant), so the test runs what the
// product runs. "" for a pin of the tests' own.
var fromOnlyTestImages = map[string]string{
	"dmsmysql":      components.CloudSQLMySQL80Image,
	"dmspostgres":   components.CloudSQLPostgres15Image,
	"xtrabackup80":  components.XtraBackup80Image,
	"solr":          "",
	"curl":          "",
	"beampython":    beamrun.PythonImages["3.12"],
	"beamjava17":    beamrun.JavaImages["17"],
	"mavenjdk17":    beamrun.MavenImage,
	"cassandra":     "",
	"clickhouse":    "",
	"elasticsearch": "",
	"activemq":      "",
	"kafka":         components.ManagedKafkaImage,
	"apicurio":      "",
	"sparkpython":   "",
	"registry":      "",
}

// checkFromOnlyTestImages: each of fromOnlyTestImages is a test image
// test-image.sh builds (names or relayed), and its directory holds its
// Dockerfile alone, one FROM of a pin by digest (the Go constant's where
// one is given).
func checkFromOnlyTestImages(t *testing.T, root string) {
	t.Helper()
	var listed []string
	for _, sub := range []string{"names", "relayed"} {
		cmd := exec.Command("bash", ".github/scripts/test-image.sh", sub)
		cmd.Dir = root
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("test-image.sh %s: %v", sub, err)
		}
		listed = append(listed, strings.Fields(string(out))...)
	}
	from := regexp.MustCompile(`^FROM (\S+@sha256:[0-9a-f]{64})$`)
	for name, pin := range fromOnlyTestImages {
		if !slices.Contains(listed, name) {
			t.Errorf("test-image.sh builds no %s (neither names nor relayed)", name)
		}
		dir := filepath.Join(root, "test", "compat", "testdata", name)
		b, err := os.ReadFile(filepath.Join(dir, "Dockerfile"))
		if err != nil {
			t.Error(err)
			continue
		}
		var instructions []string
		for _, l := range bytes.Split(b, []byte("\n")) {
			if l = bytes.TrimSpace(l); len(l) > 0 && l[0] != '#' {
				instructions = append(instructions, string(l))
			}
		}
		if len(instructions) != 1 || !from.MatchString(instructions[0]) {
			t.Errorf("testdata/%s/Dockerfile is %q; want one FROM of a pin by digest and nothing else", name, instructions)
		} else if pin != "" && instructions[0] != "FROM "+pin {
			t.Errorf("testdata/%s/Dockerfile is %q; want FROM %s, the instance's pin", name, instructions[0], pin)
		}
		if entries, err := os.ReadDir(dir); err == nil && len(entries) != 1 {
			t.Errorf("testdata/%s holds %d entries; want its Dockerfile alone", name, len(entries))
		}
	}
}
