package cluster

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/k8s"
)

// etcdTimeout3101 is what kubectl printed on main run 50040287564
// (localai 10/10): up's restart of CoreDNS for the metadata server failed
// on it, and the whole instance with it (#3101).
const etcdTimeout3101 = "kubectl: exit status 1: Error from server: etcdserver: request timed out"

// flakyKube answers the kubectl calls that contain match with fail(n), n
// the number of such calls so far, and every other call from c.
type flakyKube struct {
	c     *coreDNSCluster
	match string
	fail  func(n int) error
	mu    sync.Mutex
	n     int
}

func (f *flakyKube) Run(ctx context.Context, name string, args ...string) (string, error) {
	if strings.Contains(strings.Join(args, " "), f.match) {
		f.mu.Lock()
		f.n++
		n := f.n
		f.mu.Unlock()
		if err := f.fail(n); err != nil {
			return "", err
		}
	}
	return f.c.Run(ctx, name, args...)
}

func (f *flakyKube) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.n
}

// shortKubeRetry shortens kubeRetry for one (not parallel) test.
func shortKubeRetry(t *testing.T) {
	t.Helper()
	was := kubeRetry
	kubeRetry = k8s.Backoff{Attempts: 4, First: time.Millisecond, Max: 2 * time.Millisecond}
	t.Cleanup(func() { kubeRetry = was })
}

// TestSetGoogleDNSRidesOutAnEtcdTimeout3101: CoreDNS's restart answered
// "etcdserver: request timed out" once; it runs again, CoreDNS restarts
// once and its pods run the new Corefile.
func TestSetGoogleDNSRidesOutAnEtcdTimeout3101(t *testing.T) {
	shortKubeRetry(t)
	c := newCoreDNSCluster(kindCorefile136)
	f := &flakyKube{c: c, match: "patch deployment coredns", fail: func(n int) error {
		if n == 1 {
			return errors.New(etcdTimeout3101)
		}
		return nil
	}}
	changed, err := SetGoogleDNS(context.Background(), f, filepath.Join(t.TempDir(), "kubeconfig"), relayTarget2689)
	if err != nil || !changed {
		t.Fatalf("SetGoogleDNS after one etcd timeout = %v, %v; want changed, nil", changed, err)
	}
	if f.calls() != 2 {
		t.Errorf("the restart ran %d times, want 2", f.calls())
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.restarts != 1 || c.pods != c.corefile {
		t.Errorf("%d restarts, pods on the new Corefile: %v; want 1, true", c.restarts, c.pods == c.corefile)
	}
}

// Every one of changeCoreDNS's calls rides out a transient failure: the
// read, the write and the rollout wait as well as the restart.
func TestChangeCoreDNSRetriesEachCall3101(t *testing.T) {
	shortKubeRetry(t)
	for _, match := range []string{"get configmap coredns", "patch configmap coredns", "rollout status deployment coredns"} {
		c := newCoreDNSCluster(kindCorefile136)
		f := &flakyKube{c: c, match: match, fail: func(n int) error {
			if n == 1 {
				return errors.New("kubectl: exit status 1: Error from server (ServiceUnavailable): the server is currently unable to handle the request")
			}
			return nil
		}}
		if _, err := SetGoogleDNS(context.Background(), f, filepath.Join(t.TempDir(), "kubeconfig"), relayTarget2689); err != nil {
			t.Errorf("%s failed once: SetGoogleDNS = %v", match, err)
		}
	}
}

// A real failure still fails at once, and a transient one that lasts
// fails once the retries are spent.
func TestSetGoogleDNSFailsOnARealOrLastingError3101(t *testing.T) {
	shortKubeRetry(t)
	notFound := errors.New(`kubectl: exit status 1: Error from server (NotFound): deployments.apps "coredns" not found`)
	c := newCoreDNSCluster(kindCorefile136)
	f := &flakyKube{c: c, match: "patch deployment coredns", fail: func(int) error { return notFound }}
	_, err := SetGoogleDNS(context.Background(), f, filepath.Join(t.TempDir(), "kubeconfig"), relayTarget2689)
	if !errors.Is(err, notFound) || !strings.Contains(err.Error(), "restart CoreDNS") {
		t.Fatalf("SetGoogleDNS on NotFound = %v", err)
	}
	if f.calls() != 1 {
		t.Errorf("a NotFound restart ran %d times, want 1", f.calls())
	}

	c = newCoreDNSCluster(kindCorefile136)
	f = &flakyKube{c: c, match: "patch deployment coredns", fail: func(int) error { return errors.New(etcdTimeout3101) }}
	_, err = SetGoogleDNS(context.Background(), f, filepath.Join(t.TempDir(), "kubeconfig"), relayTarget2689)
	if err == nil || !strings.Contains(err.Error(), "etcdserver: request timed out") || !strings.Contains(err.Error(), "failed 4 times") {
		t.Fatalf("SetGoogleDNS on a lasting etcd timeout = %v", err)
	}
	if f.calls() != 4 {
		t.Errorf("the restart ran %d times, want 4", f.calls())
	}
}

// up's stamp write (Reconcile) rides out a transient failure too.
func TestReconcileRidesOutAnEtcdTimeout3101(t *testing.T) {
	shortKubeRetry(t)
	n := 0
	r := &funcRunner{fn: func(cmd string) (string, error) {
		if strings.Contains(cmd, "kubectl") && strings.Contains(cmd, " get configmap") {
			n++
			if n == 1 {
				return "", errors.New(etcdTimeout3101)
			}
		}
		return "", nil
	}}
	c := newTestCluster(t, r, "cloudburrow-dev")
	if _, _, err := c.Reconcile(context.Background(), true); err != nil {
		t.Fatalf("Reconcile after one etcd timeout = %v", err)
	}
	if n != 2 {
		t.Errorf("the stamp read ran %d times, want 2", n)
	}
}
