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

// statusErr2503 is a Compute Engine API error with its HTTP status.
type statusErr2503 struct {
	code         int
	reason, text string
}

func (e *statusErr2503) Error() string         { return e.text }
func (e *statusErr2503) Status() (int, string) { return e.code, e.reason }

// A Compute Engine error ingress-gce counts as the user's (#2503) is not
// retried: an address in use records its warning once, and again only
// when the Service is enqueued; a server error is retried.
func TestGKEServiceAPIUserErrorNotRetried2503(t *testing.T) {
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	ctx := context.Background()
	for _, c := range []struct {
		name string
		err  error
		want int
	}{
		{"address in use", &gkelb.IPConfigurationError{IP: "34.1.2.3", Reason: "Specified IP address is in-use and would result in a conflict."}, 1},
		{"IP space exhausted", &statusErr2503{400, "ipSpaceExhausted", "IP_SPACE_EXHAUSTED_WITH_DETAILS - IP space of 'x' is exhausted."}, 1},
		{"constraint", &statusErr2503{412, "conditionNotMet", "Constraint constraints/compute.restrictLoadBalancerCreationForTypes violated for projects/p"}, 1},
		{"server error", &statusErr2503{503, "backendError", "backend unavailable"}, 10},
	} {
		l := newGKEServiceLBs(nil, nil, "")
		f := &fakeServiceWatcher{}
		k := svc2492(rbsSvc2492("10", ``, true))
		l.deliver(ctx, f, nn, k, handled{netLB: true})
		l.failedSync(ctx, f, nn, k, gkelb.ModeNetLBRBS, c.err, t2496)
		l.failedSync(ctx, f, nn, k, gkelb.ModeNetLBRBS, c.err, t2496.Add(3*time.Second))
		got := f.recorded()
		if len(got) != c.want {
			t.Errorf("%s: %d Events, want %d", c.name, len(got), c.want)
			continue
		}
		if e := got[0]; e.Reason != "SyncExternalLoadBalancerFailed" || e.Type != "Warning" ||
			e.Message != "Error ensuring Resource for L4 External LoadBalancer, err: "+c.err.Error() {
			t.Errorf("%s: %+v", c.name, e)
		}
		if c.want == 1 {
			l.deliver(ctx, f, nn, k, handled{netLB: true})
			l.failedSync(ctx, f, nn, k, gkelb.ModeNetLBRBS, c.err, t2496.Add(time.Minute))
			if got := f.recorded(); len(got) != 2 || got[1].Count != 2 {
				t.Errorf("%s: %+v, want the enqueue's sync counted", c.name, got)
			}
		}
	}
}

// The internal controller records QuotaExceeded before its warning when
// the forwarding rule quota is exceeded (pkg/l4/resources/l4.go), and the
// error is the user's.
func TestGKEServiceQuotaExceededEvent2503(t *testing.T) {
	l := newGKEServiceLBs(nil, nil, "")
	f := &fakeServiceWatcher{}
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	k := svc2492(ilbSvc2442("ilb", "u1", "10", "", ""))
	ctx := context.Background()
	quota := &statusErr2503{403, "quotaExceeded", "QUOTA_EXCEEDED - Quota 'INTERNAL_FORWARDING_RULES_PER_NETWORK' exceeded.  Limit: 500.0 globally."}
	l.deliver(ctx, f, nn, k, handled{ilb: true})
	l.failedSync(ctx, f, nn, k, gkelb.ModeILBSubsetting, quota, t2496)
	l.failedSync(ctx, f, nn, k, gkelb.ModeILBSubsetting, quota, t2496.Add(3*time.Second))
	got := f.recorded()
	if len(got) != 2 || got[0].Reason != "QuotaExceeded" || got[0].Type != "Warning" ||
		got[0].Message != "Quota 'INTERNAL_FORWARDING_RULES_PER_NETWORK' exceeded. Request a quota increase for the load balancer to be provisioned." ||
		got[1].Reason != "SyncLoadBalancerFailed" || got[1].Message != "Error syncing load balancer: "+quota.Error() {
		t.Fatalf("events %+v", got)
	}
}

