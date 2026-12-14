package cluster

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// blockRunner is fakeRunner, but a command starting with block waits for
// its context's end, as an exec.CommandContext killed by it does, after
// saying on started that it began.
type blockRunner struct {
	*fakeRunner
	block   string
	started chan string
	// inspectErr is set by an inspect run on a context already ended.
	inspectErr error
}

func (b *blockRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := name + " " + strings.Join(args, " ")
	if strings.HasPrefix(cmd, b.block) {
		b.fakeRunner.mu.Lock()
		b.fakeRunner.calls = append(b.fakeRunner.calls, cmd)
		b.fakeRunner.mu.Unlock()
		select {
		case b.started <- cmd:
		default:
		}
		<-ctx.Done()
		return "", errors.New("signal: killed")
	}
	if strings.HasPrefix(cmd, "docker inspect") && ctx.Err() != nil {
		b.inspectErr = ctx.Err()
		return "", ctx.Err()
	}
	return b.fakeRunner.Run(ctx, name, args...)
}

// TestStopInterruptedNamesWhatItLeftRunning (#2940): the user's Ctrl-C
// ends a node's stop at once, the nodes after it are not asked to stop,
// and the error names each node as Docker then describes it.
func TestStopInterruptedNamesWhatItLeftRunning(t *testing.T) {
	t.Parallel()
	b := &blockRunner{
		fakeRunner: newRunner().
			script("docker info", "29.0.0\n", nil).
			script("kind get clusters", "cloudburrow-ci\n", nil).
			script("kind get nodes", "cloudburrow-ci-control-plane\ncloudburrow-ci-worker\ncloudburrow-ci-worker2\n", nil).
			script("docker stop cloudburrow-ci-control-plane", "", nil).
			script("docker inspect -f {{.State.Running}} cloudburrow-ci-worker2", "true\n", nil).
			script("docker inspect -f {{.State.Running}} cloudburrow-ci-worker", "true\n", nil),
		block:   "docker stop cloudburrow-ci-worker",
		started: make(chan string, 1),
	}
	c := newTestCluster(t, b, "cloudburrow-ci")
	c.stopPause = 0
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errc := make(chan error, 1)
	go func() { errc <- c.Stop(ctx) }()
	select {
	case <-b.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the worker's docker stop never ran")
	}
	cancel() // the user's Ctrl-C
	var err error
	select {
	case err = <-errc:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not return within 10 s of its context's end")
	}
	var ie *StopInterruptedError
	if !errors.As(err, &ie) {
		t.Fatalf("Stop() = %v; want a *StopInterruptedError", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Stop() = %v; want it to wrap context.Canceled", err)
	}
	if !slices.Equal(ie.Stopped, []string{"cloudburrow-ci-control-plane"}) {
		t.Errorf("Stopped = %q; want the control plane alone", ie.Stopped)
	}
	if want := []string{"cloudburrow-ci-worker", "cloudburrow-ci-worker2"}; !slices.Equal(ie.Running, want) {
		t.Errorf("Running = %q; want %q", ie.Running, want)
	}
	if b.inspectErr != nil {
		t.Errorf("an inspect ran on the ended context (%v): what Docker says was never asked", b.inspectErr)
	}
	if b.ran("docker stop cloudburrow-ci-worker2") {
		t.Error("the stop went on to the next node after the interrupt")
	}
	msg := err.Error()
	for _, want := range []string{"interrupted", "left running: cloudburrow-ci-worker, cloudburrow-ci-worker2", "stopped: cloudburrow-ci-control-plane"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not say %q", msg, want)
		}
	}
}

