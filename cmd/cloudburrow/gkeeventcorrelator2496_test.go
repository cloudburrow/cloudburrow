package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/gkelb"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

var t2496 = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

func ev2496(uid, typ, reason, msg string, at time.Time) corrEvent {
	return newCorrEvent("default", "web", uid, gkeEvent{typ, reason, msg, gkeLBController}, at)
}

// client-go's EventAggregator: nine different messages of one reason are
// nine Events; from the tenth in 600 s, each is one "(combined from
// similar events)" Event, counted; a gap of more than 600 s starts again.
func TestEventCorrelatorAggregation2496(t *testing.T) {
	c := newEventCorrelator()
	at := t2496
	names := map[string]bool{}
	for i := 1; i <= 9; i++ {
		at = at.Add(time.Second)
		ev, skip := c.correlate(ev2496("u1", "Normal", "TrafficDistribution", fmt.Sprintf("0xc%d -> <nil>", i), at), at)
		if skip || ev.Count != 1 || strings.HasPrefix(ev.Message, corrCombinedPrefix) || names[ev.EventName] {
			t.Fatalf("event %d: %+v skip %v", i, ev, skip)
		}
		names[ev.EventName] = true
		c.updateState(ev)
	}
	at = at.Add(time.Second)
	first, skip := c.correlate(ev2496("u1", "Normal", "TrafficDistribution", "0xc10 -> <nil>", at), at)
	if skip || first.Count != 1 || first.Message != corrCombinedPrefix+"0xc10 -> <nil>" || names[first.EventName] ||
		first.EventName != eventName("web", at) || !first.First.Equal(at) {
		t.Fatalf("tenth %+v, want a new combined Event", first)
	}
	c.updateState(first)
	at = at.Add(time.Second)
	second, _ := c.correlate(ev2496("u1", "Normal", "TrafficDistribution", "0xc11 -> <nil>", at), at)
	if second.Count != 2 || second.EventName != first.EventName || second.Message != corrCombinedPrefix+"0xc11 -> <nil>" ||
		!second.First.Equal(first.First) || !second.Last.Equal(at) {
		t.Fatalf("eleventh %+v, want count 2 of %s", second, first.EventName)
	}
	c.updateState(second)
	// Another reason, or another Service, is not combined.
	other, _ := c.correlate(ev2496("u1", "Normal", "IPFamilies", "[IPv4] -> [IPv4 IPv6]", at), at)
	if other.Count != 1 || strings.HasPrefix(other.Message, corrCombinedPrefix) {
		t.Fatalf("other reason %+v", other)
	}
	uid2, _ := c.correlate(ev2496("u2", "Normal", "TrafficDistribution", "0xc12 -> <nil>", at), at)
	if uid2.Count != 1 || strings.HasPrefix(uid2.Message, corrCombinedPrefix) {
		t.Fatalf("other object %+v", uid2)
	}
	// More than 600 s since the last: the messages are counted afresh.
	at = at.Add(601 * time.Second)
	fresh, _ := c.correlate(ev2496("u1", "Normal", "TrafficDistribution", "0xc13 -> <nil>", at), at)
	if fresh.Count != 1 || strings.HasPrefix(fresh.Message, corrCombinedPrefix) {
		t.Fatalf("after the interval %+v, want a plain Event", fresh)
	}
	// Exactly 600 s is still within it (interval > maxInterval resets).
	c2 := newEventCorrelator()
	at = t2496
	for i := 1; i <= 9; i++ {
		c2.correlate(ev2496("u1", "Normal", "R", fmt.Sprint(i), at), at)
	}
	at = at.Add(600 * time.Second)
	if ev, _ := c2.correlate(ev2496("u1", "Normal", "R", "10", at), at); ev.Message != corrCombinedPrefix+"10" {
		t.Fatalf("at 600 s %+v, want combined", ev)
	}
}

