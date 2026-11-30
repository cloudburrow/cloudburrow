package run

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/k8s"
	"github.com/cloudburrow/cloudburrow/internal/lro"
)

// Knative's message for a tag it could not resolve, as compat part run
// 19/20 of main run 46411429005 saw it when ghcr.io did not answer
// Knative's HEAD within its digest-resolution-timeout.
const (
	resolveTimeout = `Revision "s-00001" failed with message: Unable to fetch image "ghcr.io/knative/helloworld-go:latest": ` +
		`failed to resolve image to digest: Head "https://ghcr.io/v2/knative/helloworld-go/manifests/latest": context deadline exceeded.`
	resolveMissing = `Revision "s-00001" failed with message: Unable to fetch image "ghcr.io/knative/helloworld-go:cloudburrow-no-such-tag": ` +
		`failed to resolve image to digest: GET https://ghcr.io/v2/knative/helloworld-go/manifests/cloudburrow-no-such-tag: ` +
		`MANIFEST_UNKNOWN: manifest unknown.`
)

func TestTransientImageFetch(t *testing.T) {
	for msg, want := range map[string]bool{
		resolveTimeout: true,
		`Unable to fetch image "x:1": failed to resolve image to digest: GET https://r/v2/x/manifests/1: unexpected status code 503 Service Unavailable`: true,
		`Unable to fetch image "x:1": failed to resolve image to digest: GET https://r/v2/token: TOOMANYREQUESTS: retry later`:                           true,
		`Unable to fetch image "x:1": failed to resolve image to digest: Get "https://r/v2/": dial tcp: i/o timeout`:                                     true,
		resolveMissing: false,
		`Unable to fetch image "x:1": failed to resolve image to digest: GET https://r/v2/x/manifests/1: UNAUTHORIZED: authentication required`: false,
		`Unable to fetch image "x:1": failed to resolve image to digest: Get "https://nohost/v2/": dial tcp: lookup nohost: no such host`:       false,
		// A container's own failure is never a registry's.
		`Revision "s-00001" failed with message: Container failed with: context deadline exceeded.`: false,
		"": false,
	} {
		if got := transientImageFetch(msg); got != want {
			t.Errorf("transientImageFetch(%q) = %v, want %v", msg, got, want)
		}
	}
}

// scriptedKsvc answers kubectl get with the next Knative Service of a
// script, repeating its last; every other command succeeds.
type scriptedKsvc struct {
	mu     sync.Mutex
	script []string
	gets   int
}

func (f *scriptedKsvc) Run(_ context.Context, _ string, args ...string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range args {
		if a == "get" {
			i := min(f.gets, len(f.script)-1)
			f.gets++
			return f.script[i], nil
		}
	}
	return "", nil
}

func failedKsvc(message string) string {
	esc := strings.ReplaceAll(message, `"`, `\"`)
	return `{"metadata":{"name":"s","generation":1},"status":{"observedGeneration":1,"conditions":[` +
		`{"type":"ConfigurationsReady","status":"False","reason":"RevisionFailed","message":"` + esc + `"},` +
		`{"type":"Ready","status":"False","reason":"RevisionMissing","message":"Configuration \"s\" does not have any ready Revision."}]}}`
}

func awaitOp(t *testing.T, script []string, timeout time.Duration) lro.Operation {
	t.Helper()
	f := &scriptedKsvc{script: script}
	s := NewServer(&Knative{Kube: k8s.NewWith(f, "k", "", "default")}, "inst", timeout)
	op := s.ops.Create("projects/p/locations/us-central1", "s")
	s.awaitReady(context.Background(), op.Name, "s", "projects/p/locations/us-central1", 0)
	got, err := s.ops.Get(op.Name)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// A registry that did not answer Knative's digest resolution in time fails
// no deployment while Knative retries it: the revision that then resolves
// deploys (main run 46411429005).
func TestAwaitReadyWaitsOutATransientRegistryError(t *testing.T) {
	ready := `{"metadata":{"name":"s","generation":1},"status":{"observedGeneration":1,` +
		`"latestReadyRevisionName":"s-00001","latestCreatedRevisionName":"s-00001","conditions":[{"type":"Ready","status":"True"}]}}`
	op := awaitOp(t, []string{failedKsvc(resolveTimeout), failedKsvc(resolveTimeout), ready}, 30*time.Second)
	if op.Error != nil || op.State != lro.StateSucceeded {
		t.Fatalf("operation = %v, %v; want the deployment to succeed once the tag resolves", op.State, op.Error)
	}
}

// One still failing at the bound fails with the registry's own error, not
// a bare "did not become ready".
func TestAwaitReadyReportsAPersistentRegistryError(t *testing.T) {
	op := awaitOp(t, []string{failedKsvc(resolveTimeout)}, 1500*time.Millisecond)
	if op.Error == nil || !strings.Contains(op.Error.Error(), "context deadline exceeded") {
		t.Fatalf("operation error = %v, want the registry's timeout", op.Error)
	}
}

// A tag the registry says does not exist fails at once, as Cloud Run's
// deployment of a missing image does.
func TestAwaitReadyFailsAMissingImageAtOnce(t *testing.T) {
	start := time.Now()
	op := awaitOp(t, []string{failedKsvc(resolveMissing)}, time.Minute)
	if op.Error == nil || !strings.Contains(op.Error.Error(), "MANIFEST_UNKNOWN") {
		t.Fatalf("operation error = %v, want the missing manifest", op.Error)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("a missing image took %s to fail", d)
	}
}
