package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/admin"
	"github.com/cloudburrow/cloudburrow/internal/service/dataplex"
	"github.com/cloudburrow/cloudburrow/internal/service/resourcemanager"
	"github.com/cloudburrow/cloudburrow/internal/store"
)

// A purge runs every service's per-project reset; none may register the
// purged project again on the way (#3086: Dataplex's reset resolved the ID
// through Resource Manager, which registered it, so GetProject still found
// the project and CreateProject under its ID was AlreadyExists).
func TestAPurgeIsNotUndoneByAServiceReset(t *testing.T) {
	reg := resourcemanager.New(store.NewMemory())
	dp := dataplex.NewServer(reg.Backing(), appHubProjects{registry: func() *resourcemanager.Registry { return reg }})
	api := admin.NewAPI(admin.NewRecorder(10, nil))
	api.RegisterResetter(&dataplexResetter{srv: func() *dataplex.Server { return dp }})
	wirePurge(api, reg)

	const id = "purged-3086"
	if _, err := reg.Create(resourcemanager.Project{ProjectID: id}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Delete(id); err != nil {
		t.Fatal(err)
	}
	if err := reg.Purge(id); err != nil {
		t.Fatalf("Purge: %v", err)
	}
	if p, err := reg.Get(id); status.Code(err) != codes.NotFound {
		t.Fatalf("after the purge Get = %+v, %v; want NotFound", p, err)
	}
	if _, err := reg.Create(resourcemanager.Project{ProjectID: id}); err != nil {
		t.Fatalf("creating the purged ID again: %v", err)
	}
}

// projectlessResetters are the admin resetters that have nothing kept per
// project, so a purge has nothing of theirs to delete.
var projectlessResetters = map[string]string{
	// The single MySQL server application databases live on, not a Cloud
	// SQL instance: nothing in it is a project's.
	"mysqlResetter": "instance-wide MySQL server",
	// Site Verification's sites belong to the verifying user, not a project.
	"siteVerificationResetter": "per-user, not per-project",
}

// TestEveryResetterIsPartOfAPurge (#3086): a purge deletes a project's state
// in every service through admin.ProjectResetter, so every resetter this
// package defines (a type with Name and Reset) must also have ResetProject
// and be registered with RegisterResetter, or be listed in
// projectlessResetters with the reason. A new service that skips either
// would leave a purged project's resources behind under a reused ID.
func TestEveryResetterIsPartOfAPurge(t *testing.T) {
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	methods := map[string]map[string]bool{}
	var src strings.Builder
	for _, e := range entries {
		n := e.Name()
		if !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		b, err := os.ReadFile(n)
		if err != nil {
			t.Fatal(err)
		}
		src.Write(b)
		f, err := parser.ParseFile(fset, n, b, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Recv == nil || len(fd.Recv.List) != 1 {
				continue
			}
			typ := fd.Recv.List[0].Type
			if st, ok := typ.(*ast.StarExpr); ok {
				typ = st.X
			}
			id, ok := typ.(*ast.Ident)
			if !ok {
				continue
			}
			if methods[id.Name] == nil {
				methods[id.Name] = map[string]bool{}
			}
			methods[id.Name][fd.Name.Name] = true
		}
	}
	all := src.String()
	var resetters []string
	for typ, m := range methods {
		if m["Name"] && m["Reset"] && strings.HasSuffix(typ, "Resetter") {
			resetters = append(resetters, typ)
		}
	}
	sort.Strings(resetters)
	if len(resetters) < 40 {
		t.Fatalf("found only %d resetters (%v); the scan is broken", len(resetters), resetters)
	}
	for _, typ := range resetters {
		if _, ok := projectlessResetters[typ]; ok {
			if methods[typ]["ResetProject"] {
				t.Errorf("%s has ResetProject; take it off projectlessResetters", typ)
			}
			continue
		}
		if !methods[typ]["ResetProject"] {
			t.Errorf("%s has no ResetProject: a purged project's state in it would survive (#3086); add one, or list it in projectlessResetters with the reason", typ)
		}
		if !strings.Contains(all, typ+"{") {
			t.Errorf("%s is never constructed: register it with RegisterResetter so resets and purges reach it", typ)
		}
	}
}
