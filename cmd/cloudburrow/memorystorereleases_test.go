package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestReleaseLoadsWaitForTheImport2458 (#2458): a server put on a previous
// release straight after `up` waits for the background import of its
// image, or runs the import itself, and each image is imported once; an
// image the loads do not cover, or no loader at all, is left to be pulled.
func TestReleaseLoadsWaitForTheImport2458(t *testing.T) {
	ctx := context.Background()
	if err := (&releaseLoads{}).ensure(ctx, "a"); err != nil {
		t.Fatalf("ensure with no loader = %v", err)
	}
	var calls atomic.Int32
	release := make(chan struct{})
	l := &releaseLoads{}
	l.set(func(ctx context.Context, ref string) error {
		calls.Add(1)
		if ref == "a" {
			<-release
		}
		return nil
	}, []string{"a", "b"})
	started := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // the background import
		defer wg.Done()
		close(started)
		_ = l.ensure(ctx, "a")
	}()
	<-started
	waited := make(chan error, 1)
	go func() { waited <- l.ensure(ctx, "a") }() // the move
	select {
	case err := <-waited:
		t.Fatalf("the move did not wait for the import in progress: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-waited; err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if err := l.ensure(ctx, "b"); err != nil { // not reached by the background yet
		t.Fatal(err)
	}
	if err := l.ensure(ctx, "c"); err != nil { // not covered: pulled
		t.Fatal(err)
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("imports = %d, want one each of a and b", n)
	}

	// A failed import is tried again by the next server that needs it.
	fail := true
	l.set(func(ctx context.Context, ref string) error {
		if fail {
			fail = false
			return errors.New("boom")
		}
		return nil
	}, []string{"a"})
	if err := l.ensure(ctx, "a"); err == nil {
		t.Error("a failed import was not reported")
	}
	if err := l.ensure(ctx, "a"); err != nil {
		t.Errorf("the retry = %v", err)
	}
}