// TestStopInterruptedReportsUnknownAndFinishedNodes (#2940): a node whose
// docker stop the interrupt cut short but Docker finished counts as
// stopped, and one Docker cannot be asked about as maybe left running.
func TestStopInterruptedReportsUnknownAndFinishedNodes(t *testing.T) {
	t.Parallel()
	b := &blockRunner{
		fakeRunner: newRunner().
			script("docker info", "29.0.0\n", nil).
			script("kind get clusters", "cloudburrow-ci\n", nil).
			script("kind get nodes", "cloudburrow-ci-control-plane\ncloudburrow-ci-worker\n", nil).
			script("docker inspect -f {{.State.Running}} cloudburrow-ci-control-plane", "false\n", nil).
			script("docker inspect -f {{.State.Running}} cloudburrow-ci-worker", "", errors.New("exit status 1: daemon busy")),
		block:   "docker stop cloudburrow-ci-control-plane",
		started: make(chan string, 1),
	}
	c := newTestCluster(t, b, "cloudburrow-ci")
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-b.started; cancel() }()
	err := c.Stop(ctx)
	var ie *StopInterruptedError
	if !errors.As(err, &ie) {
		t.Fatalf("Stop() = %v; want a *StopInterruptedError", err)
	}
	if !slices.Equal(ie.Stopped, []string{"cloudburrow-ci-control-plane"}) || len(ie.Running) != 0 ||
		!slices.Equal(ie.Unknown, []string{"cloudburrow-ci-worker"}) {
		t.Errorf("Stopped %q, Running %q, Unknown %q; want the control plane stopped, the worker unknown", ie.Stopped, ie.Running, ie.Unknown)
	}
	if !strings.Contains(err.Error(), "maybe left running (Docker did not say): cloudburrow-ci-worker") {
		t.Errorf("error %q does not name the worker as maybe left running", err)
	}
}

// TestStopListingIsBounded (#2940): a kind that never answers the node
// listing fails the stop after NodeListTimeout, saying none was stopped,
// rather than leaving it waiting.
func TestStopListingIsBounded(t *testing.T) {
	t.Parallel()
	b := &blockRunner{
		fakeRunner: newRunner().
			script("docker info", "29.0.0\n", nil).
			script("kind get clusters", "cloudburrow-ci\n", nil),
		block:   "kind get nodes",
		started: make(chan string, 1),
	}
	c := newTestCluster(t, b, "cloudburrow-ci")
	c.listTimeout = 50 * time.Millisecond
	errc := make(chan error, 1)
	go func() { errc <- c.Stop(context.Background()) }()
	var err error
	select {
	case err = <-errc:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop waited on the node listing past its bound")
	}
	if err == nil || !strings.Contains(err.Error(), "took longer than") || !strings.Contains(err.Error(), "none was stopped") {
		t.Fatalf("Stop() = %v; want the listing's bound named", err)
	}
	var ie *StopInterruptedError
	if errors.As(err, &ie) {
		t.Errorf("Stop() = %v: the listing's bound is not the user's interrupt", err)
	}
	if b.ran("docker stop") {
		t.Error("a node was stopped though the listing failed")
	}
	if NodeListTimeout <= 0 || NodeListTimeout > 5*time.Minute {
		t.Errorf("NodeListTimeout = %v; want a bound of a few minutes at most", NodeListTimeout)
	}
}

// TestStopInterruptedBeforeListing (#2940): an interrupt while the nodes
// are listed says every node is left as it was.
func TestStopInterruptedBeforeListing(t *testing.T) {
	t.Parallel()
	b := &blockRunner{
		fakeRunner: newRunner().
			script("docker info", "29.0.0\n", nil).
			script("kind get clusters", "cloudburrow-ci\n", nil),
		block:   "kind get nodes",
		started: make(chan string, 1),
	}
	c := newTestCluster(t, b, "cloudburrow-ci")
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-b.started; cancel() }()
	err := c.Stop(ctx)
	var ie *StopInterruptedError
	if !errors.As(err, &ie) || !strings.Contains(err.Error(), "every node of it is left as it was") {
		t.Fatalf("Stop() = %v; want an interrupt before any node was stopped", err)
	}
}
