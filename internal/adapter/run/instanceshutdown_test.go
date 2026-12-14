package run

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/k8s"
)

// shutdownKube streams pods for `get pods --watch` and records every other
// kubectl call.
type shutdownKube struct {
	mu      sync.Mutex
	watch   string
	watched []string
	calls   []string
	streams int
}

func (k *shutdownKube) Run(_ context.Context, _ string, args ...string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.calls = append(k.calls, strings.Join(args, " "))
	return "", nil
}

func (k *shutdownKube) Pipe(context.Context, io.Reader, io.Writer, io.Writer, ...string) error {
	return k8s.ErrCannotStream
}

func (k *shutdownKube) Stream(_ context.Context, args ...string) (io.ReadCloser, func() error, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.watched = append(k.watched, strings.Join(args, " "))
	k.streams++
	return io.NopCloser(strings.NewReader(k.watch)), func() error { return nil }, nil
}

func (k *shutdownKube) snapshot() (watched, calls []string, streams int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return append([]string(nil), k.watched...), append([]string(nil), k.calls...), k.streams
}

// revisionPod is a revision pod as kubectl prints it: grace is its
// deletionGracePeriodSeconds ("" when it is not being deleted) and qp its
// queue-proxy's state ("" for no status yet).
func revisionPod(name, grace, qp string) string {
	meta := `"name":"` + name + `"`
	if grace != "" {
		meta += `,"deletionTimestamp":"2026-12-14T15:00:00Z","deletionGracePeriodSeconds":` + grace
	}
	status := `{}`
	if qp != "" {
		status = `{"containerStatuses":[{"name":"user-container","state":{"running":{"startedAt":"2026-12-14T14:00:00Z"}}},` +
			`{"name":"queue-proxy","state":{"` + qp + `":{}}}]}`
	}
	return `{"metadata":{` + meta + `},"status":` + status + "}\n"
}

// TestDrainedLongShutdown: a revision pod's shutdown is shortened only once
// it is being deleted with a grace over Cloud Run's 10 s and its
// queue-proxy, which runs while requests are in flight, has stopped.
func TestDrainedLongShutdown(t *testing.T) {
	for _, c := range []struct {
		name, pod string
		want      bool
	}{
		{"running", revisionPod("a", "", "running"), false},
		{"draining", revisionPod("a", "300", "running"), false},
		{"drained", revisionPod("a", "300", "terminated"), true},
		{"drained, queue-proxy waiting", revisionPod("a", "3600", "waiting"), true},
		{"deleted before it started", revisionPod("a", "300", ""), true},
		{"already at 10 s", revisionPod("a", "10", "terminated"), false},
		{"shorter", revisionPod("a", "2", "terminated"), false},
		{"no grace recorded", `{"metadata":{"name":"a","deletionTimestamp":"2026-12-14T15:00:00Z"}}`, true},
		{"not deleted, no status", revisionPod("a", "", ""), false},
	} {
		var p shutdownPod
		if err := json.Unmarshal([]byte(c.pod), &p); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := p.drainedLongShutdown(); got != c.want {
			t.Errorf("%s: drainedLongShutdown = %v; want %v", c.name, got, c.want)
		}
	}
}

