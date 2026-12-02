package beamrun

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestProvidedModules: every template is built in one of ProvidedModules,
// which lists each module once, sorted.
func TestProvidedModules(t *testing.T) {
	mods := ProvidedModules()
	if !slices.IsSorted(mods) || len(slices.Compact(slices.Clone(mods))) != len(mods) {
		t.Fatalf("ProvidedModules() = %v; want each module once, sorted", mods)
	}
	for _, n := range append(slices.Clone(ProvidedNames), YAMLTemplateName, "Jdbc_to_BigQuery_Flex") {
		if !slices.Contains(mods, providedModule(n)) {
			t.Errorf("%s is built in %s, which ProvidedModules() = %v does not list", n, providedModule(n), mods)
		}
	}
	for _, m := range ProvidedFlexNames {
		if !slices.Contains(mods, m) {
			t.Errorf("ProvidedModules() = %v has no %s", mods, m)
		}
	}
}

// TestBuildModuleKeepsACachedBuild: a module whose build is in the cache
// (its ok file and its templates' metadata, as the nightly's dataflow
// parts are given it, #2276) is read from there, with no Maven build, and
// a module that builds no provided template is refused.
func TestBuildModuleKeepsACachedBuild(t *testing.T) {
	p := &Provided{D: &Docker{}, Cache: t.TempDir()}
	dir := p.Dir("v1")
	if err := os.MkdirAll(filepath.Join(dir, "metadata"), 0o755); err != nil {
		t.Fatal(err)
	}
	for i, n := range ProvidedNames {
		b := fmt.Sprintf(`{"name": "Display %d", "internalName": %q, "mainClass": "x.Main%d"}`, i, n, i)
		if err := os.WriteFile(filepath.Join(dir, "metadata", fmt.Sprintf("t%d-generated-metadata.json", i)), []byte(b), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "ok"), []byte(templatesCommit+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// No docker is needed for a cached build: PATH has none.
	t.Setenv("PATH", t.TempDir())
	if err := p.BuildModule(context.Background(), "v1"); err != nil {
		t.Fatalf("BuildModule(v1) with the build cached: %v", err)
	}
	if err := p.BuildModule(context.Background(), "v2/no-such-module"); err == nil || !strings.Contains(err.Error(), "v2/no-such-module") {
		t.Errorf("BuildModule(v2/no-such-module) = %v; want it refused by name", err)
	}
	// An uncached module needs docker, and says so.
	if err := p.BuildModule(context.Background(), "v2/streaming-data-generator"); err == nil || !strings.Contains(err.Error(), "docker") {
		t.Errorf("BuildModule(v2/streaming-data-generator) without docker = %v; want docker named", err)
	}

	// PrefetchModule: nothing to fetch for a built module; an unknown
	// module refused; an unbuilt one needs docker, python's too (its
	// Yaml_Template classes are a Maven build, 7 minutes cold in nightly
	// run 46804332705).
	if err := p.PrefetchModule(context.Background(), "v1"); err != nil {
		t.Errorf("PrefetchModule(v1) with the build cached: %v", err)
	}
	if err := p.PrefetchModule(context.Background(), "v2/no-such-module"); err == nil || !strings.Contains(err.Error(), "v2/no-such-module") {
		t.Errorf("PrefetchModule(v2/no-such-module) = %v; want it refused by name", err)
	}
	for _, m := range []string{"python", "v2/streaming-data-generator"} {
		if err := p.PrefetchModule(context.Background(), m); err == nil || !strings.Contains(err.Error(), "docker") {
			t.Errorf("PrefetchModule(%s) without docker = %v; want docker named", m, err)
		}
	}
}
