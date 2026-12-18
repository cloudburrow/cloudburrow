package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/k8s"
)

// kindEtcdTimeout3149 is what `kind create cluster` printed (to stderr) on
// main run 50205610421, official SDK compatibility (scale 1/9): etcd in the
// fresh control plane timed out one request of kindnet's manifest (#3149).
const kindEtcdTimeout3149 = ` ✗ Installing CNI 🔌
ERROR: failed to create cluster: failed to apply overlay network: command "docker exec --privileged -i cloudburrow-ci-control-plane kubectl create --kubeconfig=/etc/kubernetes/admin.conf -f -" failed with error: exit status 1
Command Output: clusterrolebinding.rbac.authorization.k8s.io/kindnet created
serviceaccount/kindnet created
daemonset.apps/kindnet created
Error from server: error when creating "STDIN": etcdserver: request timed out`

// kindPortInUse is a create that fails for good: another process holds
// the API server's host port.
const kindPortInUse = ` ✗ Starting control-plane 🕹️
ERROR: failed to create cluster: command "docker run --name cloudburrow-ci-control-plane ..." failed with error: exit status 125
Command Output: docker: Error response from daemon: driver failed programming external connectivity on endpoint cloudburrow-ci-control-plane: Bind for 127.0.0.1:6443 failed: port is already allocated.`

// kindExitError is the error execRunner returns for a `kind create
// cluster` that printed stderr and exited 1.
func kindExitError(stderr string) error {
	return fmt.Errorf("kind create cluster --name cloudburrow-ci: %w: %s", errors.New("exit status 1"), stderr)
}

// createKind is kind and Docker for Ensure: `kind create cluster` answers
// with fail(n), n its runs so far, and leaves a (partial) cluster behind
// either way; `kind delete cluster` removes it.
type createKind struct {
	name string
	fail func(n int) error

	mu      sync.Mutex
	exists  bool
	creates int
	calls   []string
}

func (k *createKind) Run(_ context.Context, name string, args ...string) (string, error) {
	cmd := name + " " + strings.Join(args, " ")
	k.mu.Lock()
	defer k.mu.Unlock()
	k.calls = append(k.calls, cmd)
	switch {
	case strings.HasPrefix(cmd, "kind get clusters"):
		if k.exists {
			return k.name + "\n", nil
		}
		return "", nil
	case strings.HasPrefix(cmd, "kind create cluster"):
		k.creates++
		k.exists = true
		return "", k.fail(k.creates)
	case strings.HasPrefix(cmd, "kind delete cluster"):
		if !k.exists {
			return "", errors.New("kind delete cluster: no such cluster")
		}
		k.exists = false
		return "", nil
	}
	return "", nil
}

// sequence is the kind and docker calls of the create, the delete and
// the existence checks, in order.
func (k *createKind) sequence() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	var s []string
	for _, c := range k.calls {
		for _, p := range []string{"kind create cluster", "kind delete cluster", "kind get clusters"} {
			if strings.HasPrefix(c, p) {
				s = append(s, p)
			}
		}
	}
	return s
}

// newCreateCluster is a Cluster on k whose create retry waits wait and
// whose notes go to the returned buffer.
func newCreateCluster(t *testing.T, k *createKind, wait time.Duration) (*Cluster, *syncBuffer) {
	t.Helper()
	c := newTestCluster(t, k, k.name)
	c.createRetry = k8s.Backoff{Attempts: 3, First: wait, Max: 2 * wait}
	log := &syncBuffer{}
	c.log = log
	return c, log
}

// cancelOnWrite is a writer that cancels on its first write.
type cancelOnWrite context.CancelFunc