// client-go's EventSourceObjectSpamFilter: 25 Events per source, object
// and type, then one each 300 s; the dropped Event's count is kept, so
// the next one written jumps.
func TestEventCorrelatorSpamFilter2496(t *testing.T) {
	c := newEventCorrelator()
	at := t2496
	var last corrEvent
	for i := 1; i <= 25; i++ {
		ev, skip := c.correlate(ev2496("u1", "Warning", "SyncLoadBalancerFailed", "boom", at), at)
		if skip || ev.Count != i {
			t.Fatalf("event %d: %+v skip %v", i, ev, skip)
		}
		c.updateState(ev)
		last = ev
	}
	if _, skip := c.correlate(ev2496("u1", "Warning", "SyncLoadBalancerFailed", "boom", at), at); !skip {
		t.Fatal("26th event written, want it dropped")
	}
	// Another type, and another object, have their own buckets.
	if _, skip := c.correlate(ev2496("u1", "Normal", "SyncLoadBalancerSuccessful", "ok", at), at); skip {
		t.Fatal("a Normal Event dropped by the Warnings' bucket")
	}
	if _, skip := c.correlate(ev2496("u2", "Warning", "SyncLoadBalancerFailed", "boom", at), at); skip {
		t.Fatal("another Service's Event dropped")
	}
	// Under 300 s: still none; at 300 s one token.
	at = at.Add(299 * time.Second)
	if _, skip := c.correlate(ev2496("u1", "Warning", "SyncLoadBalancerFailed", "boom", at), at); !skip {
		t.Fatal("event at 299 s written")
	}
	at = at.Add(2 * time.Second)
	ev, skip := c.correlate(ev2496("u1", "Warning", "SyncLoadBalancerFailed", "boom", at), at)
	if skip || ev.Count != 28 || ev.EventName != last.EventName {
		t.Fatalf("event at 301 s %+v skip %v, want count 28 (two dropped) of %s", ev, skip, last.EventName)
	}
}

// emitAt writes through the correlator: TrafficDistribution's messages,
// which each differ, give nine Events and then one combined Event whose
// count and message are patched; Events past the spam filter's burst are
// not written.
func TestGKEServiceEventsCombinedAndRateLimited2496(t *testing.T) {
	l := newGKEServiceLBs(nil, nil, "")
	f := &fakeServiceWatcher{}
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	k := svc2492(rbsSvc2492("10", ``, true))
	ctx := context.Background()
	at := t2496
	for i := 1; i <= 30; i++ {
		at = at.Add(time.Second)
		l.emitAt(ctx, f, nn, k, gkeEvent{"Normal", "TrafficDistribution", fmt.Sprintf("0xc%04d -> 0xc%04d", i, i+1), gkeLBController}, at)
	}
	got := f.recorded()
	if len(got) != 25 {
		t.Fatalf("%d Events written, want the spam filter's 25", len(got))
	}
	for i, e := range got[:9] {
		if e.Count != 1 || strings.HasPrefix(e.Message, corrCombinedPrefix) {
			t.Fatalf("event %d %+v", i, e)
		}
	}
	for i, e := range got[9:] {
		if e.Count != i+1 || e.Event != got[9].Event || !strings.HasPrefix(e.Message, corrCombinedPrefix) {
			t.Fatalf("combined event %d %+v", i, e)
		}
	}
	// A Warning has its own bucket.
	l.emitAt(ctx, f, nn, k, conflictingConfiguration, at)
	if got := f.recorded(); len(got) != 26 || got[25].Reason != "ConflictingConfiguration" {
		t.Fatalf("events %+v", got[25:])
	}
}

