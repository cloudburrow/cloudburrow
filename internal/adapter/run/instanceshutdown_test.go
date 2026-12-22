package run

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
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

// stoppingPod is a revision pod as kubectl prints it, on node-1: grace is
// its deletionGracePeriodSeconds ("" when it is not being deleted), and its
// deletion was asked for at asked.
func stoppingPod(name, grace string, asked time.Time) string {
	meta := `"name":"` + name + `","uid":"uid-` + name + `"`
	if grace != "" {
		g, _ := time.ParseDuration(grace + "s")
		meta += `,"deletionTimestamp":"` + asked.Add(g).UTC().Format(time.RFC3339Nano) + `","deletionGracePeriodSeconds":` + grace
	}
	return `{"metadata":{` + meta + `},"spec":{"nodeName":"node-1"},"status":{"containerStatuses":[{"name":"queue-proxy","state":{"running":{}}}]}}` + "\n"
}

// fakeNode is a node's container runtime: each pod (by UID) has its
// containers; a kill stops the ones it names and is recorded with its time.
type fakeNode struct {
	mu          sync.Mutex
	pods        map[string][]NodeContainer
	kills       []string
	killedAt    []time.Time
	reads       int
	noDeadlines int
	err         error
}

func (f *fakeNode) runtime() *NodeRuntime {
	return &NodeRuntime{
		Containers: func(ctx context.Context, node, uid string) ([]NodeContainer, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.reads++
			if _, ok := ctx.Deadline(); !ok {
				f.noDeadlines++
			}
			if node != "node-1" {
				return nil, errors.New("no such node")
			}
			if f.err != nil {
				return nil, f.err
			}
			return append([]NodeContainer(nil), f.pods[uid]...), nil
		},
		Kill: func(ctx context.Context, node string, ids []string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			if _, ok := ctx.Deadline(); !ok {
				f.noDeadlines++
			}
			f.kills = append(f.kills, node+" "+strings.Join(ids, " "))
			f.killedAt = append(f.killedAt, time.Now())
			for uid, cs := range f.pods {
				for i := range cs {
					if slices.Contains(ids, cs[i].ID) {
						cs[i].Running, cs[i].FinishedAt = false, time.Now()
					}
				}
				f.pods[uid] = cs
			}
			return nil
		},
	}
}

func (f *fakeNode) snapshot() (kills []string, at []time.Time, reads, noDeadlines int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.kills...), append([]time.Time(nil), f.killedAt...), f.reads, f.noDeadlines
}

// fastShutdown shortens the shutdown's times for a test.
func fastShutdown(t *testing.T) {
	t.Helper()
	kill, poll, retry := shutdownKill, shutdownPoll, shutdownRetry
	shutdownKill, shutdownPoll, shutdownRetry = 100*time.Millisecond, 5*time.Millisecond, time.Hour
	t.Cleanup(func() { shutdownKill, shutdownPoll, shutdownRetry = kill, poll, retry })
}

// TestDrainEnd: a stopping pod's drain is over once no queue-proxy runs;
// it ended at queue-proxy's exit (the last attempt's), never before the
// stop began, and when the runtime gives no exit time, when it was seen.
func TestDrainEnd(t *testing.T) {
	began := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	seen := began.Add(time.Minute)
	qp := func(running bool, at time.Time) NodeContainer {
		return NodeContainer{ID: "q", Name: queueProxy, Running: running, FinishedAt: at}
	}
	user := NodeContainer{ID: "u", Name: "user-container", Running: true}
	for _, c := range []struct {
		name    string
		cs      []NodeContainer
		want    time.Time
		drained bool
	}{
		{"draining", []NodeContainer{user, qp(true, time.Time{})}, time.Time{}, false},
		{"drained", []NodeContainer{user, qp(false, began.Add(31*time.Second))}, began.Add(31 * time.Second), true},
		{"restarted, then drained", []NodeContainer{user, qp(false, began.Add(-time.Hour)), qp(false, began.Add(40*time.Second))}, began.Add(40 * time.Second), true},
		{"restarted, draining", []NodeContainer{user, qp(false, began.Add(-time.Hour)), qp(true, time.Time{})}, time.Time{}, false},
		{"queue-proxy gone before the stop", []NodeContainer{user, qp(false, began.Add(-time.Hour))}, began, true},
		{"no queue-proxy", []NodeContainer{user}, began, true},
		{"no exit time", []NodeContainer{user, qp(false, time.Time{})}, seen, true},
	} {
		got, drained := drainEnd(c.cs, began, seen)
		if drained != c.drained || !got.Equal(c.want) {
			t.Errorf("%s: drainEnd = %v, %v; want %v, %v", c.name, got, drained, c.want, c.drained)
		}
	}
}

