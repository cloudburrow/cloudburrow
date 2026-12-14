package repo

import (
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
)

// #2276: every nightly dataflow part downloaded and unpacked all 22
// modules' template builds (23.7 GB in run 49036253171), 4 to 6 minutes of
// its 13, before its instance started; 41 of 43 parts then ran out of
// time. A part now fetches only the modules its tests launch templates
// from, which scripts/compat-dataflow-modules.tsv lists by test. These
// tests hold that file to the compat tests' sources.

const dataflowModulesFile = "compat-dataflow-modules.tsv"

// dataflowModulesExtra are the modules the tests whose names start with a
// key launch templates from without naming one: gcloud dataflow yaml run
// launches Yaml_Template, which is built in the python module.
var dataflowModulesExtra = map[string][]string{
	"TestGcloudDataflowYAMLRun": {"python"},
}

// compatDataflowModules finds, for each compat test COMPAT_DATAFLOW_TEMPLATE_TESTS
// selects, the DataflowTemplates modules of the provided templates whose
// names appear (as whole words) in string literals reachable from the
// test: its own body, and the package's functions, methods, variables
// and constants it refers to, transitively. A method is followed by name
// whatever its receiver, so the set can only be larger than the test's
// real one. The yaml module's launcher is built on python's
// (beamrun.BuildPipelineYAMLLauncher), so yaml brings python.
func compatDataflowModules(t *testing.T, tmpl *regexp.Regexp) map[string][]string {
	t.Helper()
	names := map[string]string{}
	for _, n := range beamrun.ProvidedNames {
		names[n] = "v1"
	}
	for n, m := range beamrun.ProvidedFlexNames {
		names[n] = m
	}
	files, err := filepath.Glob(filepath.Join("..", "compat", "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	type decl struct {
		lits []string
		refs []string
	}
	decls := map[string]*decl{}
	add := func(key string, n ast.Node) {
		d := decls[key]
		if d == nil {
			d = &decl{}
			decls[key] = d
		}
		ast.Inspect(n, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.BasicLit:
				if x.Kind == token.STRING {
					if s, err := strconv.Unquote(x.Value); err == nil {
						d.lits = append(d.lits, s)
					}
				}
			case *ast.Ident:
				d.refs = append(d.refs, x.Name)
			case *ast.SelectorExpr:
				d.refs = append(d.refs, "."+x.Sel.Name)
			}
			return true
		})
	}
	fset := token.NewFileSet()
	for _, f := range files {
		file, err := parser.ParseFile(fset, f, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, dd := range file.Decls {
			switch x := dd.(type) {
			case *ast.FuncDecl:
				key := x.Name.Name
				if x.Recv != nil {
					key = "." + key
				}
				add(key, x)
			case *ast.GenDecl:
				for _, s := range x.Specs {
					if v, ok := s.(*ast.ValueSpec); ok {
						for _, n := range v.Names {
							add(n.Name, v)
						}
					}
				}
			}
		}
	}
	word := regexp.MustCompile(`[A-Za-z0-9_]+`)
	out := map[string][]string{}
	for name := range decls {
		if strings.HasPrefix(name, ".") || !tmpl.MatchString(name) {
			continue
		}
		mods := map[string]bool{}
		for prefix, extra := range dataflowModulesExtra {
			if strings.HasPrefix(name, prefix) {
				for _, m := range extra {
					mods[m] = true
				}
			}
		}
		seen := map[string]bool{name: true}
		queue := []string{name}
		for len(queue) > 0 {
			d := decls[queue[0]]
			queue = queue[1:]
			for _, l := range d.lits {
				for _, w := range word.FindAllString(l, -1) {
					if m, ok := names[w]; ok {
						mods[m] = true
					}
				}
			}
			for _, r := range d.refs {
				if _, ok := decls[r]; ok && !seen[r] {
					seen[r] = true
					queue = append(queue, r)
				}
			}
		}
		if mods["yaml"] {
			mods["python"] = true
		}
		var list []string
		for m := range mods {
			list = append(list, m)
		}
		sort.Strings(list)
		out[name] = list
	}
	return out
}