// TestInstanceShutdownShortensDrainedPods (#2945): the instance watches
// every revision pod, and each one that is drained but still has
// Knative's request-timeout grace is deleted again, once, with Cloud Run's
// 10 s, while a pod still serving its in-flight requests, a live pod and
// one already at 10 s are left alone.
func TestInstanceShutdownShortensDrainedPods(t *testing.T) {
	saved := shutdownRetry
	shutdownRetry = time.Hour
	defer func() { shutdownRetry = saved }()
	k := &shutdownKube{watch: revisionPod("live", "", "running") +
		revisionPod("in-flight", "300", "running") +
		revisionPod("scaled-in", "300", "terminated") +
		revisionPod("retired", "600", "terminated") +
		revisionPod("done", "10", "terminated")}
	s := NewServer(&Knative{Kube: k8s.NewWith(k, "k", "", "default")}, "inst", time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.StartInstanceShutdown(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, calls, _ := k.snapshot()
		if len(calls) >= 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	watched, calls, _ := k.snapshot()
	if len(watched) == 0 || !strings.Contains(watched[0], "-n default get pods -l serving.knative.dev/revision --watch -o json") {
		t.Errorf("watched %q; want every revision pod in the workload namespace", watched)
	}
	want := []string{
		"--kubeconfig k -n default delete pod scaled-in --ignore-not-found --wait=false --grace-period=10",
		"--kubeconfig k -n default delete pod retired --ignore-not-found --wait=false --grace-period=10",
	}
	if strings.Join(calls, "\n") != strings.Join(want, "\n") {
		t.Errorf("kubectl calls:\n%s\nwant:\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
	}
}

// TestInstanceShutdownWatchRestarts: the API server ends a watch after a
// while; the instance starts it again.
func TestInstanceShutdownWatchRestarts(t *testing.T) {
	saved := shutdownRetry
	shutdownRetry = time.Millisecond
	defer func() { shutdownRetry = saved }()
	k := &shutdownKube{}
	s := NewServer(&Knative{Kube: k8s.NewWith(k, "", "", "default")}, "inst", time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.StartInstanceShutdown(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, _, n := k.snapshot(); n >= 3 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the watch was not started again after kubectl ended")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestShortenDrainedRefusesGarbage: a stream that is not pods is an error
// (the watch is then started again), not a silent end.
func TestShortenDrainedRefusesGarbage(t *testing.T) {
	s := NewServer(&Knative{Kube: k8s.NewWith(&shutdownKube{}, "", "", "default")}, "inst", time.Second)
	if err := s.shortenDrained(context.Background(), strings.NewReader("not json")); err == nil {
		t.Error("a stream that is not JSON was read")
	}
}

// hangingKube is a kubectl whose watch prints its pods and then hangs until
// its context ends, as a watch on a dead connection does, and which records
// whether each other call had a deadline.
type hangingKube struct {
	mu          sync.Mutex
	watch       string
	streams     int
	calls       int
	noDeadlines int
}

func (k *hangingKube) Run(ctx context.Context, _ string, _ ...string) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.calls++
	if _, ok := ctx.Deadline(); !ok {
		k.noDeadlines++
	}
	return `{"items":[]}`, nil
}

func (k *hangingKube) Pipe(context.Context, io.Reader, io.Writer, io.Writer, ...string) error {
	return k8s.ErrCannotStream
}

func (k *hangingKube) Stream(ctx context.Context, _ ...string) (io.ReadCloser, func() error, error) {
	k.mu.Lock()
	k.streams++
	k.mu.Unlock()
	r, w := io.Pipe()
	go func() {
		_, _ = io.WriteString(w, k.watch)
		<-ctx.Done()
		_ = w.CloseWithError(io.ErrUnexpectedEOF)
	}()
	return r, func() error { return ctx.Err() }, nil
}

func (k *hangingKube) counts() (streams, calls, noDeadlines int) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.streams, k.calls, k.noDeadlines
}

// TestInstanceShutdownBoundsItsKubectl: a watch that hangs is stopped at
// the end of its round and started again, and every re-delete has a
// deadline, so no background kubectl call is unbounded.
func TestInstanceShutdownBoundsItsKubectl(t *testing.T) {
	savedRetry, savedRound := shutdownRetry, shutdownRound
	shutdownRetry, shutdownRound = time.Millisecond, 20*time.Millisecond
	defer func() { shutdownRetry, shutdownRound = savedRetry, savedRound }()
	k := &hangingKube{watch: revisionPod("scaled-in", "300", "terminated")}
	s := NewServer(&Knative{Kube: k8s.NewWith(k, "", "", "default")}, "inst", time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.StartInstanceShutdown(ctx)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if streams, calls, _ := k.counts(); streams >= 3 && calls >= 3 {
			break
		}
		if time.Now().After(deadline) {
			streams, calls, _ := k.counts()
			t.Fatalf("a hung watch was not started again: %d watches, %d re-deletes", streams, calls)
		}
	}
	if _, _, n := k.counts(); n != 0 {
		t.Errorf("%d re-deletes ran without a deadline", n)
	}
}

// TestShortenShutdownBoundsItsKubectl: the deleted workload's pod watch
// (shutdown.go) gives each kubectl call a deadline too.
func TestShortenShutdownBoundsItsKubectl(t *testing.T) {
	k := &hangingKube{}
	s := NewServer(&Knative{Kube: k8s.NewWith(k, "", "", "default")}, "inst", time.Second)
	s.shortenShutdownNow(context.Background(), labelService+"=svc")
	if _, calls, n := k.counts(); calls == 0 || n != 0 {
		t.Errorf("%d kubectl calls, %d without a deadline; want at least one, all with one", calls, n)
	}
}