// A failed sync of an ingress-gce L4 controller is retried by its work
// queue with backoff 5 ms·2^n, each retry recording the warning again,
// counted on one Event; success forgets the Service.
func TestGKEServiceFailedSyncRetries2496(t *testing.T) {
	l := newGKEServiceLBs(nil, nil, "")
	f := &fakeServiceWatcher{}
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	k := svc2492(rbsSvc2492("10", ``, true))
	ctx := context.Background()
	boom := errors.New("create projects/p/regions/us-central1/forwardingRules/a1: 503 backend unavailable")
	l.deliver(ctx, f, nn, k, handled{netLB: true})
	l.failedSync(ctx, f, nn, k, gkelb.ModeNetLBRBS, boom, t2496)
	if got := f.recorded(); len(got) != 1 || got[0].Reason != "SyncExternalLoadBalancerFailed" || got[0].Count != 1 {
		t.Fatalf("events %+v", got)
	}
	// By 3 s the queue retried at 5, 15, 35, 75, 155, 315, 635, 1275
	// and 2555 ms.
	l.failedSync(ctx, f, nn, k, gkelb.ModeNetLBRBS, boom, t2496.Add(3*time.Second))
	got := f.recorded()
	if len(got) != 10 {
		t.Fatalf("%d events, want the first sync and 9 retries", len(got))
	}
	wantAt := []time.Duration{0, 5, 15, 35, 75, 155, 315, 635, 1275, 2555}
	for i, e := range got {
		if e.Count != i+1 || e.Event != got[0].Event || !e.Last.Equal(t2496.Add(wantAt[i]*time.Millisecond)) ||
			e.Message != "Error ensuring Resource for L4 External LoadBalancer, err: "+boom.Error() {
			t.Fatalf("event %d %+v, want count %d at +%d ms", i, e, i+1, wantAt[i])
		}
	}
	// No retry due yet (the next at 5115 ms): nothing; an enqueue (an
	// update) syncs at once.
	l.failedSync(ctx, f, nn, k, gkelb.ModeNetLBRBS, boom, t2496.Add(4*time.Second))
	if n := len(f.recorded()); n != 10 {
		t.Fatalf("%d events, want no new one", n)
	}
	// An update carries a new resourceVersion, which the sync reads
	// (#2587: an enqueue of a version a sync has read adds nothing).
	k = svc2492(rbsSvc2492("11", ``, true))
	l.deliver(ctx, f, nn, k, handled{netLB: true})
	l.failedSync(ctx, f, nn, k, gkelb.ModeNetLBRBS, boom, t2496.Add(4500*time.Millisecond))
	if got := f.recorded(); len(got) != 11 || got[10].Count != 11 {
		t.Fatalf("events %+v, want the enqueue's sync", got[10:])
	}
	// The sync succeeds: SyncLoadBalancerSuccessful, and the queue forgets
	// the Service; its next failure starts again at 5 ms.
	l.ensured(ctx, f, nn, k, gkelb.ModeNetLBRBS)
	got = f.recorded()
	if len(got) != 12 || got[11].Reason != "SyncLoadBalancerSuccessful" {
		t.Fatalf("events %+v", got[11:])
	}
	// The queue keeps no failure (#2683: the record says only that it
	// forgot the Service, which is synced again when enqueued).
	l.mu.Lock()
	var left []syncRetry
	for _, r := range l.retries {
		if !r.forgotten || r.failures != 0 || !r.due.IsZero() {
			left = append(left, *r)
		}
	}
	l.mu.Unlock()
	if len(left) != 0 {
		t.Fatalf("retries kept after success: %+v", left)
	}
	t1 := t2496.Add(time.Hour)
	l.failedSync(ctx, f, nn, k, gkelb.ModeNetLBRBS, boom, t1)
	l.failedSync(ctx, f, nn, k, gkelb.ModeNetLBRBS, boom, t1.Add(10*time.Millisecond))
	if got := f.recorded(); len(got) != 14 || !got[13].Last.Equal(t1.Add(5*time.Millisecond)) {
		t.Fatalf("events %+v, want a retry at 5 ms", got[12:])
	}
}

