package main

import (
	"context"
	"math"
	"sort"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/gkelb"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
	"golang.org/x/time/rate"
)

// The retries of a failed sync of ingress-gce's L4 controllers (#2496).
// Each controller's Services go through a PeriodicTaskQueueWithMultipleWorkers
// (pkg/utils/taskqueue.go, kubernetes/ingress-gce master, read
// 2026-12-03) on client-go's workqueue.DefaultControllerRateLimiter
// (util/workqueue/default_rate_limiters.go): a sync that returns an error
// is put back with AddRateLimited, after the longer of a per-Service
// exponential backoff (5 ms doubled at each failure, at most 1000 s) and
// the queue's overall token bucket (10 per second, burst 100); a sync
// that succeeds, or whose error is a user error (skipUserError), is
// forgotten. Each failed sync records its warning,
// SyncLoadBalancerFailed or SyncExternalLoadBalancerFailed
// (l4controller.go processServiceCreateOrUpdate, l4netlbcontroller.go
// syncInternal), through the recorder's EventCorrelator, which counts the
// repeats and rate-limits them.
//
// CloudBurrow syncs every Service at each pass of its loop (3 s). A pass
// whose sync of a Service fails records one warning for each of the
// work queue's syncs since the pass before: the first failed sync, each
// retry due by now (at the time it was due), and an enqueue (an update
// or a resync) meanwhile, which syncs at once.

//
// Kubernetes' service controller, which makes the legacy load balancers
// (target pool and instance group based, #2504), retries the same way
// on its own queue (kubernetes/cloud-provider controllers/service/
// controller.go, master e951bd602, read 2026-12-03):
// NewTypedItemExponentialFailureRateLimiter(minRetryDelay 5 s,
// maxRetryDelay 300 s), with no overall bucket; processNextServiceItem
// puts back every failed sync with AddRateLimited (it has no user
// errors), and processServiceCreateOrUpdate records
// SyncLoadBalancerFailed on each.

const (
	retryBaseDelay = 5 * time.Millisecond
	retryMaxDelay  = 1000 * time.Second
	// The service controller's minRetryDelay and maxRetryDelay.
	svcRetryBaseDelay = 5 * time.Second
	svcRetryMaxDelay  = 300 * time.Second
	// svcController is the service controller's queue's key suffix.
	svcController = "|svc"
)

// syncRetry is a failed sync's place in its controller's work queue.
type syncRetry struct {
	failures int // the per-item failure count (NumRequeues)
	base     time.Duration
	max      time.Duration
	due      time.Time // when the rate-limited add puts it back
	enqueued bool      // an informer enqueue since the last sync
	// forgotten: the last sync failed with a user error, which is not
	// retried; only an enqueue syncs the Service again.
	forgotten bool
}

// itemBackoff is ItemExponentialFailureRateLimiter.When: base·2^failures,
// at most max, then one failure more.
func (r *syncRetry) itemBackoff() time.Duration {
	base, max := r.base, r.max
	if base == 0 {
		base, max = retryBaseDelay, retryMaxDelay
	}
	exp := r.failures
	r.failures++
	backoff := float64(base.Nanoseconds()) * math.Pow(2, float64(exp))
	if backoff > math.MaxInt64 {
		return max
	}
	if d := time.Duration(backoff); d < max {
		return d
	}
	return max
}

// newSyncRetry is a Service's new place in the queue ctrl.
func newSyncRetry(ctrl string) *syncRetry {
	if ctrl == svcController {
		return &syncRetry{base: svcRetryBaseDelay, max: svcRetryMaxDelay}
	}
	return &syncRetry{}
}

// l4Controller is the work queue of the ingress-gce controller that
// syncs a load balancer of mode m ("|ilb" or "|netlb"), "" for one
// Kubernetes' service controller makes.
func l4Controller(m gkelb.Mode) string {
	switch m {
	case gkelb.ModeILBSubsetting:
		return "|ilb"
	case gkelb.ModeNetLBRBS:
		return "|netlb"
	}
	return ""
}

