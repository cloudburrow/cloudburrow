package components

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/k8s"
)

// The Installer's kubectl runs a call again that the API server or etcd
// failed transiently (#3101), and fails at once on any other error.
func TestInstallerRetriesTransientKubeErrors3101(t *testing.T) {
	was := kubeRetry
	kubeRetry = k8s.Backoff{Attempts: 3, First: time.Millisecond, Max: 2 * time.Millisecond}
	t.Cleanup(func() { kubeRetry = was })

	etcd := errors.New("kubectl: exit status 1: Error from server: etcdserver: request timed out")
	count := func(r *recordingRunner) int {
		n := 0
		for _, c := range r.calls {
			if strings.Contains(c, "configmap/config-deployment") {
				n++
			}
		}
		return n
	}

	timeouts := 1
	r := &recordingRunner{respond: func(call string) (string, error) {
		if strings.Contains(call, "configmap/config-deployment") && timeouts > 0 {
			timeouts--
			return "", etcd
		}
		return "", nil
	}}
	if err := newTestInstaller(r).ConfigureDeployment(context.Background()); err != nil {
		t.Fatalf("ConfigureDeployment after one etcd timeout: %v", err)
	}
	if n := count(r); n != 2 {
		t.Errorf("config-deployment was patched %d times, want 2", n)
	}

	r = &recordingRunner{err: etcd}
	err := newTestInstaller(r).ConfigureDeployment(context.Background())
	if !errors.Is(err, ErrInstallFailed) || !strings.Contains(err.Error(), "failed 3 times") {
		t.Fatalf("ConfigureDeployment on a lasting etcd timeout = %v", err)
	}
	if n := count(r); n != 3 {
		t.Errorf("config-deployment was patched %d times, want 3", n)
	}

	r = &recordingRunner{err: errors.New("kubectl: exit status 1: Error from server (Invalid): configmaps \"config-deployment\" is invalid")}
	if err := newTestInstaller(r).ConfigureDeployment(context.Background()); err == nil {
		t.Fatal("ConfigureDeployment on Invalid = nil")
	}
	if n := count(r); n != 1 {
		t.Errorf("an Invalid patch ran %d times, want 1", n)
	}
}
