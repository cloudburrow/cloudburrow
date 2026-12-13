package beamrun

import (
	"context"
	"errors"
	"strings"
	"testing"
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
