package alloydb

import (
	"context"
	"testing"
	"time"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
)

// heldEngine is fakeEngine whose Start waits for hold.
type heldEngine struct {
	*fakeEngine
	hold chan struct{}
}

func (e *heldEngine) Start(ctx context.Context, spec ServerSpec) error {
	select {
	case <-e.hold:
	case <-ctx.Done():
		return ctx.Err()
	}
	return e.fakeEngine.Start(ctx, spec)
}

// TestResetProjectWaitsForACreate (#2401): a reset of a project with an
// instance being created waits for the create, then removes the server it
// started; it was left running.
func TestResetProjectWaitsForACreate(t *testing.T) {
	f := newFixture(t, Options{})
	f.cluster(t, false)
	held := &heldEngine{fakeEngine: f.eng, hold: make(chan struct{})}
	f.s.opts.Engine = held
	if _, err := f.s.CreateInstance(context.Background(), &alloydbpb.CreateInstanceRequest{Parent: cluster, InstanceId: "primary",
		Instance: &alloydbpb.Instance{InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}}}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- f.s.ResetProject(context.Background(), "p1") }()
	select {
	case err := <-done:
		t.Fatalf("ResetProject returned %v while the create ran", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(held.hold)
	if err := <-done; err != nil {
		t.Fatalf("ResetProject: %v", err)
	}
	f.eng.mu.Lock()
	defer f.eng.mu.Unlock()
	if len(f.eng.running) != 0 {
		t.Errorf("servers still running after the reset: %v", f.eng.running)
	}
}
