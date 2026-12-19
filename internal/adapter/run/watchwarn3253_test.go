package run

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/k8s"
)

// failingKube fails every kubectl call the way a cluster with Knative but
// no metrics-server, or a watch the API server keeps refusing, does.
type failingKube struct {
	mu      sync.Mutex
	runs    int
	streams int
}

func (k *failingKube) Run(context.Context, string, ...string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.runs++
	return "", &k8s.RunError{Err: errors.New("exit status 1"),
		Stderr: `error: the server doesn't have a resource type "pods.metrics.k8s.io"`}
}

func (k *failingKube) Pipe(context.Context, io.Reader, io.Writer, io.Writer, ...string) error {
	return k8s.ErrCannotStream
}

func (k *failingKube) Stream(context.Context, ...string) (io.ReadCloser, func() error, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.streams++
	return nil, nil, errors.New("exit status 1")
}

func (k *failingKube) counts() (runs, streams int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.runs, k.streams
}

// warnings records what a Server warns of.
type warnings struct {
	mu   sync.Mutex
	msgs []string
}

func (w *warnings) warn(msg string, _ ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.msgs = append(w.msgs, msg)
}

func (w *warnings) count(prefix string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := 0
	for _, m := range w.msgs {
		if strings.HasPrefix(m, prefix) {
			n++
		}
	}
	return n
}

// waitFor polls cond for up to 5 s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// TestCPUScalingWarnsOnceOnAPersistentFailure (#3253): once the instance
// has started the CPU driver (after Knative is ready), a failure every pass
// meets, such as no metrics-server, is warned of exactly once.
func TestCPUScalingWarnsOnceOnAPersistentFailure(t *testing.T) {
	saved := cpuInterval
	cpuInterval = 2 * time.Millisecond
	defer func() { cpuInterval = saved }()
	k := &failingKube{}
	w := &warnings{}
	s := NewServer(&Knative{Kube: k8s.NewWith(k, "k", "", "default")}, "inst", time.Second)
	s.warn = w.warn
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.StartCPUScaling(ctx)
	waitFor(t, "five failing passes", func() bool { runs, _ := k.counts(); return runs >= 10 })
	cancel()
	if n := w.count("Cloud Run could not scale on CPU utilization"); n != 1 {
		t.Errorf("%d CPU scaling warnings over many failing passes; want 1", n)
	}
}

// TestInstanceShutdownWarnsOnceOnAPersistentFailure (#3253): a shutdown
// watch that keeps failing after the instance started it is warned of
// exactly once.
func TestInstanceShutdownWarnsOnceOnAPersistentFailure(t *testing.T) {
	saved := shutdownRetry
	shutdownRetry = time.Millisecond
	defer func() { shutdownRetry = saved }()
	k := &failingKube{}
	w := &warnings{}
	s := NewServer(&Knative{Kube: k8s.NewWith(k, "k", "", "default")}, "inst", time.Second).
		WithNodeRuntime((&fakeNode{}).runtime())
	s.warn = w.warn
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.StartInstanceShutdown(ctx)
	waitFor(t, "five failing watches", func() bool { _, streams := k.counts(); return streams >= 5 })
	cancel()
	if n := w.count("Cloud Run could not watch its instances' shutdown"); n != 1 {
		t.Errorf("%d shutdown watch warnings over many failing watches; want 1", n)
	}
}

// TestBackgroundWatchersWarnNothingUntilStarted (#3253): building the
// adapter, as the run service does before the cluster exists, starts no
// watcher, so nothing calls kubectl and nothing is warned of.
func TestBackgroundWatchersWarnNothingUntilStarted(t *testing.T) {
	k := &failingKube{}
	w := &warnings{}
	s := NewServer(&Knative{Kube: k8s.NewWith(k, "k", "", "default")}, "inst", time.Second).
		WithNodeRuntime((&fakeNode{}).runtime())
	s.warn = w.warn
	time.Sleep(20 * time.Millisecond)
	if runs, streams := k.counts(); runs != 0 || streams != 0 {
		t.Errorf("%d kubectl calls and %d watches before the watchers started; want none", runs, streams)
	}
	if len(w.msgs) != 0 {
		t.Errorf("warnings %q before the watchers started; want none", w.msgs)
	}
}