// TestDrainEndKeepsTheExitsClock (#3346): a queue-proxy exit at the very
// time the stop began (the pod's JSON gives began as a wall-clock time
// only; on macOS the wall clock ticks in microseconds, so the two often
// tie) is the drain's end as the exit's own stamp, monotonic reading and
// all, so the kill is timed on the clock that measures elapsed time.
func TestDrainEndKeepsTheExitsClock(t *testing.T) {
	exit := time.Now()
	began := exit.Round(0) // the same instant, without a monotonic reading
	cs := []NodeContainer{{ID: "q", Name: queueProxy, FinishedAt: exit}}
	got, drained := drainEnd(cs, began, exit.Add(time.Minute))
	if !drained || got != exit {
		t.Errorf("drainEnd = %v, %v; want queue-proxy's exit %v, true", got, drained, exit)
	}
}

// TestShutdownPodStopping: a pod is followed once it is being deleted on a
// node; its stop began at its deletionTimestamp less its grace.
func TestShutdownPodStopping(t *testing.T) {
	asked := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name, pod string
		want      bool
	}{
		{"live", stoppingPod("a", "", asked), false},
		{"stopping", stoppingPod("a", "300", asked), true},
		{"not scheduled", strings.Replace(stoppingPod("a", "300", asked), `"nodeName":"node-1"`, `"nodeName":""`, 1), false},
		{"no uid", strings.Replace(stoppingPod("a", "300", asked), `"uid":"uid-a",`, ``, 1), false},
	} {
		var p shutdownPod
		if err := json.Unmarshal([]byte(c.pod), &p); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := p.stopping(); got != c.want {
			t.Errorf("%s: stopping = %v; want %v", c.name, got, c.want)
		}
		if c.want && !p.stopBegan().Equal(asked) {
			t.Errorf("%s: stopBegan = %v; want %v", c.name, p.stopBegan(), asked)
		}
	}
}

// TestInstanceShutdownKillsTenSecondsAfterTheDrain (#2955): the kubelet
// keeps the grace a stop began with (Knative's request timeout) and the
// pod's status lags the node, so the instance reads each stopping revision
// pod on its node. However the pod came to be deleted (a deleted service or
// revision, scale-in, scale to zero, a retired revision), what still runs
// of it is killed shutdownKill after queue-proxy exited, once, and not
// before; queue-proxy is not killed. A pod still draining (its in-flight
// requests keep the request timeout), a live pod and one whose containers
// exited on their SIGTERM are not killed; nor is a pod the watch prints
// twice killed twice.
func TestInstanceShutdownKillsTenSecondsAfterTheDrain(t *testing.T) {
	fastShutdown(t)
	// queue-proxy exits at the very time the stop began, as it often does
	// on macOS's microsecond wall clock (#3346): the kill must still come
	// shutdownKill after the exit in elapsed time.
	drainedAt := time.Now()
	asked := drainedAt
	node := &fakeNode{pods: map[string][]NodeContainer{
		"uid-live":      {{ID: "l1", Name: "user-container", Running: true}, {ID: "l2", Name: queueProxy, Running: true}},
		"uid-in-flight": {{ID: "f1", Name: "user-container", Running: true}, {ID: "f2", Name: queueProxy, Running: true}},
		"uid-drained": {{ID: "d1", Name: "user-container", Running: true}, {ID: "d3", Name: "sidecar", Running: true},
			{ID: "d2", Name: queueProxy, FinishedAt: drainedAt}},
		"uid-exited": {{ID: "e1", Name: "user-container", FinishedAt: drainedAt}, {ID: "e2", Name: queueProxy, FinishedAt: drainedAt}},
	}}
	k := &shutdownKube{watch: stoppingPod("live", "", asked) +
		stoppingPod("in-flight", "300", asked) +
		stoppingPod("drained", "300", asked) +
		stoppingPod("exited", "600", asked) +
		stoppingPod("drained", "300", asked)}
	s := NewServer(&Knative{Kube: k8s.NewWith(k, "k", "", "default")}, "inst", time.Second).WithNodeRuntime(node.runtime())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.StartInstanceShutdown(ctx)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if kills, _, _, _ := node.snapshot(); len(kills) > 0 || time.Now().After(deadline) {
			break
		}
	}
	time.Sleep(20 * shutdownPoll) // a second kill, or the in-flight pod's, would be in by now
	cancel()
	watched, calls, _ := k.snapshot()
	if len(watched) == 0 || !strings.Contains(watched[0], "-n default get pods -l serving.knative.dev/revision --watch -o json") {
		t.Errorf("watched %q; want every revision pod in the workload namespace", watched)
	}
	if len(calls) != 0 {
		t.Errorf("kubectl calls %q; want none (a re-delete does not shorten the kubelet's stop)", calls)
	}
	kills, at, _, _ := node.snapshot()
	if strings.Join(kills, ",") != "node-1 d1 d3" {
		t.Errorf("kills %q; want the drained pod's running containers, once", kills)
	}
	for _, a := range at {
		if d := a.Sub(drainedAt); d < shutdownKill {
			t.Errorf("killed %v after queue-proxy exited; want %v (Cloud Run's SIGTERM to SIGKILL)", d, shutdownKill)
		}
	}
}

