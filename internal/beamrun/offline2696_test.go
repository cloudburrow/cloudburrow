package beamrun

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/prefetch"
)

// Offline, a Google-provided template that is not built is refused at
// once, naming the prefetch flag that builds it, before any download
// (#2696).
func TestProvidedRefusesToBuildOffline2696(t *testing.T) {
	p := &Provided{D: &Docker{}, Cache: t.TempDir(), Offline: true}
	module := ProvidedModules()[0]
	err := p.BuildMaven(context.Background(), module)
	if !errors.Is(err, ErrOfflineBuild) {
		t.Fatalf("BuildMaven offline = %v, want ErrOfflineBuild", err)
	}
	if !strings.Contains(err.Error(), "--dataflow-templates="+module) || !strings.Contains(err.Error(), "Maven Central") {
		t.Errorf("the refusal does not say why or what to run: %v", err)
	}
}

// Offline, a YAML template's launch does not download Beam's expansion
// services or the launcher's packages: one not staged is refused at once,
// naming the module whose prefetch stages it, and one staged (its SHA-256
// matching) is used where it lies (#2696).
func TestYAMLStagingRefusesOffline2696(t *testing.T) {
	p := &Provided{D: &Docker{}, Cache: t.TempDir(), Offline: true}
	module := providedModule(YAMLTemplateName)
	_, err := p.YAMLJars(context.Background(), "pipeline:\n  transforms:\n    - type: ReadFromBigQuery\n")
	if !errors.Is(err, ErrOfflineBuild) {
		t.Fatalf("YAMLJars offline = %v, want ErrOfflineBuild", err)
	}
	if !strings.Contains(err.Error(), "--dataflow-templates="+module) || !strings.Contains(err.Error(), yamlJars[0].File) {
		t.Errorf("the refusal does not name the jar or what to run: %v", err)
	}
	if err := p.StageModuleJars(context.Background(), PipelineYAMLModule); !errors.Is(err, ErrOfflineBuild) ||
		!strings.Contains(err.Error(), "--dataflow-templates="+PipelineYAMLModule) {
		t.Errorf("StageModuleJars(yaml) offline = %v", err)
	}

	body := []byte("staged wheel")
	sum := sha256.Sum256(body)
	pk := PyPackage{Name: "x", Version: "1", File: "x-1.whl", URL: "http://example.invalid/x-1.whl", SHA256: hex.EncodeToString(sum[:])}
	path := filepath.Join(p.Cache, pk.File)
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := p.fetchStaged(context.Background(), pk, path, module); err != nil {
		t.Errorf("fetchStaged of a staged file offline = %v", err)
	}
}

// StageModuleJars stages the expansion services for the YAML templates'
// modules alone: another module's prefetch fetches nothing (#2696).
func TestStageModuleJarsOnlyForYAMLModules2696(t *testing.T) {
	p := &Provided{D: &Docker{}, Cache: t.TempDir(), Offline: true}
	for _, m := range ProvidedModules() {
		if m == providedModule(YAMLTemplateName) || m == PipelineYAMLModule {
			continue
		}
		if err := p.StageModuleJars(context.Background(), m); err != nil {
			t.Errorf("StageModuleJars(%s) = %v", m, err)
		}
	}
}

// Yaml_Template's launcher's build loads its Java and Python SDK
// containers from the offline cache (prefetch's dataflow group) before
// Docker would pull them (#2696).
func TestYAMLLauncherEnsuresItsImages2696(t *testing.T) {
	var asked []string
	prefetch.SetHostEnsure(func(_ context.Context, ref string) error {
		asked = append(asked, ref)
		return nil
	})
	t.Cleanup(func() { prefetch.SetHostEnsure(nil) })
	p := &Provided{D: &Docker{}, Cache: t.TempDir(), Offline: true}
	if _, err := p.BuildYAMLLauncher(context.Background()); !errors.Is(err, ErrOfflineBuild) {
		t.Fatalf("BuildYAMLLauncher offline without a build = %v, want ErrOfflineBuild", err)
	}
	for _, want := range []string{JavaImages[providedJava], PythonImages[LauncherImage]} {
		if !slices.Contains(asked, want) {
			t.Errorf("BuildYAMLLauncher did not load %s from the offline cache first (asked %v)", want, asked)
		}
	}
}
