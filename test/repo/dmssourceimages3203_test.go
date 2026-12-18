package repo

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
)

// TestDMSSourceImagesAreNeverPulled3203: the Database Migration Service
// tests' source images (and the AlloyDB pooler test's psql) come from the
// prebuilt test images, never from a pull inside a test. Main run
// 50300018791's alloydb 21/24: the tests ran postgres:15-alpine and
// mysql:8.0 by their Docker Hub references, which no CI step loads into the
// runner's Docker, so each docker run or create of one pulled it from
// Docker Hub, and TestDataMigrationMySQLClientCertReverseSSH's resolved
// registry-1.docker.io behind gocage's block.
//
//   - testdata/dmsmysql and testdata/dmspostgres are each one FROM of the
//     component's pin (components.CloudSQLMySQL80Image and
//     CloudSQLPostgres15Image), by digest, and nothing else;
//   - no compat test names either Docker Hub reference itself: only
//     dmsMySQLImage and dmsPostgresImage, which ask prebuiltTestImage (which
//     fails under CLOUDBURROW_REQUIRE_PREBUILT_TEST_IMAGES, naming the image,
//     before it builds: TestTestImagesArePrebuiltAndLoaded), hand them out;
//   - every function that runs or creates a container of one passes
//     dmsNoPull, --pull=never, so Docker refuses rather than pulls an image
//     gone since.
func TestDMSSourceImagesAreNeverPulled3203(t *testing.T) {
	root := repoRoot(t)
	compatDir := filepath.Join(root, "test", "compat")
	for name, pin := range map[string]string{
		"dmsmysql":    components.CloudSQLMySQL80Image,
		"dmspostgres": components.CloudSQLPostgres15Image,
	} {
		if !strings.Contains(pin, "@sha256:") {
			t.Fatalf("%s's pin %q is not by digest", name, pin)
		}
		b, err := os.ReadFile(filepath.Join(compatDir, "testdata", name, "Dockerfile"))
		if err != nil {
			t.Fatal(err)
		}
		var instructions []string
		for _, l := range strings.Split(string(b), "\n") {
			if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
				instructions = append(instructions, l)
			}
		}
		if len(instructions) != 1 || instructions[0] != "FROM "+pin {
			t.Errorf("testdata/%s/Dockerfile is %q; want only FROM %s (the component's pin)", name, instructions, pin)
		}
		entries, err := os.ReadDir(filepath.Join(compatDir, "testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 {
			t.Errorf("testdata/%s holds %d entries; want its Dockerfile alone", name, len(entries))
		}
	}

	refs := []string{components.CloudSQLMySQL80Image, components.CloudSQLPostgres15Image}
	digest := func(ref string) string { _, d, _ := strings.Cut(ref, "@"); return d }
	images := regexp.MustCompile(`\bdms(MySQL|Postgres)Image\(`)
	createOrRun := regexp.MustCompile(`"(run|create)"`)
	files, err := filepath.Glob(filepath.Join(compatDir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	defined, checked := map[string]bool{}, 0
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, ref := range refs {
			if strings.Contains(string(src), digest(ref)) {
				t.Errorf("%s names %s by its Docker Hub digest; run it as dmsMySQLImage or dmsPostgresImage, the prebuilt test image", filepath.Base(f), ref)
			}
		}
		af, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range af.Decls {
			switch d := d.(type) {
			case *ast.FuncDecl:
				if d.Body == nil {
					continue
				}
				switch d.Name.Name {
				case "dmsMySQLImage", "dmsPostgresImage":
					defined[d.Name.Name] = true
					body := string(src[fset.Position(d.Body.Pos()).Offset:fset.Position(d.Body.End()).Offset])
					want := map[string]string{"dmsMySQLImage": "dmsmysql", "dmsPostgresImage": "dmspostgres"}[d.Name.Name]
					if !strings.Contains(body, `prebuiltTestImage(ctx, t, "`+want+`")`) {
						t.Errorf("%s does not hand out prebuiltTestImage's %s", d.Name.Name, want)
					}
					continue
				}
				body := string(src[fset.Position(d.Body.Pos()).Offset:fset.Position(d.Body.End()).Offset])
				if !images.MatchString(body) || !createOrRun.MatchString(body) {
					continue
				}
				checked++
				if !strings.Contains(body, "dmsNoPull") {
					t.Errorf("%s (%s) runs or creates a container of a DMS source image without dmsNoPull (--pull=never)", d.Name.Name, filepath.Base(f))
				}
			case *ast.GenDecl:
				for _, s := range d.Specs {
					vs, ok := s.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for i, n := range vs.Names {
						if n.Name != "dmsNoPull" || i >= len(vs.Values) {
							continue
						}
						defined["dmsNoPull"] = true
						if lit, ok := vs.Values[i].(*ast.BasicLit); !ok || lit.Value != `"--pull=never"` {
							t.Errorf("dmsNoPull is not \"--pull=never\"")
						}
					}
				}
			}
		}
	}
	for _, n := range []string{"dmsMySQLImage", "dmsPostgresImage", "dmsNoPull"} {
		if !defined[n] {
			t.Errorf("test/compat defines no %s", n)
		}
	}
	// startDMSSource, startDMSSourceWith, dmsRunSSH and alloyDBPsql.
	if checked < 4 {
		t.Errorf("found %d functions that run or create a container of a DMS source image; want at least 4", checked)
	}
}
