package main

import (
	"context"
	"math"
	"sort"
	"strconv"
	"strings"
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
// CloudBurrow's loop passes every 3 s. Since #2587 a pass syncs a
// Service of an L4 controller only when that controller's work queue
// would have synced it by then (skipSync), as kubernetes/ingress-gce
// v1.44.2 (commit 4329ec7fc, 2026-11-26; master 3b16d969d is the same in
// these files) runs it:
//   - pkg/utils/taskqueue.go:71-88 (runInternal): a sync that returns an
//     error is put back with AddRateLimited (:81); one that returns nil
//     is forgotten (:84) and synced again only when enqueued again;
//   - pkg/l4/controllers/l4lbcommon.go:111-117 (skipUserError), which
//     l4controller.go:535, :571 and :590 and l4netlbcontroller.go:631
//     return: a sync whose error resources.IsUserError tells
//     (pkg/l4/resources/user_error.go:11-31) returns nil, so the
//     Service is forgotten;
//   - the enqueues are the Service informer's handlers, which handle
//     (gkeservicelbevents.go) follows: l4controller.go:137-186 (its add;
//     an update its needsUpdate (:608) or needsDeletion (:596) takes;
//     and the informer's resync, an update whose old and new are equal
//     (:176), for a Service that wants the load balancer) and
//     l4netlbcontroller.go:151-182 (shouldProcessService, :353:
//     needsAddition (:235), needsUpdate (:275), needsDeletion (:244) and
//     needsPeriodicEnqueue (:266)); the resync is the informer's
//     --sync-period, 10 minutes (pkg/flags/flags.go:282,
//     pkg/context/context.go:183 and :217). The ServiceNetworkEndpointGroup
//     and L4LBConfig handlers (l4controller.go:190 and :200) are
//     registered only with --enable-multi-subnet-cluster-phase1 and
//     --manage-l4lb-logging, both off by default (flags.go:365 and :385),
//     and CloudBurrow serves neither resource; node changes reach the NEG
//     controller (pkg/neg/controller.go:514), not the L4 queues, so a
//     skipped Service's NEGs still follow the nodes (gkelb's skip).
//
// Since #2683 a Service whose last sync succeeded is not synced either
// until it is enqueued again (runInternal's Forget, taskqueue.go:84): an
// update the handlers take, the informer's 10-minute resync, a relist,
// or a restart of the controllers (a change of the cluster's load
// balancer settings, restartQueuesLocked), as the queues of ingress-gce
// v1.44.2 sync it. The L4 queues take no Node or EndpointSlice event:
// the controllers register only the Service handlers above (and the
// two flag-gated ones), node changes reaching the NEG controller and
// the instance group controller (pkg/instancegroups/controller.go:83),
// so a synced Service's NEGs and instance groups still follow the
// nodes while its forwarding rule, backend service, health check and
// firewall rules are left as its last sync made them: one deleted by
// hand comes back at the Service's next enqueue, not at the next pass.
// A sync writes only what differs (gkelb's ensureRule and ensureSimple
// compare first), as ingress-gce's ensure functions do.
//
// A pass whose sync of a Service fails records one warning for each of
// the work queue's syncs since the pass before: the first failed sync,
// each retry due by now (at the time it was due), and an enqueue (an
// update or a resync) meanwhile, which syncs at once. A Service whose
// retry is not due yet, or that a user error forgot and nothing has
// enqueued since, is not synced at all: its resources stay as its last
// sync left them, and it records no Event.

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
	// The enqueues a sync has not taken yet (#2587): enqueuedRV is the
	// newest resourceVersion an update enqueued, syncedRV the one the
	// last sync read, and resyncSeq the enqueue sequence number
	// (gkeServiceLBs.enqueueSeq) of the latest resync's enqueue, 0 for
	// none. The loop lists the Services apart from the watch that
	// delivers their updates, so a sync may read an update before its
	// enqueue arrives, which then adds nothing, or an enqueue may arrive
	// after the sync's list, which it then still owes a sync.
	enqueuedRV, syncedRV int64
	resyncSeq            uint64
	// forgotten: the work queue forgot the Service: its last sync
	// succeeded (#2683), or failed with a user error, which is not
	// retried; only an enqueue syncs it again.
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

// resourceVersion is k's resourceVersion as a number, 0 when it is not
// one (the API server's are etcd's revisions).
func resourceVersion(k k8sService) int64 {
	n, err := strconv.ParseInt(k.Metadata.ResourceVersion, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

// enqueue is an informer's enqueue of k, a resync's when resync, the
// seq'th enqueue (#2587): an update counts unless a sync has read k
// already.
func (r *syncRetry) enqueue(k k8sService, resync bool, seq uint64) {
	if resync {
		r.resyncSeq = seq // the latest: one after a sync's list is owed
		r.enqueued = true
		return
	}
	rv := resourceVersion(k)
	if rv == 0 || rv > r.syncedRV {
		r.enqueued = true
		r.enqueuedRV = max(r.enqueuedRV, rv)
	}
}

// synced records a sync of k on r, the Service's place in the queue
// since, prev its place before; listed is the enqueue sequence number
// when the sync's list was read (0 when unknown: every enqueue is
// taken). The sync takes the enqueues it read; one of a later update,
// or a resync after the list, is still owed.
func (r *syncRetry) synced(prev *syncRetry, k k8sService, listed uint64) {
	if prev != nil && prev != r {
		r.enqueuedRV, r.resyncSeq = prev.enqueuedRV, prev.resyncSeq
	}
	r.syncedRV = resourceVersion(k)
	if listed == 0 || r.resyncSeq <= listed {
		r.resyncSeq = 0
	}
	r.enqueued = r.resyncSeq != 0 || (r.syncedRV != 0 && r.enqueuedRV > r.syncedRV)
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

// skipSync is whether the work queue of the L4 controller ctrl ("|ilb"
// or "|netlb") leaves the Service key (cluster/namespace/name) unsynced
// at now: the queue forgot it (its last sync succeeded, #2683, or failed
// with a user error, #2587) or its rate-limited retry is not due, and no
// enqueue (an update its handlers take, or a resync) has added it since.
// A Service never synced is not skipped (the informer's add). A Service
// of the service controller's ("") is synced at each pass, as before.
func (l *gkeServiceLBs) skipSync(key, ctrl string, now time.Time) bool {
	if ctrl == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.retries[key+ctrl]
	if r == nil || r.enqueued {
		return false
	}
	return r.forgotten || r.due.After(now)
}

// queued is s, the Service of the cluster nn (settings c), as the loop's
// pass at now hands it to gkelb's Sync: Skip, with what its last sync
// held, when its controller's work queue does not sync it now.
func (l *gkeServiceLBs) queued(nn gke.NodeNetwork, c gkelb.Cluster, s gkelb.Service, now time.Time) gkelb.Service {
	key := nn.Cluster + "/" + s.Key()
	if l.skipSync(key, l4Controller(gkelb.ModeOf(c, s)), now) {
		s.Skip = true
		l.mu.Lock()
		s.Held = l.held[key]
		l.mu.Unlock()
	}
	return s
}

// keepHeld keeps what the sync of the Service key (namespace/name) of
// the cluster nn held, which a pass that skips it keeps.
func (l *gkeServiceLBs) keepHeld(nn gke.NodeNetwork, key string, res gkelb.Result) {
	l.mu.Lock()
	l.held[nn.Cluster+"/"+key] = res.Held
	l.mu.Unlock()
}

// restartQueuesLocked empties the cluster's L4 work queues, as a restart
// of its controllers does: each Service is synced at the next pass, as
// the informers' first list adds it. With mu held.
func (l *gkeServiceLBs) restartQueuesLocked(clusterName string) {
	for k := range l.retries {
		if strings.HasPrefix(k, clusterName+"/") && (strings.HasSuffix(k, "|ilb") || strings.HasSuffix(k, "|netlb")) {
			delete(l.retries, k)
		}
	}
	for k := range l.queueLimits {
		if strings.HasPrefix(k, clusterName+"/") {
			delete(l.queueLimits, k)
		}
	}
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
	prev := r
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
	r.synced(prev, k, l.listed[nn.Cluster])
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
