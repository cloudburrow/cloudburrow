package modelgarden

import (
	"context"
	"path/filepath"
	"testing"
)

// TestResetProjectFreesContainers (#2401): a project's reset deletes its
// endpoints and models and removes their deployed models' containers,
// and leaves another project's.
func TestResetProjectFreesContainers(t *testing.T) {
	d := &fakeDocker{}
	m := &Manager{Instance: "t", StateFile: filepath.Join(t.TempDir(), "deployments.json"), Docker: d}
	ctx := context.Background()
	m.mu.Lock()
	m.load()
	for _, p := range []string{"p", "q"} {
		m.endpoints[key(p, "us-central1", "1")] = &Endpoint{Project: p, Location: "us-central1", ID: "1",
			Deployed: &DeployedModel{ID: "d", ModelID: "m", Container: "mg-" + p, Runtime: RuntimeDocker}}
		m.models[key(p, "us-central1", "m")] = &Model{Project: p, Location: "us-central1", ID: "m"}
	}
	m.mu.Unlock()
	for _, p := range []string{"p", "q"} {
		if err := d.Run(ctx, RunSpec{Name: "mg-" + p}); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.ResetProject(ctx, "p"); err != nil {
		t.Fatalf("ResetProject: %v", err)
	}
	if d.Running(ctx, "mg-p") {
		t.Errorf("p's serving container still runs after its reset")
	}
	if !d.Running(ctx, "mg-q") {
		t.Errorf("q's serving container went with p's reset")
	}
	if m.Has("p", "us-central1", "1") || len(m.ModelList("p", "-")) != 0 {
		t.Errorf("p's endpoint or model kept")
	}
	if !m.Has("q", "us-central1", "1") || len(m.ModelList("q", "-")) != 1 {
		t.Errorf("q's endpoint or model gone")
	}
	_ = d.Remove(ctx, "mg-q")
}
