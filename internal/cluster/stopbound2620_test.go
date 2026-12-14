package cluster

import (
	"context"
	"sync"
	"testing"
	"time"
)

// deadlineRunner is stopRunner, recording the deadline each docker stop
// was given.
type deadlineRunner struct {
	*stopRunner
	mu        sync.Mutex
	deadlines []time.Duration
}

func (d *deadlineRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	if name == "docker" && len(args) > 0 && args[0] == "stop" {
		left := time.Duration(-1)
		if dl, ok := ctx.Deadline(); ok {
			left = time.Until(dl)
		}
		d.mu.Lock()
		d.deadlines = append(d.deadlines, left)
		d.mu.Unlock()
	}
	return d.stopRunner.Run(ctx, name, args...)
}

// TestStopBoundsEachNodeOnItsOwn (main run 49221467433's retry of run
// 4/29, 49268166348's crossservice 23/36): each node's stop has
// NodeStopTimeout, room for every ask of a node whose exit Docker missed,
// and is never left unbounded.
func TestStopBoundsEachNodeOnItsOwn(t *testing.T) {
	t.Parallel()
	s := &stopRunner{stops: []result{{err: errMissedExit}, {}}, inspect: []string{"true"}}
	d := &deadlineRunner{stopRunner: s}
	s.fakeRunner = newRunner().
		script("kind get clusters", "cloudburrow-ci\n", nil).
		script("kind get nodes", "cloudburrow-ci-control-plane\ncloudburrow-ci-worker\n", nil).
		script("docker info", "29.0.0\n", nil)
	c := newTestCluster(t, d, "cloudburrow-ci")
	c.stopPause = 0
	if err := c.Stop(context.Background()); err != nil {
		t.Fatalf("Stop() = %v", err)
	}
	if len(d.deadlines) != 3 {
		t.Fatalf("docker stop ran %d times, want 3 (two for the first node, one for the second)", len(d.deadlines))
	}
	for i, left := range d.deadlines {
		if left <= 0 || left > NodeStopTimeout {
			t.Errorf("docker stop %d had %v left; want a bound of at most NodeStopTimeout (%v)", i, left, NodeStopTimeout)
		}
	}
	// The second node's bound is its own, not what the first left.
	if d.deadlines[2] < NodeStopTimeout-time.Minute {
		t.Errorf("the second node's stop had %v; want close to NodeStopTimeout (%v)", d.deadlines[2], NodeStopTimeout)
	}
	if NodeStopTimeout < stopNodeTries*25*time.Second {
		t.Errorf("NodeStopTimeout %v leaves no room for %d asks of Docker's 20-s stop and kill", NodeStopTimeout, stopNodeTries)
	}
}