// TestInstanceShutdownNeedsTheNode: with no NodeRuntime (no node to reach)
// the instance does not watch its pods at all.
func TestInstanceShutdownNeedsTheNode(t *testing.T) {
	k := &shutdownKube{}
	s := NewServer(&Knative{Kube: k8s.NewWith(k, "k", "", "default")}, "inst", time.Second)
	s.StartInstanceShutdown(context.Background())
	time.Sleep(20 * time.Millisecond)
	if _, _, n := k.snapshot(); n != 0 {
		t.Errorf("%d watches with no NodeRuntime", n)
	}
}

// TestKillAfterDrainStopsAtItsBound: a pod whose node cannot be read is
// followed until shutdownSlack after its deletionTimestamp (the kubelet's
// own SIGKILL is due by then), not for ever, and nothing is killed blind.
func TestKillAfterDrainStopsAtItsBound(t *testing.T) {
	fastShutdown(t)
	slack := shutdownSlack
	shutdownSlack = 50 * time.Millisecond
	defer func() { shutdownSlack = slack }()
	node := &fakeNode{err: errors.New("node unreachable")}
	s := NewServer(&Knative{Kube: k8s.NewWith(&shutdownKube{}, "k", "", "default")}, "inst", time.Second).WithNodeRuntime(node.runtime())
	var p shutdownPod
	if err := json.Unmarshal([]byte(stoppingPod("stuck", "0", time.Now())), &p); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		s.killAfterDrain(context.Background(), p, currentShutdownTimes())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the pod's stop was followed past its bound")
	}
	if kills, _, reads, _ := node.snapshot(); len(kills) != 0 || reads == 0 {
		t.Errorf("%d reads, kills %q; want reads and no kill", reads, kills)
	}
}

// TestInstanceShutdownWatchRestarts: the API server ends a watch after a
// while; the instance starts it again.
func TestInstanceShutdownWatchRestarts(t *testing.T) {
	saved := shutdownRetry
	shutdownRetry = time.Millisecond
	defer func() { shutdownRetry = saved }()
	k := &shutdownKube{}
	s := NewServer(&Knative{Kube: k8s.NewWith(k, "", "", "default")}, "inst", time.Second).WithNodeRuntime((&fakeNode{}).runtime())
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

// TestFollowStopsRefusesGarbage: a stream that is not pods is an error
// (the watch is then started again), not a silent end.
func TestFollowStopsRefusesGarbage(t *testing.T) {
	s := NewServer(&Knative{Kube: k8s.NewWith(&shutdownKube{}, "", "", "default")}, "inst", time.Second)
	if err := s.followStops(context.Background(), strings.NewReader("not json"), currentShutdownTimes()); err == nil {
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

// TestInstanceShutdownBoundsItsCalls: a watch that hangs is stopped at the
// end of its round and started again, and every call to a node has a
// deadline, so no background call is unbounded.
func TestInstanceShutdownBoundsItsCalls(t *testing.T) {
	fastShutdown(t)
	savedRetry, savedRound := shutdownRetry, shutdownRound
	shutdownRetry, shutdownRound = time.Millisecond, 20*time.Millisecond
	defer func() { shutdownRetry, shutdownRound = savedRetry, savedRound }()
	node := &fakeNode{pods: map[string][]NodeContainer{
		"uid-scaled-in": {{ID: "s1", Name: "user-container", Running: true}, {ID: "s2", Name: queueProxy, FinishedAt: time.Now()}},
	}}
	k := &hangingKube{watch: stoppingPod("scaled-in", "300", time.Now())}
	s := NewServer(&Knative{Kube: k8s.NewWith(k, "", "", "default")}, "inst", time.Second).WithNodeRuntime(node.runtime())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.StartInstanceShutdown(ctx)
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		streams, _, _ := k.counts()
		kills, _, reads, _ := node.snapshot()
		if streams >= 3 && reads >= 3 && len(kills) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a hung watch was not started again, or the pod not killed: %d watches, %d reads, kills %q", streams, reads, kills)
		}
	}
	if _, _, _, n := node.snapshot(); n != 0 {
		t.Errorf("%d calls to the node ran without a deadline", n)
	}
}
