package cluster

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// apiRestartRunner is a cluster whose Secrets are not encrypted yet: encFake
// answers for its node and API server, gatedRunner for the rest. seen is
// called at each command.
type apiRestartRunner struct {
	*encFake
	rest *gatedRunner
	seen func(cmd string)
}

func (r *apiRestartRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	r.seen(name + " " + strings.Join(args, " "))
	if out, err := r.encFake.Run(ctx, name, args...); err == nil {
		return out, nil
	}
	return r.rest.Run(ctx, name, args...)
}

func (r *apiRestartRunner) RunInput(ctx context.Context, stdin []byte, name string, args ...string) (string, error) {
	r.seen(name + " " + strings.Join(args, " "))
	return r.encFake.RunInput(ctx, stdin, name, args...)
}

// Settled stays open while Start may still restart the API server, though
// it has answered already, and is closed once Start is done (#3430: a VM
// looked up during that restart was taken for gone).
func TestSettledAfterTheAPIServersRestart(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	close(release)
	r := &apiRestartRunner{encFake: &encFake{node: "cloudburrow-dev-control-plane", etcd: map[string]bool{"ns/plain": false}},
		rest: &gatedRunner{release: release}}
	comp := NewComponent(newTestCluster(t, r, "cloudburrow-dev"), "", time.Minute, io.Discard)
	comp.EncryptSecrets(t.TempDir())
	settled := func() bool {
		select {
		case <-comp.Settled():
			return true
		default:
			return false
		}
	}
	var mu sync.Mutex // Start runs commands in two goroutines at once
	answered, restarted := false, false
	r.seen = func(cmd string) {
		mu.Lock()
		defer mu.Unlock()
		answered = answered || strings.Contains(cmd, "/readyz")
		restarted = restarted || (answered && strings.Contains(cmd, applyConfigScript))
		if settled() {
			t.Errorf("settled before Start was done, at %.60q", cmd)
		}
	}
	if err := comp.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !restarted {
		t.Error("the API server was not restarted after it answered: this test checks nothing")
	}
	if !settled() {
		t.Error("not settled once Start succeeded")
	}
}