func compatShardsVar(t *testing.T, name string) string {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	out, err := exec.Command(bash, "-c", `set -eu; . "$1"; printf '%s\n' "${!2}"`, "bash",
		filepath.Join("..", "..", "scripts", "compat-shards.sh"), name).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// TestDataflowPartModulesMatchTheTests: scripts/compat-dataflow-modules.tsv
// has a row for each test that launches provided templates, giving the
// modules its sources name, and every module is one the nightly builds.
// CLOUDBURROW_UPDATE_DATAFLOW_MODULES=1 rewrites the file's rows.
func TestDataflowPartModulesMatchTheTests(t *testing.T) {
	tmpl := regexp.MustCompile(compatShardsVar(t, "COMPAT_DATAFLOW_TEMPLATE_TESTS"))
	got := compatDataflowModules(t, tmpl)
	path := filepath.Join("..", "..", "scripts", dataflowModulesFile)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var header, rows []string
	for _, l := range strings.Split(strings.TrimRight(string(b), "\n"), "\n") {
		if strings.HasPrefix(l, "#") {
			header = append(header, l)
		} else if l != "" {
			rows = append(rows, l)
		}
	}
	var want []string
	built := beamrun.ProvidedModules()
	for name, mods := range got {
		if len(mods) == 0 {
			t.Errorf("%s matches COMPAT_DATAFLOW_TEMPLATE_TESTS but names no provided template; add its modules to dataflowModulesExtra", name)
			continue
		}
		for _, m := range mods {
			if !slices.Contains(built, m) {
				t.Errorf("%s needs module %s, which beamrun.ProvidedModules does not build", name, m)
			}
		}
		want = append(want, name+"\t"+strings.Join(mods, " "))
	}
	sort.Strings(want)
	if os.Getenv("CLOUDBURROW_UPDATE_DATAFLOW_MODULES") == "1" {
		body := strings.Join(header, "\n") + "\n" + strings.Join(want, "\n") + "\n"
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if !slices.Equal(rows, want) {
		t.Errorf("scripts/%s is out of date; rerun with CLOUDBURROW_UPDATE_DATAFLOW_MODULES=1. Want:\n%s", dataflowModulesFile, strings.Join(want, "\n"))
	}
}

// TestDataflowPartModulesShell: compat_dataflow_modules prints the slugs of
// the modules a part's tests need, once each, and fails on a template test
// the file has no row for (a part would otherwise build it with Maven, for
// longer than it may run).
func TestDataflowPartModulesShell(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not on PATH")
	}
	dir := t.TempDir()
	run := func(tests ...string) (string, error) {
		c := filepath.Join(dir, "c")
		if err := os.WriteFile(c, []byte(strings.Join(tests, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(bash, "-c", `set -eu; . "$1"; compat_dataflow_modules "$2"`, "bash",
			filepath.Join("..", "..", "scripts", "compat-shards.sh"), c).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	got := compatDataflowModules(t, regexp.MustCompile(compatShardsVar(t, "COMPAT_DATAFLOW_TEMPLATE_TESTS")))
	var a, b string
	for name, mods := range got {
		if slices.Contains(mods, "yaml") && a == "" {
			a = name
		}
		if slices.Equal(mods, []string{"v1"}) && b == "" {
			b = name
		}
	}
	if a == "" || b == "" {
		t.Fatalf("no yaml test (%q) or v1-only test (%q) to try", a, b)
	}
	out, err := run(a, b, "TestJavaDataflowWordCount")
	if err != nil {
		t.Fatalf("compat_dataflow_modules: %v\n%s", err, out)
	}
	var want []string
	for _, m := range append(append([]string{}, got[a]...), got[b]...) {
		s := strings.ReplaceAll(m, "/", "-")
		if !slices.Contains(want, s) {
			want = append(want, s)
		}
	}
	sort.Strings(want)
	if lines := strings.Fields(out); !slices.Equal(lines, want) {
		t.Errorf("compat_dataflow_modules %s %s = %q; want %q", a, b, lines, want)
	}
	if out, err := run("TestJavaDataflowWordCount"); err != nil || out != "" {
		t.Errorf("compat_dataflow_modules of a part with no template test = %q, %v; want nothing", out, err)
	}
	if out, err := run("TestDataflowProvidedNoSuchTest2276"); err == nil {
		t.Errorf("compat_dataflow_modules accepted a template test with no row: %q", out)
	}
}

// TestDataflowPartsFetchOnlyTheirModules: the dataflow job fetches the
// part's modules' builds (fetch-artifact.sh, by the build's artifact name)
// while the instance starts (started before the artifact service token is
// dropped), not every module's with download-artifact, and waits for them
// before its tests; the tools image builds meanwhile
// too, as in ci.yml's compat job.
func TestDataflowPartsFetchOnlyTheirModules(t *testing.T) {
	_, jobs := workflowJobs(t, nightlySQLWorkflow)
	d := jobs["dataflow"]
	for _, want := range []string{
		`compat_dataflow_modules "$d/c"`,
		"actions: read",
		// Started in a setup step before the artifact service token is
		// dropped (#2908), in the background; the test step waits for its
		// status.
		`nohup bash -c 'bash .github/scripts/dataflow-part-templates.sh "$RUNNER_TEMP/cb/dataflow-templates" $MODULES; echo $? > templates.status' > templates.log 2>&1 < /dev/null &`,
		`[ "$(cat templates.status)" != 0 ]`,
		`docker build -q --platform linux/amd64 -t "$tools_image"`,
		`wait "$tools_build"`,
	} {
		if !strings.Contains(d, want) {
			t.Errorf("%s's dataflow job does not contain %q", nightlySQLWorkflow, want)
		}
	}
	if strings.Contains(d, "pattern: dataflow-templates-*") {
		t.Errorf("%s's dataflow parts still download every module's build", nightlySQLWorkflow)
	}
	// The script finds a module's build by its directory, which
	// beamrun.Provided.Dir names after the release.
	if !regexp.MustCompile(`_RC[0-9][0-9]$`).MatchString(beamrun.TemplatesRelease) {
		t.Errorf("beamrun.TemplatesRelease %q no longer ends _RCnn, which dataflow-part-templates.sh's check expects", beamrun.TemplatesRelease)
	}
	s, err := os.ReadFile(filepath.Join("..", "..", ".github", "scripts", "dataflow-part-templates.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"fetch-artifact.sh", "dataflow-templates-$slug-????????????????", "_RC[0-9][0-9]"} {
		if !strings.Contains(string(s), want) {
			t.Errorf("dataflow-part-templates.sh does not contain %q", want)
		}
	}
}
