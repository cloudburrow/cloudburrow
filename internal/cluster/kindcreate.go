package cluster

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/k8s"
)

// `kind create cluster` applies manifests (kindnet, the default storage
// class) to the control plane it has just started. On a loaded machine
// etcd can time out one of those requests ("Error from server: error when
// creating "STDIN": etcdserver: request timed out"), and the whole create
// failed, and `up` with it (#3149; main run 50205610421, scale 1/9, while
// the runner loaded the offline cache's images). kind does not retry, so
// Ensure does: it deletes the partial cluster and creates it again, a
// bounded number of times, when the failure is one k8s.IsTransient
// recognises (the same list `up`'s one-shot kubectl calls retry on,
// #3101). Any other failure (a bad image, a port in use, a bad config)
// fails at once, as before.

// kindCreateRetry is Ensure's bound: three runs of `kind create cluster`,
// 5 s and then 10 s apart.
var kindCreateRetry = k8s.Backoff{Attempts: 3, First: 5 * time.Second, Max: 10 * time.Second}

// createWithRetry runs `kind <args>` (a create cluster) and, after a
// failure, deletes the partial cluster it left. It runs the create again
// while the failure is transient, c.createRetry allows another run, the
// partial cluster is gone and ctx is live, writing a note to c.log before
// each wait. The error names the cluster and kind's failure; when kind ran
// more than once, the last failure and how many runs there were.
func (c *Cluster) createWithRetry(ctx context.Context, args []string) error {
	b := c.createRetry
	wait := b.First
	for run := 1; ; run++ {
		out, err := c.runner.Run(ctx, "kind", args...)
		if err == nil {
			return nil
		}
		// A failed create can leave a partial cluster behind. Clean up only
		// what we were creating, then report the original cause.
		deleted := c.deletePartial(ctx)
		if run > 1 {
			err = fmt.Errorf("%w (kind create cluster failed %d times)", err, run)
		}
		fail := fmt.Errorf("create cluster %s: %w", c.opts.Name, err)
		reason := transientLine(err.Error() + "\n" + out)
		if reason == "" || run >= b.Attempts || !deleted || ctx.Err() != nil {
			return fail
		}
		if c.log != nil {
			fmt.Fprintf(c.log, "cluster %s: kind create cluster failed transiently (%s); deleted the partial cluster, creating it again in %v (attempt %d of %d)\n",
				c.opts.Name, reason, wait, run+1, b.Attempts)
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return fmt.Errorf("%w (not retried: %w)", fail, context.Cause(ctx))
		case <-t.C:
		}
		if wait *= 2; b.Max > 0 && wait > b.Max {
			wait = b.Max
		}
	}
}

// deletePartial deletes what a failed `kind create cluster` left of this
// cluster, and reports whether nothing is left: a create run again on a
// remnant would fail on the node that already exists.
func (c *Cluster) deletePartial(ctx context.Context) bool {
	exists, err := c.Exists(ctx)
	if err != nil {
		return false
	}
	if !exists {
		return true
	}
	_, err = c.runner.Run(ctx, "kind", "delete", "cluster", "--name", c.opts.Name)
	return err == nil
}

// transientLine is the line of kind's failure that k8s.IsTransient finds
// transient, trimmed; empty when there is none.
func transientLine(msg string) string {
	if !k8s.IsTransient(msg) {
		return ""
	}
	for _, l := range strings.Split(msg, "\n") {
		if l = strings.TrimSpace(l); k8s.IsTransient(l) {
			return l
		}
	}
	return "transient control-plane error"
}
