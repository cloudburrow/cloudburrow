//go:build unix

package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
)

// interruptRunner answers Stop's listing for two nodes, and its docker stop
// of the first waits for its context's end, as Docker's stop of a node
// that takes long does.
type interruptRunner struct {
	mu      sync.Mutex
	calls   []string
	started chan struct{}
	once    sync.Once
}

func (r *interruptRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := name + " " + strings.Join(args, " ")
	r.mu.Lock()
	r.calls = append(r.calls, cmd)
	r.mu.Unlock()
	switch {
	case strings.HasPrefix(cmd, "docker info"):
		return "29.0.0", nil
	case cmd == "kind get clusters":
		return "cloudburrow-sig\n", nil
	case strings.HasPrefix(cmd, "kind get nodes"):
		return "cloudburrow-sig-control-plane\ncloudburrow-sig-worker\n", nil
	case strings.HasPrefix(cmd, "docker stop "):
		r.once.Do(func() { close(r.started) })
		<-ctx.Done()
		return "", errors.New("signal: killed")
	case strings.HasPrefix(cmd, "docker inspect "):
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "true", nil
	}
	return "", errors.New("unexpected command " + cmd)
}

// TestStopIsInterruptedByCtrlC (#2940): `cloudburrow stop` stops the
// nodes on interruptContext, so a SIGINT (Ctrl-C) ends a node's stop at
// once, rather than being ignored until its NodeStopTimeout, and the
// command says what is left running and how to finish. Landing 221 had
// given the nodes' stop context.WithoutCancel, which no signal ends.
func TestStopIsInterruptedByCtrlC(t *testing.T) {
	r := &interruptRunner{started: make(chan struct{})}
	c, err := cluster.New(cluster.Options{
		Name:       "cloudburrow-sig",
		NodeImage:  "kindest/node:v1.36.4",
		Kubeconfig: filepath.Join(t.TempDir(), "kubeconfig"),
		Runner:     r,
		LookPath:   func(n string) (string, error) { return "/usr/bin/" + n, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := interruptContext()
	defer stop()
	errc := make(chan error, 1)
	go func() { errc <- c.Stop(ctx) }()
	select {
	case <-r.started:
	case <-time.After(10 * time.Second):
		t.Fatal("the node's docker stop never ran")
	}
	// The handler is registered (interruptContext) until stop runs, which
	// is after this test has its answer, so the signal ends the context
	// and not the test binary.
	if err := syscall.Kill(syscall.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-errc:
	case <-time.After(20 * time.Second):
		t.Fatal("Ctrl-C did not interrupt the node's stop within 20 s")
	}
	var ie *cluster.StopInterruptedError
	if !errors.As(err, &ie) {
		t.Fatalf("Stop() = %v; want a *cluster.StopInterruptedError", err)
	}
	msg := describeClusterError(err).Error()
	for _, want := range []string{
		"interrupted",
		"left running: cloudburrow-sig-control-plane, cloudburrow-sig-worker",
		"Run `cloudburrow stop` again",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("stop's error %q does not say %q", msg, want)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, call := range r.calls {
		if call == "docker stop cloudburrow-sig-worker" {
			t.Error("the stop went on to the next node after Ctrl-C")
		}
	}
}
