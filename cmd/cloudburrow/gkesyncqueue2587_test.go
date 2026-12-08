package main

import (
	"context"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/gkelb"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// A Service whose sync failed with a user error is forgotten by its L4
// controller's work queue (skipUserError, #2587): no pass syncs it, nor
// records its warning, until an enqueue (an update the controller's
// handlers take, or the informer's resync); an update they do not take
// leaves it forgotten; a successful sync forgets the failure.
func TestGKEUserErrorSkippedUntilEnqueue2587(t *testing.T) {
	ctx := context.Background()
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	c := gkelb.Cluster{Version: "1.35.1-gke.1", Subsetting: true}
	for _, tc := range []struct {
		name string
		mode gkelb.Mode
		ctrl string
		js   func(rv, ann string) string
	}{
		{"internal", gkelb.ModeILBSubsetting, "|ilb", func(rv, ann string) string { return ilbSvc2442("web", "u1", rv, ann, "") }},
		{"external", gkelb.ModeNetLBRBS, "|netlb", func(rv, ann string) string {
			return rbsSvc2492(rv, `"gke.networking.io/l4-netlb-v2"`, false)
		}},
	} {
		l := newGKEServiceLBs(nil, nil, "")
		f := &fakeServiceWatcher{}
		k := svc2492(tc.js("10", ""))
		key := nn.Cluster + "/" + k.key()
		l.deliver(ctx, f, nn, k, handle(c, nil, k))
		if l.skipSync(key, tc.ctrl, t2496) {
			t.Fatalf("%s: a new Service is skipped", tc.name)
		}
		userErr := &gkelb.IPConfigurationError{IP: "34.1.2.3", Reason: "address not found. Check if the IP is valid and is reserved in your VPC."}
		l.failedSync(ctx, f, nn, k, tc.mode, userErr, t2496)
		for _, after := range []time.Duration{3 * time.Second, time.Minute, 9 * time.Minute} {
			if !l.skipSync(key, tc.ctrl, t2496.Add(after)) {
				t.Fatalf("%s: synced %s after a user error", tc.name, after)
			}
		}
		if got := warnings2587(f); len(got) != 1 {
			t.Fatalf("%s: Events %+v, want the one warning", tc.name, got)
		}
		// A change no handler takes: a new resourceVersion, the same spec.
		same := svc2492(tc.js("11", ""))
		l.deliver(ctx, f, nn, same, handle(c, &k, same))
		if !l.skipSync(key, tc.ctrl, t2496.Add(10*time.Minute)) {
			t.Fatalf("%s: synced after an update its handlers do not take", tc.name)
		}
		// The informer's resync: old and new are one object.
		l.deliver(ctx, f, nn, same, handle(c, &same, same))
		if l.skipSync(key, tc.ctrl, t2496.Add(10*time.Minute)) {
			t.Fatalf("%s: not synced after the resync", tc.name)
		}
		l.failedSync(ctx, f, nn, same, tc.mode, userErr, t2496.Add(10*time.Minute))
		if got := warnings2587(f); len(got) != 2 || got[1].Count != 2 {
			t.Fatalf("%s: Events %+v, want the resync's warning counted", tc.name, got)
		}
		if !l.skipSync(key, tc.ctrl, t2496.Add(11*time.Minute)) {
			t.Fatalf("%s: synced after the resync's user error", tc.name)
		}
		// An update the handlers take (an annotation).
		upd := svc2492(tc.js("12", `,"example.com/x":"1"`))
		if tc.mode == gkelb.ModeNetLBRBS {
			upd.Metadata.Annotations["example.com/x"] = "1"
		}
		h := handle(c, &same, upd)
		if !h.ilb && !h.netLB {
			t.Fatalf("%s: the annotation's update enqueues nothing", tc.name)
		}
		l.deliver(ctx, f, nn, upd, h)
		if l.skipSync(key, tc.ctrl, t2496.Add(12*time.Minute)) {
			t.Fatalf("%s: not synced after an update", tc.name)
		}
		// The fix: the sync succeeds, and the queue forgets the failure.
		l.ensured(ctx, f, nn, upd, tc.mode)
		if l.skipSync(key, tc.ctrl, t2496.Add(13*time.Minute)) || len(l.retries) != 0 {
			t.Fatalf("%s: skipped after a successful sync (%d retries kept)", tc.name, len(l.retries))
		}
	}
}

// A sync that fails with another error is retried on the work queue's
// rate-limited backoff (DefaultControllerRateLimiter): no pass syncs the
// Service before its retry is due, unless an enqueue adds it meanwhile.
func TestGKEFailedSyncSkippedUntilRetryDue2587(t *testing.T) {
	ctx := context.Background()
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	l := newGKEServiceLBs(nil, nil, "")
	f := &fakeServiceWatcher{}
	k := svc2492(rbsSvc2492("10", ``, true))
	key := nn.Cluster + "/" + k.key()
	boom := &statusErr2503{503, "backendError", "backend unavailable"}
	now := t2496
	l.failedSync(ctx, f, nn, k, gkelb.ModeNetLBRBS, boom, now)
	// The passes 3 s apart: each syncs when the retry is due, and the
	// retries' delays double, so the passes that sync thin out.
	synced := 0
	for i := 1; i <= 400; i++ {
		now = t2496.Add(time.Duration(i) * 3 * time.Second)
		if l.skipSync(key, "|netlb", now) {
			continue
		}
		synced++
		l.failedSync(ctx, f, nn, k, gkelb.ModeNetLBRBS, boom, now)
	}
	l.mu.Lock()
	r := *l.retries[key+"|netlb"]
	l.mu.Unlock()
	// By 1200 s: 5 ms doubled, the retries at 5 ms·(2^n−1) up to 655 s,
	// then 1000 s, one pass each once they are 3 s or more apart.
	if synced < 8 || synced > 14 || r.failures < 18 {
		t.Fatalf("%d passes synced, %d failures; want about 10 and 18 or more", synced, r.failures)
	}
	if !r.due.After(now) || !l.skipSync(key, "|netlb", r.due.Add(-time.Millisecond)) || l.skipSync(key, "|netlb", r.due) {
		t.Fatalf("the retry due at %s is not when the Service is synced again", r.due.Sub(t2496))
	}
	// An update meanwhile syncs it at once.
	l.deliver(ctx, f, nn, k, handled{netLB: true})
	if l.skipSync(key, "|netlb", now.Add(time.Second)) {
		t.Fatal("an update during the backoff does not sync the Service")
	}
	// Each retry recorded its warning, counted on one Event.
	if got := f.recorded(); len(got) != 1+r.failures-1 || got[len(got)-1].Count != len(got) {
		t.Fatalf("%d Events (last %+v), want one per sync (%d)", len(got), got[len(got)-1], r.failures)
	}
	// The service controller's Services are synced at each pass.
	l.failedSync(ctx, f, nn, k, gkelb.ModeNetLBTargetPool, boom, now)
	if l.skipSync(key, "", now.Add(time.Second)) {
		t.Fatal("a legacy load balancer's Service is skipped")
	}
}

// warnings2587 are the warning Events f recorded.
func warnings2587(f *fakeServiceWatcher) []cluster.ServiceEvent {
	var out []cluster.ServiceEvent
	for _, e := range f.recorded() {
		if e.Type == "Warning" {
			out = append(out, e)
		}
	}
	return out
}
