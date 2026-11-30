// Package hostsnap keeps a server's copy of an answer the host gives every
// server in the cluster, such as the disabled APIs (internal/apienable) or
// the fault rules (internal/faultgate), and refreshes it without holding
// the server's requests for a host that does not answer.
//
// Each of those copies was refreshed inside the request that found it
// stale, under a mutex, with a timeout of 5 s. The path from a pod to the
// host (cloudburrow-host, cmd/cloudburrow/clusterhost.go) does not always
// answer: in main's run 46370230558 (localai 5/9, 2026-11-30) no request
// from the cluster reached the host from 08:50:21.3, when the instance was
// ready, to 08:50:26.4, while the storage server's refresh waited out its
// 5 s. Every request of that server waited behind it, the kubelet's
// readiness probe (1 s) among them; three probes failed, the pod left its
// Service, and BigQuery's in-cluster read of a model the test had just
// uploaded (through the host's forward, straight to the pod) was refused:
// TestBigQueryMLImportedONNXModelOverImages.
//
// So a stale copy starts one refresh, in the background; a request waits
// for it at most Wait, which an answering host meets in milliseconds, and
// otherwise goes on with the copy it has, as the copies already did when
// the host did not answer at all.
package hostsnap

import (
	"context"
	"sync"
	"time"
)

// Wait is how long a request waits for a refresh before it goes on with
// the copy it has.
var Wait = 250 * time.Millisecond

// FetchTimeout bounds a refresh.
const FetchTimeout = 5 * time.Second

// Cache is one copy of the host's answer of type T. Its zero value holds
// T's zero value and has fetched nothing.
type Cache[T any] struct {
	mu       sync.Mutex
	value    T
	fetched  time.Time     // when the last refresh ended, answered or not
	inflight chan struct{} // closed when the running refresh ends; nil when none runs
}

// Get returns the copy, refreshed first by fetch when it is older than
// maxAge, as above. A refresh that fails leaves the copy as it was, and
// is not tried again for maxAge.
func (c *Cache[T]) Get(ctx context.Context, maxAge time.Duration, fetch func(context.Context) (T, error)) T {
	c.mu.Lock()
	if !c.fetched.IsZero() && time.Since(c.fetched) < maxAge {
		v := c.value
		c.mu.Unlock()
		return v
	}
	done := c.inflight
	if done == nil {
		done = make(chan struct{})
		c.inflight = done
		// The request's values (its trace) without its end: a refresh
		// outlives the request that started it.
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), FetchTimeout)
		go func() {
			defer cancel()
			v, err := fetch(fctx)
			c.mu.Lock()
			if err == nil {
				c.value = v
			}
			c.fetched = time.Now()
			c.inflight = nil
			c.mu.Unlock()
			close(done)
		}()
	}
	c.mu.Unlock()
	t := time.NewTimer(Wait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
	case <-ctx.Done():
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.value
}