// Kubernetes' service controller retries a legacy load balancer's failed
// sync on its queue's backoff, 5 s doubled up to 300 s, with no user
// errors, and records SyncLoadBalancerFailed on each (#2504).
func TestGKEServiceLegacyFailedSyncRetries2504(t *testing.T) {
	l := newGKEServiceLBs(nil, nil, "")
	f := &fakeServiceWatcher{}
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	k := svc2492(rbsSvc2492("10", ``, false))
	ctx := context.Background()
	// Even an error ingress-gce counts as the user's.
	boom := &gkelb.IPConfigurationError{IP: "34.1.2.3", Reason: "in use"}
	l.failedSync(ctx, f, nn, k, gkelb.ModeNetLBTargetPool, boom, t2496)
	l.failedSync(ctx, f, nn, k, gkelb.ModeNetLBTargetPool, boom, t2496.Add(3*time.Second))
	if got := f.recorded(); len(got) != 1 {
		t.Fatalf("%d Events by 3 s, want 1 (the first retry is at 5 s)", len(got))
	}
	// By 1000 s: retries at 5, 15, 35, 75, 155, 315, 615 and 915 s.
	l.failedSync(ctx, f, nn, k, gkelb.ModeNetLBTargetPool, boom, t2496.Add(1000*time.Second))
	got := f.recorded()
	wantAt := []time.Duration{0, 5, 15, 35, 75, 155, 315, 615, 915}
	if len(got) != len(wantAt) {
		t.Fatalf("%d Events, want %d", len(got), len(wantAt))
	}
	for i, e := range got {
		if e.Reason != "SyncLoadBalancerFailed" || e.Component != gkeServiceController || e.Count != i+1 ||
			!e.Last.Equal(t2496.Add(wantAt[i]*time.Second)) ||
			e.Message != "Error syncing load balancer: failed to ensure load balancer: "+boom.Error() {
			t.Fatalf("event %d %+v, want count %d at +%d s", i, e, i+1, wantAt[i])
		}
	}
	// Success: EnsuredLoadBalancer, and the queue forgets the Service.
	l.ensured(ctx, f, nn, k, gkelb.ModeNetLBTargetPool)
	l.mu.Lock()
	left := len(l.retries)
	l.mu.Unlock()
	if got := f.recorded(); left != 0 || got[len(got)-1].Reason != "EnsuredLoadBalancer" {
		t.Fatalf("%d retries kept, last Event %+v", left, got[len(got)-1])
	}
}

// failingSink fails its first n writes with err.
type failingSink struct {
	fakeServiceWatcher
	mu    sync.Mutex
	n     int
	err   error
	tries int
}

func (f *failingSink) CreateServiceEvent(ctx context.Context, kind string, e cluster.ServiceEvent) error {
	f.mu.Lock()
	f.tries++
	fail := f.tries <= f.n
	f.mu.Unlock()
	if fail {
		return f.err
	}
	return f.fakeServiceWatcher.CreateServiceEvent(ctx, kind, e)
}

// client-go's recordToSink tries a failed Event write 12 times in all
// unless the server refused it (#2504).
func TestGKEServiceEventWriteRetries2504(t *testing.T) {
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	k := svc2492(rbsSvc2492("10", ``, true))
	unreachable := errors.New("kubectl: The connection to the server 127.0.0.1:6443 was refused - did you specify the right host or port?")
	refused := errors.New(`kubectl: Error from server (Invalid): Event "x" is invalid`)
	for _, c := range []struct {
		name         string
		n            int
		err          error
		tries, wrote int
	}{
		{"recovers", 3, unreachable, 4, 1},
		{"gives up after 12 tries", 100, unreachable, 12, 0},
		{"server refusal", 100, refused, 1, 0},
	} {
		l := newGKEServiceLBs(nil, nil, "")
		l.eventRetrySleep = time.Millisecond
		f := &failingSink{n: c.n, err: c.err}
		l.emitAt(context.Background(), f, nn, k, gkeEvent{"Normal", "EnsuringLoadBalancer", "Ensuring load balancer", gkeServiceController}, t2496)
		l.waitEvents() // the retries run on the recorder's queue (#2511)
		if f.tries != c.tries || len(f.recorded()) != c.wrote {
			t.Errorf("%s: %d tries, %d written; want %d, %d", c.name, f.tries, len(f.recorded()), c.tries, c.wrote)
		}
	}
	// A cancelled context stops the retries.
	l := newGKEServiceLBs(nil, nil, "")
	l.eventRetrySleep = time.Hour
	f := &failingSink{n: 100, err: unreachable}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		l.emitAt(ctx, f, nn, k, gkeEvent{"Normal", "EnsuringLoadBalancer", "Ensuring load balancer", gkeServiceController}, t2496)
		l.waitEvents()
		close(done)
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("emitAt kept retrying after its context ended")
	}
}
