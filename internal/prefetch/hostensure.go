package prefetch

import (
	"context"
	"strings"
	"sync/atomic"
)

// hostEnsure is the running instance's load of an on-demand host image
// from the offline cache (#2696), set by `up`; nil until then.
var hostEnsure atomic.Pointer[func(ctx context.Context, ref string) error]

// SetHostEnsure makes f the load EnsureHostImages runs: `up` sets it to
// its offline cache's, which loads a cached on-demand image into Docker
// unless Docker has it, and leaves any other reference to be pulled.
func SetHostEnsure(f func(ctx context.Context, ref string) error) {
	if f == nil {
		hostEnsure.Store(nil)
		return
	}
	hostEnsure.Store(&f)
}

// EnsureHostImages loads, before Docker runs, creates, pulls or builds
// from them, each digest-pinned image named among args that the offline
// cache holds as an on-demand image (#2696), so a resource made offline
// runs from the cache rather than a registry. Arguments that name no
// pinned image are passed over, so a docker command line can be given
// whole. Without a running instance's cache it does nothing.
func EnsureHostImages(ctx context.Context, args ...string) error {
	f := hostEnsure.Load()
	if f == nil {
		return nil
	}
	for _, a := range args {
		if strings.HasPrefix(a, "-") || !strings.Contains(a, "@sha256:") {
			continue
		}
		if err := (*f)(ctx, a); err != nil {
			return err
		}
	}
	return nil
}

// EnsureHostImage loads ref, any reference, from the offline cache when
// it holds it as an on-demand host image (#2696): an image this CLI
// builds under a tag of its own (Dataproc's node, kernel, Jupyter and
// Ranger images) as much as a pinned one. Without a running instance's
// cache it does nothing.
func EnsureHostImage(ctx context.Context, ref string) error {
	f := hostEnsure.Load()
	if f == nil {
		return nil
	}
	return (*f)(ctx, ref)
}