// Retries go on at most 1000 s apart, through the spam filter, whose
// bucket (one each 300 s) refills faster than that after its burst: all
// 50 syncs of 9 hours are written, counted on one Event.
func TestGKEServiceFailedSyncRetriesBackoff2496(t *testing.T) {
	l := newGKEServiceLBs(nil, nil, "")
	f := &fakeServiceWatcher{}
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	k := svc2492(ilbSvc2442("ilb", "u1", "10", "", ""))
	ctx := context.Background()
	boom := errors.New("get projects/p/regions/us-central1/backendServices/k8s2-x: 500 internal")
	// A sync at once, then the loop's passes, each 3 s, for 9 hours.
	for at := t2496; at.Before(t2496.Add(9 * time.Hour)); at = at.Add(3 * time.Second) {
		l.failedSync(ctx, f, nn, k, gkelb.ModeILBSubsetting, boom, at)
	}
	got := f.recorded()
	// 18 retries until the backoff reaches 1000 s (5 ms·2^17 is 655 s,
	// at 1310.715 s), then one each 1000 s: 1 + 18 + 31 syncs by 9 h.
	syncs := 1 + 18 + int((9*time.Hour-1310715*time.Millisecond)/(1000*time.Second))
	if len(got) != syncs || syncs != 50 {
		t.Fatalf("%d written, want %d syncs", len(got), syncs)
	}
	for i, e := range got {
		if e.Event != got[0].Event || e.Count != i+1 || e.Message != "Error syncing load balancer: "+boom.Error() {
			t.Fatalf("event %d %+v", i, e)
		}
	}
	if want := t2496.Add(1310715*time.Millisecond + 31*1000*time.Second); !got[49].Last.Equal(want) {
		t.Fatalf("last retry at %v, want %v", got[49].Last, want)
	}
	// Updates every second meanwhile sync at once each time: past the
	// burst, the spam filter writes one each 300 s, and the count takes
	// in those it dropped.
	l2 := newGKEServiceLBs(nil, nil, "")
	f2 := &fakeServiceWatcher{}
	at := t2496
	for i := 0; i < 600; i++ {
		// Each update a new resourceVersion, which its sync reads (#2587).
		k := svc2492(ilbSvc2442("ilb", "u1", strconv.Itoa(11+i), "", ""))
		l2.deliver(ctx, f2, nn, k, handled{ilb: true})
		l2.failedSync(ctx, f2, nn, k, gkelb.ModeILBSubsetting, boom, at)
		at = at.Add(time.Second)
	}
	got = f2.recorded()
	if len(got) < 26 || len(got) > 28 || got[24].Count != 25 || got[25].Count <= 26 {
		t.Fatalf("%d written, counts %d then %d", len(got), got[24].Count, got[25].Count)
	}
}

// A user error is not retried (skipUserError): the sync records its
// warning once, and again only when the Service is enqueued again.
func TestGKEServiceFailedSyncUserError2496(t *testing.T) {
	l := newGKEServiceLBs(nil, nil, "")
	f := &fakeServiceWatcher{}
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	k := svc2492(ilbSvc2442("ilb", "u1", "10", "", ""))
	ctx := context.Background()
	uerr := gkelb.UserError{Err: errors.New("protocol SCTP is not served by GKE's L4 load balancers")}
	l.deliver(ctx, f, nn, k, handled{ilb: true})
	for i := 0; i < 5; i++ {
		l.failedSync(ctx, f, nn, k, gkelb.ModeILBSubsetting, uerr, t2496.Add(time.Duration(i)*3*time.Second))
	}
	if got := f.recorded(); len(got) != 1 {
		t.Fatalf("events %+v, want one", got)
	}
	l.deliver(ctx, f, nn, k, handled{ilb: true})
	l.failedSync(ctx, f, nn, k, gkelb.ModeILBSubsetting, uerr, t2496.Add(time.Minute))
	if got := f.recorded(); len(got) != 2 || got[1].Count != 2 {
		t.Fatalf("events %+v, want the enqueue's sync counted", got)
	}
}

// The correlator is safe for concurrent use (go test -race).
func TestEventCorrelatorConcurrent2496(t *testing.T) {
	l := newGKEServiceLBs(nil, nil, "")
	f := &fakeServiceWatcher{}
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	k := svc2492(rbsSvc2492("10", ``, true))
	ctx := context.Background()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				l.emit(ctx, f, nn, k, gkeEvent{"Normal", "TrafficDistribution", fmt.Sprintf("%d-%d", g, i), gkeLBController})
				l.failedSync(ctx, f, nn, k, gkelb.ModeNetLBRBS, errors.New("boom"), time.Now())
			}
		}(g)
	}
	wg.Wait()
	if n := len(f.recorded()); n == 0 || n > 50 {
		t.Fatalf("%d events, want at most two buckets' 25", n)
	}
}
