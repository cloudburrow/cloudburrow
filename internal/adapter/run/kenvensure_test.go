package run

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/k8s"
)

// kEnvCluster answers kEnvEnsure's dry runs: the policy sets K_SERVICE only
// once inForce dry runs after the first apply have gone by, as an API server
// takes in a new policy and ConfigMap a moment after they are applied.
type kEnvCluster struct {
	mu       sync.Mutex
	inForce  int
	applied  int
	dryRuns  int
	sinceApp int
	noDryRun bool
}

func (c *kEnvCluster) Run(_ context.Context, stdin string, args ...string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	args = args[4:] // --kubeconfig k -n ns
	switch args[0] {
	case "apply":
		c.applied++
		return "", nil
	case "create":
		if c.noDryRun || args[1] != "--dry-run=server" || !strings.Contains(stdin, "serving.knative.dev/revision: svc-x-00001") {
			return "", errors.New("Error from server (Forbidden)")
		}
		c.dryRuns++
		if c.applied > 0 {
			c.sinceApp++
		}
		if c.applied > 0 && c.sinceApp > c.inForce {
			return `{"spec":{"containers":[{"env":[{"name":"K_SERVICE","value":"x"},{"name":"K_REVISION","value":"x-00001-abc"}]}]}}`, nil
		}
		return `{"spec":{"containers":[{"env":[{"name":"K_REVISION","value":"probe"}]}]}}`, nil
	}
	return "", errors.New("unexpected " + strings.Join(args, " "))
}

func TestKEnvEnsureWaitsForThePolicy(t *testing.T) {
	c := &kEnvCluster{inForce: 3}
	kn := &Knative{Kube: k8s.NewWith(c, "k", "", "default")}
	if err := kn.kEnvEnsure(context.Background(), "kenv-docs", "svc-x", "default", "x"); err != nil {
		t.Fatal(err)
	}
	if c.applied != 1 || c.sinceApp != 4 {
		t.Errorf("applied %d times, %d dry runs after; want the policy applied once and dry runs until it is in force (4)", c.applied, c.sinceApp)
	}
}

func TestKEnvEnsureInForceAlready(t *testing.T) {
	c := &kEnvCluster{applied: 1, sinceApp: 1}
	kn := &Knative{Kube: k8s.NewWith(c, "k", "", "default")}
	if err := kn.kEnvEnsure(context.Background(), "kenv-docs", "svc-x", "default", "x"); err != nil {
		t.Fatal(err)
	}
	if c.applied != 1 || c.dryRuns != 1 {
		t.Errorf("applied %d times after %d dry runs; want nothing applied when the first dry run shows the names", c.applied-1, c.dryRuns)
	}
}

func TestKEnvEnsureWithoutDryRun(t *testing.T) {
	c := &kEnvCluster{noDryRun: true}
	kn := &Knative{Kube: k8s.NewWith(c, "k", "", "default")}
	if err := kn.kEnvEnsure(context.Background(), "kenv-docs", "svc-x", "default", "x"); err != nil {
		t.Fatal(err)
	}
	if c.applied != 0 {
		t.Errorf("applied %d times; want the policy left to the service's apply when the cluster cannot dry-run", c.applied)
	}
}

func TestKEnvProbeSet(t *testing.T) {
	for pod, want := range map[string]bool{
		`{"spec":{"containers":[{"env":[{"name":"K_SERVICE","value":"x"}]}]}}`:      true,
		`{"spec":{"containers":[{"env":[{"name":"K_SERVICE","value":"svc-x"}]}]}}`:  false,
		`{"spec":{"containers":[{"env":[{"name":"K_REVISION","value":"probe"}]}]}}`: false,
		`not json`: false,
	} {
		if got := kEnvProbeSet(pod, "x"); got != want {
			t.Errorf("kEnvProbeSet(%s) = %v, want %v", pod, got, want)
		}
	}
}
