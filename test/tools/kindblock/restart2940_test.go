package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeStates answers awaitRestart's questions about a node from a script,
// the last answer repeating, and records each reblock.
type fakeStates struct {
	mu       sync.Mutex
	answers  []string
	err      error
	asked    int
	onAsk    func(n int) // called with the count of questions so far
	reblocks []string
}

func (f *fakeStates) state(_ context.Context, node string) (string, error) {
	f.mu.Lock()
	f.asked++
	n := f.asked
	a := ""
	if len(f.answers) > 0 {
		a = f.answers[0]
		if len(f.answers) > 1 {
			f.answers = f.answers[1:]
		}
	}
	err := f.err
	cb := f.onAsk
	f.mu.Unlock()
	if cb != nil {
		cb(n)
	}
	return a, err
}

func (f *fakeStates) reblock(_ context.Context, node, kind string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reblocks = append(f.reblocks, node+" "+kind)
}

func restartWatcher(t *testing.T, f *fakeStates) *watcher {
	t.Helper()
	dir := t.TempDir()
	log, err := os.Create(filepath.Join(dir, "kindblock.log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { log.Close() })
	return &watcher{dir: dir, log: log, nodes: map[string]context.CancelFunc{},
		reblock: f.reblock, state: f.state, restartPoll: time.Millisecond}
}

func readLog(t *testing.T, w *watcher) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(w.dir, "kindblock.log"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// runAwait runs awaitRestart until it returns, or fails the test after
// 10 s.
func runAwait(t *testing.T, w *watcher, nctx context.Context, started string) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.awaitRestart(context.Background(), nctx, "cloudburrow-ci-worker", "cloudburrow-ci", started)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("awaitRestart did not return")
	}
}

// TestAwaitRestartBlocksANodeDockerStartedAgain (#2940): a node keep let
// go because Docker said it stopped, which Docker then runs again from a
// new start with no start event reaching the watch, is blocked again.
// Before, the watch forgot the node once it stopped.
func TestAwaitRestartBlocksANodeDockerStartedAgain(t *testing.T) {
	t.Parallel()
	const t1, t2 = "2026-12-14T10:00:00.1Z", "2026-12-14T10:05:00.2Z"
	f := &fakeStates{answers: []string{"false " + t1, "false " + t1, "true " + t2}}
	w := restartWatcher(t, f)
	runAwait(t, w, context.Background(), t1)
	if len(f.reblocks) != 1 || f.reblocks[0] != "cloudburrow-ci-worker cloudburrow-ci" {
		t.Fatalf("reblocks = %q; want the restarted node blocked again once", f.reblocks)
	}
	if log := readLog(t, w); !strings.Contains(log, "node cloudburrow-ci-worker (cloudburrow-ci) started again (at "+t2) {
		t.Errorf("kindblock.log does not name the restart:\n%s", log)
	}
}

// TestAwaitRestartLeavesTheStartEventFirst (#2940): the start event's own
// run of the block (which ends this one's context) is not doubled.
func TestAwaitRestartLeavesTheStartEventFirst(t *testing.T) {
	t.Parallel()
	nctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &fakeStates{answers: []string{"false t1", "true t2"}}
	f.onAsk = func(n int) {
		if n == 2 { // the event's w.start replaces this run as Docker starts it
			cancel()
		}
	}
	w := restartWatcher(t, f)
	runAwait(t, w, nctx, "t1")
	if len(f.reblocks) != 0 {
		t.Fatalf("reblocks = %q; the start event had blocked it", f.reblocks)
	}
}

// TestAwaitRestartWaitsOutAStopAndEndsWithTheNode (#2940): a node still
// running from the start keep let go of (stopping, or gone but listed) is
// not blocked again, and a node Docker no longer knows ends the follow.
func TestAwaitRestartWaitsOutAStopAndEndsWithTheNode(t *testing.T) {
	t.Parallel()
	f := &fakeStates{answers: []string{"true t1", "true t1", "true t1", "false t1"}}
	w := restartWatcher(t, f)
	f.onAsk = func(n int) {
		if n == 6 {
			f.mu.Lock()
			f.err = errors.New("docker inspect: exit status 1: Error: No such object: cloudburrow-ci-worker")
			f.mu.Unlock()
		}
	}
	runAwait(t, w, context.Background(), "t1")
	if len(f.reblocks) != 0 {
		t.Fatalf("reblocks = %q; want none for a node that never started again", f.reblocks)
	}
	if f.asked < 6 {
		t.Errorf("asked Docker %d times; want it followed until it was removed", f.asked)
	}
}

// TestAwaitRestartReadsTheStartItLostTrackOf (#2940): when start could
// not read when the node started, the first answer is that start, not a
// new one.
func TestAwaitRestartReadsTheStartItLostTrackOf(t *testing.T) {
	t.Parallel()
	f := &fakeStates{answers: []string{"true t1", "true t1", "false t1", "true t2"}}
	w := restartWatcher(t, f)
	runAwait(t, w, context.Background(), "")
	if len(f.reblocks) != 1 {
		t.Fatalf("reblocks = %q; want one, for the start at t2", f.reblocks)
	}
	if log := readLog(t, w); !strings.Contains(log, "at t2, after t1") {
		t.Errorf("kindblock.log does not name the start at t2:\n%s", log)
	}
}
