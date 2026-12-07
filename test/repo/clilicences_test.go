package repo

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/tools/clilicences/bundle"
)

// The provenance checks of #2625: every module and third_party/ directory
// a release archive's binaries link carries a permissive licence file the
// archive's LICENSES-cli.txt bundles, NOTICE names what needs naming, and
// dependencies.json's Go modules are the versions go.mod resolves.

// TestCLILicencesComplete is tools/clilicences -check for every release
// target: no linked module or third_party/ directory without a licence
// file at its root, without a licence licensecheck recognises, or with a
// GPL, LGPL, AGPL or SSPL licence.
func TestCLILicencesComplete(t *testing.T) {
	root := repoRoot(t)
	mods, err := bundle.Modules(root, bundle.ReleaseTargets)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range bundle.Check(mods) {
		t.Error(p)
	}
}

// TestNoticeNamesMPLModules: the Mozilla Public License asks a binary's
// recipients be told where its covered source is, which NOTICE does for
// each linked MPL-2.0 module by naming it.
func TestNoticeNamesMPLModules(t *testing.T) {
	root := repoRoot(t)
	notice, err := os.ReadFile(filepath.Join(root, "NOTICE"))
	if err != nil {
		t.Fatal(err)
	}
	mods, err := bundle.Modules(root, bundle.ReleaseTargets)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range mods {
		ids, err := bundle.Licences(m)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(ids, "MPL-2.0") && !strings.Contains(string(notice), m.Path) {
			t.Errorf("%s is MPL-2.0 and linked, but NOTICE does not name it", m.Path)
		}
	}
}

// TestThirdPartyProvenance: each third_party/ directory has a
// PROVENANCE.md, its upstream licence texts (beside it or under
// licenses/), and is named in NOTICE.
func TestThirdPartyProvenance(t *testing.T) {
	root := repoRoot(t)
	notice, err := os.ReadFile(filepath.Join(root, "NOTICE"))
	if err != nil {
		t.Fatal(err)
	}
	// noLicenceHere holds the directories whose upstream licence texts
	// ship elsewhere, and where.
	noLicenceHere := map[string]string{
		"spanner-emulator": "pins and patches only; the build's licenses.txt.gz is each archive's LICENSES-spanner-emulator.txt",
	}
	entries, err := os.ReadDir(filepath.Join(root, "third_party"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, "third_party", e.Name())
		if _, err := os.Stat(filepath.Join(dir, "PROVENANCE.md")); err != nil {
			t.Errorf("third_party/%s has no PROVENANCE.md", e.Name())
		}
		if !strings.Contains(string(notice), "third_party/"+e.Name()) {
			t.Errorf("NOTICE does not name third_party/%s", e.Name())
		}
		if _, ok := noLicenceHere[e.Name()]; ok {
			continue
		}
		files, _ := os.ReadDir(dir)
		found := false
		for _, f := range files {
			if isLicenceFile(f.Name()) || (f.IsDir() && f.Name() == "licenses") {
				found = true
			}
		}
		if !found {
			t.Errorf("third_party/%s has no licence file", e.Name())
		}
	}
}

// TestDependenciesGoModulesMatchGoMod: a dependencies.json component that
// names a module of CloudBurrow's build list records the version go.mod
// resolves, so the inventory a release ships says what it links.
func TestDependenciesGoModulesMatchGoMod(t *testing.T) {
	root := repoRoot(t)
	cmd := exec.Command("go", "list", "-m", "-f", "{{.Path}} {{.Version}}", "all")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("go list -m all: %v", err)
	}
	resolved := map[string]string{}
	for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if p, v, ok := strings.Cut(l, " "); ok {
			resolved[p] = v
		}
	}
	raw, err := os.ReadFile(filepath.Join(root, "dependencies.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	checked := 0
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch v := v.(type) {
		case map[string]any:
			mod, _ := v["module"].(string)
			ver, _ := v["version"].(string)
			if got, ok := resolved[mod]; ok && ver != "" {
				checked++
				if strings.TrimPrefix(ver, "v") != strings.TrimPrefix(got, "v") {
					t.Errorf("%s: dependencies.json has %s %s, go.mod resolves %s", path, mod, ver, got)
				}
			}
			for k, c := range v {
				walk(path+"/"+k, c)
			}
		case []any:
			for _, c := range v {
				walk(path+"[]", c)
			}
		}
	}
	walk("", doc)
	if checked == 0 {
		t.Fatal("dependencies.json names no module of the build list")
	}
}

// TestReleaseShipsCLILicences: each release archive carries the bundle.
func TestReleaseShipsCLILicences(t *testing.T) {
	root := repoRoot(t)
	b, err := os.ReadFile(filepath.Join(root, ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	want := `GOOS='' GOARCH='' go run ./tools/clilicences -targets "${GOOS}/${GOARCH}" -out "dist/${NAME}/LICENSES-cli.txt"`
	if !strings.Contains(string(b), want) {
		t.Errorf("release.yml's build step does not run %s", want)
	}
}
