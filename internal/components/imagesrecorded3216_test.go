package components_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// imagePin is a name[:tag]@sha256:<64 hex> image reference.
var imagePin = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]*(:[A-Za-z0-9_][A-Za-z0-9._-]*)?@sha256:[0-9a-f]{64}$`)

// repository is ref's name without its tag or digest.
func repository(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	slash := strings.LastIndex(ref, "/")
	if colon := strings.LastIndex(ref, ":"); colon > slash {
		return ref[:colon]
	}
	return ref
}

// normaliseImage treats the Docker Hub spellings of one image as the same
// reference: docker.io/library/mysql, docker.io/mysql and mysql, and
// docker.io/percona/x and percona/x.
func normaliseImage(ref string) string {
	if r, ok := strings.CutPrefix(ref, "docker.io/library/"); ok {
		return r
	}
	return strings.TrimPrefix(ref, "docker.io/")
}

// componentImagePins parses the package's non-test Go files and returns
// every exported constant or variable whose name ends in "Image" and whose
// value is a digest-pinned image reference, keyed by name. Values written
// as a concatenation of string literals and other package constants are
// folded.
func componentImagePins(t *testing.T) map[string]string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	exprs := map[string]ast.Expr{}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(fset, f, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range af.Decls {
			gd, ok := d.(*ast.GenDecl)
			if !ok || (gd.Tok != token.CONST && gd.Tok != token.VAR) {
				continue
			}
			for _, s := range gd.Specs {
				vs := s.(*ast.ValueSpec)
				for i, n := range vs.Names {
					if i < len(vs.Values) {
						exprs[n.Name] = vs.Values[i]
					}
				}
			}
		}
	}
	var eval func(e ast.Expr, depth int) (string, bool)
	eval = func(e ast.Expr, depth int) (string, bool) {
		if depth > 16 {
			return "", false
		}
		switch v := e.(type) {
		case *ast.BasicLit:
			if v.Kind != token.STRING {
				return "", false
			}
			s, err := strconv.Unquote(v.Value)
			return s, err == nil
		case *ast.ParenExpr:
			return eval(v.X, depth+1)
		case *ast.Ident:
			if x, ok := exprs[v.Name]; ok {
				return eval(x, depth+1)
			}
		case *ast.BinaryExpr:
			if v.Op != token.ADD {
				return "", false
			}
			l, ok1 := eval(v.X, depth+1)
			r, ok2 := eval(v.Y, depth+1)
			return l + r, ok1 && ok2
		}
		return "", false
	}
	out := map[string]string{}
	for name, e := range exprs {
		if !ast.IsExported(name) || !strings.HasSuffix(name, "Image") {
			continue
		}
		if s, ok := eval(e, 0); ok && imagePin.MatchString(s) {
			out[name] = s
		}
	}
	return out
}

// Every digest-pinned image the product runs is recorded in
// dependencies.json (#3216): an exported components.*Image constant or
// variable of the form name[:tag]@sha256:… must equal the image@digest of
// some inventory entry. XtraBackup24Image ran for months unrecorded because
// nothing built FROM it. docker.io/ and docker.io/library/ prefixes are
// ignored on both sides, so mysql:8.4@… matches docker.io/library/mysql:8.4@….
// An entry that records its tag as version (image "x", version "v1")
// records x:v1@digest, and a constant with no tag (x@digest) matches an
// entry of that repository and digest whatever its tag: the digest alone
// names the image.
func TestEveryComponentImageIsRecorded(t *testing.T) {
	inv, _ := inventory(t)
	recorded := map[string]bool{}
	for _, items := range inv {
		for _, e := range items {
			if e.Image == "" || e.Digest == nil {
				continue
			}
			recorded[normaliseImage(e.Image+"@"+*e.Digest)] = true
			recorded[normaliseImage(repository(e.Image)+"@"+*e.Digest)] = true
			if e.Version != "" && repository(e.Image) == e.Image {
				recorded[normaliseImage(e.Image+":"+e.Version+"@"+*e.Digest)] = true
			}
		}
	}
	pins := componentImagePins(t)
	if len(pins) < 40 {
		t.Fatalf("found only %d digest-pinned *Image declarations; the parser is missing some", len(pins))
	}
	if _, ok := pins["XtraBackup24Image"]; !ok {
		t.Fatal("XtraBackup24Image was not found; the parser is missing declarations")
	}
	names := make([]string, 0, len(pins))
	for n := range pins {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if !recorded[normaliseImage(pins[n])] {
			t.Errorf("components.%s = %q is not an image@digest dependencies.json records", n, pins[n])
		}
	}
}

func TestRepository(t *testing.T) {
	for in, want := range map[string]string{
		"mysql:8.4@sha256:x":                    "mysql",
		"apache/spark@sha256:x":                 "apache/spark",
		"localhost:5000/a/b:v1@sha256:x":        "localhost:5000/a/b",
		"localhost:5000/a/b":                    "localhost:5000/a/b",
		"registry.k8s.io/pause:3.10.2@sha256:x": "registry.k8s.io/pause",
	} {
		if got := repository(in); got != want {
			t.Errorf("repository(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNormaliseImage(t *testing.T) {
	for in, want := range map[string]string{
		"docker.io/library/mysql:8.4@sha256:x": "mysql:8.4@sha256:x",
		"docker.io/percona/x:2.4@sha256:x":     "percona/x:2.4@sha256:x",
		"mysql:8.4@sha256:x":                   "mysql:8.4@sha256:x",
		"registry.k8s.io/pause:3@sha256:x":     "registry.k8s.io/pause:3@sha256:x",
	} {
		if got := normaliseImage(in); got != want {
			t.Errorf("normaliseImage(%q) = %q, want %q", in, got, want)
		}
	}
}
