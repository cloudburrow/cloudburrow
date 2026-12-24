package archtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// Rule: the credential every service port accepts is only ever the
// instance's (#3413). internal/apiauth/apiauthtest gives tests a token the
// process's check accepts, through apiauth.AlsoAccept; a program built
// with either would accept a credential the instance never issued. So no
// package depends on apiauthtest but a test helper package (one named
// ...test, as net/http/httptest, which only tests import: the rule holds
// for every package that imports such a helper), and no non-test file but
// a test helper's calls AlsoAccept.

const apiauthPkg = module + "/internal/apiauth"

func TestOnlyTestsAcceptTheTestCredential(t *testing.T) {
	found := map[string][]string{}
	for _, p := range packages(t) {
		if strings.HasSuffix(p.ImportPath, "test") {
			continue
		}
		for _, dep := range p.Deps {
			if dep == apiauthPkg+"/apiauthtest" {
				k := rel(p.ImportPath) + " -> internal/apiauth/apiauthtest"
				found[k] = append(found[k], "go list -deps "+rel(p.ImportPath))
			}
		}
		for _, f := range append(append([]string{}, p.GoFiles...), p.CgoFiles...) {
			path := filepath.Join(p.Dir, f)
			file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("%s: %v", path, err)
			}
			name := importName(file, apiauthPkg)
			if name == "" && p.ImportPath != apiauthPkg {
				continue
			}
			ast.Inspect(file, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch fn := call.Fun.(type) {
				case *ast.SelectorExpr:
					if id, ok := fn.X.(*ast.Ident); ok && id.Name == name && fn.Sel.Name == "AlsoAccept" {
						k := relFile(path) + ": apiauth.AlsoAccept"
						found[k] = append(found[k], relFile(path))
					}
				}
				return true
			})
		}
	}
	compare(t, "a program accepts apiauthtest's credential (#3413)", found, map[string]string{})
}

// importName is the name file refers to importPath by, "" when it does not
// import it.
func importName(file *ast.File, importPath string) string {
	for _, s := range file.Imports {
		if s.Path.Value != `"`+importPath+`"` {
			continue
		}
		if s.Name != nil {
			return s.Name.Name
		}
		return filepath.Base(importPath)
	}
	return ""
}
