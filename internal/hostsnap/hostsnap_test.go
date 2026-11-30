package hostsnap

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// An answering host is waited for: the first request sees its answer, and
// the next ones within maxAge do not ask again.
func TestGetWaitsForAnAnsweringHost(t *testing.T) {
	var c Cache[int]
	var calls atomic.Int32
	fetch := func(context.Context) (int, error) { calls.Add(1); return 7, nil }
	if got := c.Get(context.Background(), time.Minute, fetch); got != 7 {
		t.Fatalf("first Get %d, want 7", got)
	}
	if got := c.Get(context.Background(), time.Minute, fetch); got != 7 || calls.Load() != 1 {
		t.Fatalf("second Get %d after %d fetches, want 7 after 1", got, calls.Load())
	}
}

// A host that does not answer holds no request longer than Wait, however
// many arrive, and is asked once: the localai 5/9 failure of run
// 46370230558, where the storage server's readiness probe waited out the
// 5 s refresh of the disabled APIs, three times.
func TestGetDoesNotHoldRequestsForAStalledHost(t *testing.T) {
	var c Cache[int]
	// An earlier answer, now stale.
	c.Get(context.Background(), 0, func(context.Context) (int, error) { return 3, nil })
	release := make(chan struct{})
	defer close(release)
	var calls atomic.Int32
	stalled := func(ctx context.Context) (int, error) {
		calls.Add(1)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return 0, errors.New("no answer")
	}
	start := time.Now()
	var wg sync.WaitGroup
	got := make([]int, 20)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i] = c.Get(context.Background(), 0, stalled)
		}()
	}
	wg.Wait()
	if took := time.Since(start); took > Wait+time.Second {
		t.Fatalf("20 requests took %s with the host stalled, want about Wait (%s)", took, Wait)
	}
	for i, v := range got {
		if v != 3 {
			t.Fatalf("request %d got %d, want the last answer, 3", i, v)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("%d refreshes ran at once, want 1", n)
	}
}

// A refresh that ends after its request went on still updates the copy,
// and one that fails keeps the last answer.
func TestGetKeepsALateAnswerAndALastAnswer(t *testing.T) {
	old := Wait
	Wait = 10 * time.Millisecond
	defer func() { Wait = old }()
	var c Cache[int]
	c.Get(context.Background(), 0, func(context.Context) (int, error) { return 1, nil })
	late := make(chan struct{})
	ended := make(chan struct{})
	if got := c.Get(context.Background(), 0, func(context.Context) (int, error) {
		defer close(ended)
		<-late
		return 2, nil
	}); got != 1 {
		t.Fatalf("Get %d while the refresh runs, want 1", got)
	}
	close(late)
	<-ended
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := c.Get(context.Background(), time.Minute, nil); got == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the late answer never reached the copy")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := c.Get(context.Background(), 0, func(context.Context) (int, error) { return 0, errors.New("down") }); got != 2 {
		t.Fatalf("Get %d after a failed refresh, want the last answer, 2", got)
	}
}
