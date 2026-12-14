package run

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	runpb "cloud.google.com/go/run/apiv2/runpb"

	"github.com/cloudburrow/cloudburrow/internal/k8s"
)

// podsRunner answers `get pods -l` with each of lists in turn (the last
// one from then on), records every pod delete, and answers the service a
// DeleteService reads and deletes.
type podsRunner struct {
	mu       sync.Mutex
	lists    []string
	selector []string
	deletes  []string
}

func (p *podsRunner) Run(_ context.Context, _ string, args ...string) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	joined := strings.Join(args, " ")
	switch {
	case strings.Contains(joined, "get pods -l "):
		p.selector = append(p.selector, strings.Fields(joined[strings.Index(joined, " -l ")+4:])[0])
		out := p.lists[0]
		if len(p.lists) > 1 {
			p.lists = p.lists[1:]
		}
		return out, nil
	case strings.Contains(joined, "delete pod "):
		p.deletes = append(p.deletes, joined[strings.Index(joined, "delete pod "):])
		return "", nil
	case strings.Contains(joined, "get ksvc hello"):
		return svcJSON, nil
	}
	return "", nil
}

func pod(name, deleting string) string {
	if deleting == "" {
		return `{"metadata":{"name":"` + name + `"}}`
	}
	return `{"metadata":{"name":"` + name + `","deletionTimestamp":"2026-12-14T15:00:00Z","deletionGracePeriodSeconds":` + deleting + `}}`
}

// TestDeleteServiceShortensItsPodsShutdown: Knative gives a revision's
// pods the request timeout (300 s by default) as their termination grace;
// Cloud Run gives an instance 10 s from SIGTERM to SIGKILL. After
// DeleteService, each of the service's pods the garbage collector has
// begun deleting is deleted again with a 10 s grace, once; a pod not yet
// terminating is left to its owners (its ReplicaSet would start another),
// one already at 10 s or less is not touched again, and the watch ends
// when no pod is left (main run 49301631734's crossservice 25/36).
func TestDeleteServiceShortensItsPodsShutdown(t *testing.T) {
	saved := shutdownEvery
	shutdownEvery = time.Millisecond
	defer func() { shutdownEvery = saved }()
	p := &podsRunner{lists: []string{
		`{"items":[` + pod("hello-a", "") + `]}`,
		`{"items":[` + pod("hello-a", "300") + `,` + pod("hello-b", "5") + `]}`,
		`{"items":[` + pod("hello-a", "10") + `]}`,
		`{"items":[]}`,
	}}
	s := NewServer(&Knative{Kube: k8s.NewWith(p, "k", "", "default")}, "inst", time.Second)
	if _, err := s.DeleteService(context.Background(), &runpb.DeleteServiceRequest{Name: svcParent}); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.selector) != 4 || p.selector[0] != "serving.knative.dev/service=hello" {
		t.Errorf("pods listed with %v; want serving.knative.dev/service=hello until none is left", p.selector)
	}
	if len(p.deletes) != 1 || !strings.HasPrefix(p.deletes[0], "delete pod hello-a ") ||
		!strings.Contains(p.deletes[0], "--grace-period=10") || !strings.Contains(p.deletes[0], "--wait=false") {
		t.Errorf("pod deletes = %q; want hello-a's once, with --grace-period=10 --wait=false", p.deletes)
	}
}

// TestShortenShutdownStopsAtItsBound: pods that never go are watched for
// shutdownWatch, not for ever.
func TestShortenShutdownStopsAtItsBound(t *testing.T) {
	savedEvery, savedWatch := shutdownEvery, shutdownWatch
	shutdownEvery, shutdownWatch = time.Millisecond, 20*time.Millisecond
	defer func() { shutdownEvery, shutdownWatch = savedEvery, savedWatch }()
	p := &podsRunner{lists: []string{`{"items":[` + pod("stuck", "") + `]}`}}
	s := NewServer(&Knative{Kube: k8s.NewWith(p, "k", "", "default")}, "inst", time.Second)
	done := make(chan struct{})
	go func() {
		s.shortenShutdownNow(context.Background(), "serving.knative.dev/revision=hello-00001")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the watch did not end at its bound")
	}
	if len(p.deletes) != 0 {
		t.Errorf("a pod not yet terminating was deleted: %q", p.deletes)
	}
}

func TestTerminatingPods(t *testing.T) {
	got, err := terminatingPods(`{"items":[` + pod("a", "300") + `,` + pod("b", "") + `,` + pod("c", "10") + `,` +
		`{"metadata":{"name":"d","deletionTimestamp":"2026-12-14T15:00:00Z"}}]}`)
	if err != nil || strings.Join(got, ",") != "a,d" {
		t.Errorf("terminatingPods = %v, %v; want a,d", got, err)
	}
	if got, err := terminatingPods(`{"items":[]}`); err != nil || got != nil {
		t.Errorf("an empty list = %v, %v; want nil", got, err)
	}
	if _, err := terminatingPods(`not json`); err == nil {
		t.Error("a list that is not JSON was read")
	}
}