// addRateLimited is AddRateLimited at t: the item comes back after
// MaxOfRateLimiter's longer delay, or sooner if it was already due
// sooner (the delaying queue keeps the earlier ready time).
func (l *gkeServiceLBs) addRateLimited(clusterName, ctrl string, r *syncRetry, t time.Time) {
	d := r.itemBackoff()
	if ctrl != svcController {
		// DefaultControllerRateLimiter's bucket; the service controller's
		// queue has the per-item backoff alone.
		lk := clusterName + "/" + ctrl
		lim := l.queueLimits[lk]
		if lim == nil {
			lim = rate.NewLimiter(rate.Limit(10), 100)
			l.queueLimits[lk] = lim
		}
		if b := lim.ReserveN(t, 1).DelayFrom(t); b > d {
			d = b
		}
	}
	if due := t.Add(d); r.due.IsZero() || due.Before(r.due) {
		r.due = due
	}
}

// failedSync records k's failed sync by its controller (an L4 one, or
// the service controller for a legacy load balancer) at now,
// with each retry of it its work queue made since the loop's pass
// before, and keeps it in the queue unless err is a user error.
func (l *gkeServiceLBs) failedSync(ctx context.Context, kc serviceEvents, nn gke.NodeNetwork, k k8sService, m gkelb.Mode, err error, now time.Time) {
	ctrl := l4Controller(m)
	if ctrl == "" {
		ctrl = svcController
	}
	key := nn.Cluster + "/" + k.key()
	rk := key + ctrl
	e := failedEvent(m, err)
	var syncs []time.Time
	l.mu.Lock()
	r := l.retries[rk]
	if ctrl != svcController && gkelb.IsUserError(err) {
		// skipUserError: the sync returns nil and the queue forgets the
		// Service; its next enqueue syncs it, and fails, again.
		if r == nil || !r.forgotten || r.enqueued || l.pending[rk] {
			syncs = append(syncs, now)
		}
		r = newSyncRetry(ctrl)
		r.forgotten = true
		l.retries[rk] = r
		delete(l.pending, rk)
	} else {
		if r == nil || r.forgotten {
			r = newSyncRetry(ctrl)
			l.retries[rk] = r
			syncs = append(syncs, now)
			l.addRateLimited(nn.Cluster, ctrl, r, now)
		}
		for !r.due.After(now) {
			t := r.due
			syncs = append(syncs, t)
			r.due = time.Time{}
			l.addRateLimited(nn.Cluster, ctrl, r, t)
		}
		if r.enqueued {
			syncs = append(syncs, now)
			l.addRateLimited(nn.Cluster, ctrl, r, now)
		}
	}
	if r != nil {
		r.enqueued = false
	}
	l.events[key] = "failed: " + e.message
	l.mu.Unlock()
	sort.Slice(syncs, func(i, j int) bool { return syncs[i].Before(syncs[j]) })
	for _, t := range syncs {
		if m == gkelb.ModeILBSubsetting && gkelb.IsInternalForwardingRuleQuotaExceededError(err) {
			// ensureIPv4Resources records QuotaExceeded before the sync's
			// warning (pkg/l4/resources/l4.go and l4ipv6.go, read
			// 2026-12-03; #2503).
			l.emitAt(ctx, kc, nn, k, quotaExceededEvent, t)
			// The warning is recorded after it: a nanosecond later, so
			// that its Event's name (name.<UnixNano in hex>, client-go's
			// makeEvent) is not QuotaExceeded's, which the API server
			// would refuse as AlreadyExists (#2511).
			l.emitAt(ctx, kc, nn, k, e, t.Add(time.Nanosecond))
			continue
		}
		l.emitAt(ctx, kc, nn, k, e, t)
	}
}

// quotaExceededEvent is the internal controller's Event of a forwarding
// rule refused for INTERNAL_FORWARDING_RULES_PER_NETWORK.
var quotaExceededEvent = gkeEvent{"Warning", "QuotaExceeded",
	"Quota 'INTERNAL_FORWARDING_RULES_PER_NETWORK' exceeded. Request a quota increase for the load balancer to be provisioned.", gkeLBController}
