package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/gkelb"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// blockingSink fails every write of component's Events, retryably, until
// opened.
type blockingSink struct {
	fakeServiceWatcher
	mu        sync.Mutex
	component string
	open      bool
	tries     int
}

func (f *blockingSink) CreateServiceEvent(ctx context.Context, kind string, e cluster.ServiceEvent) error {
	f.mu.Lock()
	fail := e.Component == f.component && !f.open
	if e.Component == f.component {
		f.tries++
	}
	f.mu.Unlock()
	if fail {
		return errors.New("kubectl: The connection to the server 127.0.0.1:6443 was refused - did you specify the right host or port?")
	}
	return f.fakeServiceWatcher.CreateServiceEvent(ctx, kind, e)
}

// Each recorder has its own Event write queue (#2511), as each of
// client-go's broadcasters writes on its own goroutine: while the
// service controller's recorder retries a write, its later Events wait
// behind it, in order, and ingress-gce's recorder writes at once.
func TestGKEServiceRecorderQueues2511(t *testing.T) {
	l := newGKEServiceLBs(nil, nil, "")
	l.eventRetrySleep = 5 * time.Millisecond
	f := &blockingSink{component: gkeServiceController}
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	k := svc2492(rbsSvc2492("10", ``, true))
	ctx := context.Background()
	done := make(chan struct{})
	go func() {
		l.emitAt(ctx, f, nn, k, gkeEvent{"Normal", "EnsuringLoadBalancer", "Ensuring load balancer", gkeServiceController}, t2496)
		l.emitAt(ctx, f, nn, k, gkeEvent{"Normal", "EnsuredLoadBalancer", "Ensured load balancer", gkeServiceController}, t2496.Add(time.Second))
		l.emitAt(ctx, f, nn, k, gkeEvent{"Normal", "ADD", "default/web", gkeLBController}, t2496.Add(2*time.Second))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("a recorder retrying a write held back its caller")
	}
	if got := f.recorded(); len(got) != 1 || got[0].Reason != "ADD" {
		t.Fatalf("while the service controller's recorder retries: %+v, want ingress-gce's ADD alone", got)
	}
	time.Sleep(30 * time.Millisecond)
	f.mu.Lock()
	tries := f.tries
	f.open = true
	f.mu.Unlock()
	if tries < 2 {
		t.Errorf("%d tries of the failing write, want its retries", tries)
	}
	l.waitEvents()
	got := f.recorded()
	var reasons []string
	for _, e := range got {
		reasons = append(reasons, e.Reason)
	}
	if len(got) != 3 || got[1].Reason != "EnsuringLoadBalancer" || got[2].Reason != "EnsuredLoadBalancer" {
		t.Errorf("Events %v, want ADD, then the service controller's in order", reasons)
	}
}

// The service controller's informer enqueues a Service on needsUpdate or
// needsCleanup (#2511): an update during its retry's backoff syncs it at
// once, and a resync does not.
func TestGKEServiceControllerUpdateDuringBackoff2511(t *testing.T) {
	c := gkelb.Cluster{Project: "p", Region: "us-central1"}
	old := svc2492(rbsSvc2492("10", ``, false))
	same := old
	ip := old
	ip.Spec.LoadBalancerIP = "203.0.113.9"
	ann := old
	ann.Metadata.Annotations = map[string]string{"cloud.google.com/l4-rbs": "enabled", "x": "y"}
	for _, tc := range []struct {
		name string
		cur  k8sService
		want bool
	}{{"resync", same, false}, {"loadBalancerIP", ip, true}, {"annotation", ann, true}} {
		if got := handle(c, &old, tc.cur).svc; got != tc.want {
			t.Errorf("%s: enqueued %v, want %v", tc.name, got, tc.want)
		}
	}
	l := newGKEServiceLBs(nil, nil, "")
	f := &fakeServiceWatcher{}
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	ctx := context.Background()
	boom := errors.New("boom")
	l.failedSync(ctx, f, nn, old, gkelb.ModeNetLBTargetPool, boom, t2496)
	// Updated 1 s into the 5 s backoff: the next pass syncs it at once.
	l.deliver(ctx, f, nn, ip, handle(c, &old, ip))
	l.failedSync(ctx, f, nn, ip, gkelb.ModeNetLBTargetPool, boom, t2496.Add(2*time.Second))
	// The service controller's Events (the update's own handler Events
	// aside).
	svcEvents := func() []cluster.ServiceEvent {
		var out []cluster.ServiceEvent
		for _, e := range f.recorded() {
			if e.Component == gkeServiceController {
				out = append(out, e)
			}
		}
		return out
	}
	got := svcEvents()
	if len(got) != 2 || got[1].Count != 2 || !got[1].Last.Equal(t2496.Add(2*time.Second)) {
		t.Fatalf("Events %+v, want the update's sync counted at +2 s", got)
	}
	// A resync during the backoff does not.
	l.deliver(ctx, f, nn, ip, handle(c, &ip, ip))
	l.failedSync(ctx, f, nn, ip, gkelb.ModeNetLBTargetPool, boom, t2496.Add(3*time.Second))
	if got := svcEvents(); len(got) != 2 {
		t.Fatalf("%d Events after a resync, want 2", len(got))
	}
}

// QuotaExceeded and the sync's warning are two Events with names of
// their own (#2511): the API server refused the second as AlreadyExists
// when both carried one time.
func TestGKEServiceQuotaExceededEventNames2511(t *testing.T) {
	l := newGKEServiceLBs(nil, nil, "")
	f := &fakeServiceWatcher{}
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	k := svc2492(rbsSvc2492("10", ``, true))
	quota := quotaErr2511{403, "QUOTA_EXCEEDED - Quota 'INTERNAL_FORWARDING_RULES_PER_NETWORK' exceeded.  Limit: 1.0 globally."}
	l.failedSync(context.Background(), f, nn, k, gkelb.ModeILBSubsetting, quota, t2496)
	got := f.recorded()
	if len(got) != 2 || got[0].Reason != "QuotaExceeded" || got[1].Reason != "SyncLoadBalancerFailed" || got[0].Event == got[1].Event {
		t.Fatalf("Events %+v, want QuotaExceeded then the warning, named apart", got)
	}
}

type quotaErr2511 struct {
	code int
	msg  string
}

func (e quotaErr2511) Error() string         { return e.msg }
func (e quotaErr2511) Status() (int, string) { return e.code, e.msg }
