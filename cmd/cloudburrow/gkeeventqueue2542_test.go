package main

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// slowSink is a kubectl-like sink (not an inlineEventSink): each write
// takes delay, and fails retryably until opened.
type slowSink struct {
	mu     sync.Mutex
	delay  time.Duration
	open   bool
	events []cluster.ServiceEvent
}

func (f *slowSink) CreateServiceEvent(ctx context.Context, _ string, e cluster.ServiceEvent) error {
	time.Sleep(f.delay)
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.open {
		return errors.New("Unable to connect to the server: read tcp 127.0.0.1:50000->127.0.0.1:22420: read: connection reset by peer")
	}
	f.events = append(f.events, e)
	return nil
}

// The caller only queues an Event (#2542), as client-go's recorder hands
// it to its broadcaster: a write that takes long to fail (kubectl giving
// up on an API server that cannot be reached) holds back neither the
// caller nor the times of the Events it records meanwhile, and the
// recorder's Events are written in order once the server answers, each
// with the time it was made.
func TestGKEEventWritesNeverBlockTheCaller2542(t *testing.T) {
	l := newGKEServiceLBs(nil, nil, "")
	l.eventRetrySleep = 5 * time.Millisecond
	f := &slowSink{delay: 200 * time.Millisecond}
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	k := svc2492(rbsSvc2492("10", ``, true))
	ctx := context.Background()
	start := time.Now()
	l.emitAt(ctx, f, nn, k, gkeEvent{"Normal", "ADD", "default/web", gkeLBController}, t2496)
	l.emitAt(ctx, f, nn, k, gkeEvent{"Normal", "Annotations", "changed", gkeLBController}, t2496.Add(time.Second))
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Fatalf("two Events took %s to record, want them queued at once", d)
	}
	time.Sleep(500 * time.Millisecond)
	f.mu.Lock()
	f.open = true
	f.mu.Unlock()
	l.waitEvents()
	f.mu.Lock()
	got := append([]cluster.ServiceEvent(nil), f.events...)
	f.mu.Unlock()
	if len(got) != 2 || got[0].Reason != "ADD" || got[1].Reason != "Annotations" {
		t.Fatalf("Events %+v, want ADD then Annotations", got)
	}
	if !got[0].First.Equal(t2496) || !got[1].First.Equal(t2496.Add(time.Second)) {
		t.Errorf("Events made at %s and %s, want %s and %s", got[0].First, got[1].First, t2496, t2496.Add(time.Second))
	}
}