func (c cancelOnWrite) Write(p []byte) (int, error) {
	c()
	return len(p), nil
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// The text kind printed reaches the matcher: execRunner puts a failed
// command's stderr into its error, and that error is transient.
func TestKindStderrReachesTheMatcher3149(t *testing.T) {
	t.Parallel()
	// kind's output comes from a file, so it is not in the command line
	// execRunner also puts in its error.
	f := filepath.Join(t.TempDir(), "kind-stderr")
	if err := os.WriteFile(f, []byte(kindEtcdTimeout3149+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := execRunner{}.Run(context.Background(), "sh", "-c", `cat "$1" >&2; exit 1`, "sh", f)
	if err == nil {
		t.Fatal("sh exit 1 = nil error")
	}
	if !strings.Contains(err.Error(), "etcdserver: request timed out") {
		t.Fatalf("execRunner's error lost kind's stderr: %v", err)
	}
	if got := transientLine(err.Error()); got != `Error from server: error when creating "STDIN": etcdserver: request timed out` {
		t.Errorf("transientLine = %q", got)
	}
	if transientLine(kindExitError(kindPortInUse).Error()) != "" {
		t.Error("a port in use was taken for a transient failure")
	}
}

// An etcd timeout during kind's CNI step: the partial cluster is deleted,
// kind creates the cluster again and Ensure reports it created.
func TestEnsureRetriesKindCreateOnEtcdTimeout3149(t *testing.T) {
	t.Parallel()
	k := &createKind{name: "cloudburrow-ci", fail: func(n int) error {
		if n == 1 {
			return kindExitError(kindEtcdTimeout3149)
		}
		return nil
	}}
	c, log := newCreateCluster(t, k, time.Millisecond)

	created, err := c.Ensure(context.Background(), "")
	if err != nil || !created {
		t.Fatalf("Ensure() = %v, %v; want true, nil", created, err)
	}
	want := []string{
		"kind get clusters", // Status
		"kind create cluster",
		"kind get clusters", // the partial cluster is there
		"kind delete cluster",
		"kind create cluster",
	}
	if got := k.sequence(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("calls = %q\nwant    %q", got, want)
	}
	if !k.exists {
		t.Error("no cluster after the retried create")
	}
	note := log.String()
	for _, w := range []string{"cloudburrow-ci", "etcdserver: request timed out", "attempt 2 of 3", "deleted the partial cluster"} {
		if !strings.Contains(note, w) {
			t.Errorf("retry note %q lacks %q", note, w)
		}
	}
}

// etcd times out on every run: three runs, each partial cluster deleted,
// and kind's failure reported.
func TestEnsureGivesUpAfterThreeTransientCreates3149(t *testing.T) {
	t.Parallel()
	last := kindExitError(kindEtcdTimeout3149)
	k := &createKind{name: "cloudburrow-ci", fail: func(n int) error {
		if n == 3 {
			return last
		}
		return kindExitError(kindEtcdTimeout3149)
	}}
	c, log := newCreateCluster(t, k, time.Millisecond)

	created, err := c.Ensure(context.Background(), "")
	if err == nil || created {
		t.Fatalf("Ensure() = %v, %v; want false and an error", created, err)
	}
	if !errors.Is(err, last) {
		t.Errorf("Ensure() = %v, want wrapping kind's failure %v", err, last)
	}
	if k.creates != 3 {
		t.Errorf("kind create ran %d times, want 3", k.creates)
	}
	if n := strings.Count(strings.Join(k.sequence(), ","), "kind delete cluster"); n != 3 {
		t.Errorf("partial cluster deleted %d times, want 3 (after each failed create)", n)
	}
	if k.exists {
		t.Error("a partial cluster was left behind")
	}
	for _, w := range []string{"create cluster cloudburrow-ci", "etcdserver: request timed out", "failed 3 times"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error %q lacks %q", err, w)
		}
	}
	if strings.Count(log.String(), "creating it again") != 2 {
		t.Errorf("want 2 retry notes, got %q", log.String())
	}
}

// A failure that is not transient fails at once, as before #3149.
func TestEnsureDoesNotRetryAPermanentCreateFailure3149(t *testing.T) {
	t.Parallel()
	permanent := kindExitError(kindPortInUse)
	k := &createKind{name: "cloudburrow-ci", fail: func(int) error { return permanent }}
	c, log := newCreateCluster(t, k, time.Millisecond)

	_, err := c.Ensure(context.Background(), "")
	if !errors.Is(err, permanent) {
		t.Fatalf("Ensure() = %v, want wrapping %v", err, permanent)
	}
	if k.creates != 1 {
		t.Errorf("kind create ran %d times, want 1", k.creates)
	}
	if k.exists {
		t.Error("the partial cluster was not deleted")
	}
	if strings.Contains(err.Error(), "failed") && strings.Contains(err.Error(), "times") {
		t.Errorf("a single run reported as several: %v", err)
	}
	if log.String() != "" {
		t.Errorf("retry note for a permanent failure: %q", log.String())
	}
}

// up is interrupted while Ensure waits to create again: it stops waiting,
// does not create again, and has deleted the partial cluster.
func TestEnsureStopsRetryingWhenCancelled3149(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	k := &createKind{name: "cloudburrow-ci", fail: func(int) error { return kindExitError(kindEtcdTimeout3149) }}
	c, _ := newCreateCluster(t, k, time.Hour)
	// Cancel as the retry note is written, just before the wait (an hour,
	// which the test would never sit out).
	c.log = cancelOnWrite(cancel)

	done := make(chan error, 1)
	go func() { _, err := c.Ensure(ctx, ""); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("Ensure() = %v, want context.Canceled", err)
		}
		if !strings.Contains(err.Error(), "etcdserver: request timed out") {
			t.Errorf("Ensure() = %v, want kind's failure in it", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Ensure() kept waiting after ctx was cancelled")
	}
	if k.creates != 1 {
		t.Errorf("kind create ran %d times, want 1", k.creates)
	}
	if k.exists {
		t.Error("the partial cluster was left behind")
	}
}
