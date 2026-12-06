package modelgarden

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// heldDocker is fakeDocker whose Run waits for hold, and counts the
// containers it started.
type heldDocker struct {
	*fakeDocker
	hold    chan struct{}
	started atomic.Int32
}

func (d *heldDocker) Run(ctx context.Context, s RunSpec) error {
	select {
	case <-d.hold:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := d.fakeDocker.Run(ctx, s); err != nil {
		return err
	}
	d.started.Add(1)
	return nil
}

// TestResetProjectCancelsADeploy (#2405): a reset while a deploy is still
// starting its container cancels the deploy and waits for it, so no
// container starts after the reset; the deploy went on, its container
// serving until the deploy ended.
func TestResetProjectCancelsADeploy(t *testing.T) {
	m, fd := newManager(t, "text-generation", "")
	d := &heldDocker{fakeDocker: fd, hold: make(chan struct{})}
	m.Docker = d
	ctx := context.Background()
	p, err := m.Prepare(ctx, Request{Project: "p", Location: "us-central1", HFModelID: "acme/tiny", MachineType: "n1-standard-4"})
	if err != nil {
		t.Fatal(err)
	}
	ran := make(chan error, 1)
	go func() { ran <- m.Run(ctx, "p", "us-central1", p) }()
	// The deploy downloads the model, then waits to start its container.
	deadline := time.Now().Add(10 * time.Second)
	for {
		e, _ := m.Endpoint("p", "us-central1", p.Endpoint)
		if e.Deployed != nil && strings.HasPrefix(e.Deployed.Message, "Starting") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the deploy did not reach its container's start: %+v", e.Deployed)
		}
		time.Sleep(10 * time.Millisecond)
	}
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := m.ResetProject(rctx, "p"); err != nil {
		t.Fatalf("ResetProject: %v", err)
	}
	close(d.hold)
	select {
	case <-ran:
	case <-time.After(10 * time.Second):
		t.Fatal("the deploy did not end")
	}
	if n := d.started.Load(); n != 0 {
		t.Errorf("%d containers started after the reset", n)
	}
	if d.Running(ctx, m.containerName(p.Endpoint)) {
		t.Errorf("the deploy's container runs after the reset")
	}
}
