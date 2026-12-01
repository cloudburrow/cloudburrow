package sqladmin

import (
	"context"
	"errors"
	"sync"
)

// errStopped is why work a stopped server is asked to start never runs.
var errStopped = errors.New("the Cloud SQL Admin API is stopping")

// background is the work a server runs outside a request: the operations
// requests start (backups, restores, creates, deletes, ...) and the loops
// Start starts. Stop cancels its context and waits for all of it, so a
// stopped server writes nothing more to its state directory.
type background struct {
	mu      sync.Mutex
	stopped bool
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// initLocked makes the context, with mu held.
func (b *background) initLocked() {
	if b.ctx == nil {
		b.ctx, b.cancel = context.WithCancel(context.Background())
	}
}

// lifetime is the context background work runs under: cancelled when the
// server stops.
func (s *Server) lifetime() context.Context {
	b := &s.bg
	b.mu.Lock()
	defer b.mu.Unlock()
	b.initLocked()
	return b.ctx
}

// goBackground runs fn in the background, for Stop to wait for. A stopped
// server starts nothing: it reports false and fn never runs.
func (s *Server) goBackground(fn func()) bool {
	b := &s.bg
	b.mu.Lock()
	if b.stopped {
		b.mu.Unlock()
		return false
	}
	b.wg.Add(1)
	b.mu.Unlock()
	go func() {
		defer b.wg.Done()
		fn()
	}()
	return true
}

// goOperation runs fn, the work of operation opID, in the background; on a
// stopped server the operation fails instead.
func (s *Server) goOperation(opID string, fn func()) {
	if !s.goBackground(fn) {
		s.finish(opID, errStopped)
	}
}

// stopBackground refuses new background work, cancels what runs, and
// waits for it to return, until ctx is done.
func (s *Server) stopBackground(ctx context.Context) error {
	b := &s.bg
	b.mu.Lock()
	b.stopped = true
	b.initLocked()
	b.cancel()
	b.mu.Unlock()
	done := make(chan struct{})
	go func() {
		b.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
