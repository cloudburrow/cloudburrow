package main

import (
	"context"
	"sync"
)

// releaseLoads imports the Memorystore lines' previous releases' images
// (#2446) into the node once each: `up` starts every import in the
// background, and a server about to run one of them waits for its import,
// or runs it itself when the background has not reached it yet (#2458),
// so a resource moved straight after `up` never pulls inside an egress
// block. With no loader (nothing prefetched) ensure does nothing, and the
// image is pulled as any other.
type releaseLoads struct {
	mu   sync.Mutex
	load func(ctx context.Context, ref string) error
	refs map[string]*releaseLoad
}

// releaseLoad is one image's import: mu is held while it runs, and done
// is set once it succeeded.
type releaseLoad struct {
	mu   sync.Mutex
	done bool
}

// memorystoreReleases is the running instance's (set by `up`).
var memorystoreReleases = &releaseLoads{}

// set makes load the import of refs, the images it covers.
func (l *releaseLoads) set(load func(ctx context.Context, ref string) error, refs []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.load, l.refs = load, map[string]*releaseLoad{}
	for _, r := range refs {
		l.refs[r] = &releaseLoad{}
	}
}

// ensure imports ref unless it is imported already, waiting for an
// import in progress; an image it does not cover is left to be pulled.
func (l *releaseLoads) ensure(ctx context.Context, ref string) error {
	l.mu.Lock()
	load, one := l.load, l.refs[ref]
	l.mu.Unlock()
	if load == nil || one == nil {
		return nil
	}
	one.mu.Lock()
	defer one.mu.Unlock()
	if one.done {
		return nil
	}
	if err := load(ctx, ref); err != nil {
		return err
	}
	one.done = true
	return nil
}
