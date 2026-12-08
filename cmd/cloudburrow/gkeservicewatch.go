package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/gkelb"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// Each cluster's Service watch (#2438). ingress-gce's L4 controllers see
// a Service's changes through an informer, which watches the Services:
// each update reaches their update handler, whose needsUpdate records the
// change's Event. The load balancer loop reads the Services every few
// seconds, which would see two updates between two reads as one, so a
// watch per cluster delivers each update, as the informer does, and its
// change's Event is recorded as it arrives.
//
// The watch runs as client-go's Reflector (tools/cache/reflector.go,
// master, read 2026-12-03) runs the informer's (#2442): a watch the API
// server closes is opened again from the last resourceVersion it
// delivered, and only a watch that ends with an error (an ERROR event
// such as 410 Gone, or a "very short watch": under a second with no
// event) lists the Services again. A relist hands each listed Service to
// the update handler as a new object (controller.go's processDeltas, as
// an update; shared_informer.go's OnUpdate marks an unchanged
// resourceVersion a sync, which reaches the listener while it is
// syncing, and a listener with a resync period, as ingress-gce's
// Service informer has (--sync-period, 10 minutes), is syncing from its
// start and after each resync check that finds it due), so needsUpdate
// compares it with the stored one: equal but for TrafficDistribution, a
// pointer, which the internal controller compares by address.
//
// The informer resyncs every --sync-period (10 minutes, pkg/flags/
// flags.go; pkg/context/context.go gives the Service informer that
// resync period): each Service it holds reaches the update handlers as
// both old and new, and each controller enqueues one whose load
// balancer it keeps, so each sync records SyncLoadBalancerSuccessful
// again (#2492), which the Event recorder counts.
//
// The watch starts when a new cluster's API is up, before its create
// operation is DONE (#2493, startWatch), as ingress-gce's informer runs
// from the control plane's start, so a Service created and changed
// early gets its ADD and its change's Events.

// gkeResyncPeriod is ingress-gce's --sync-period.
var gkeResyncPeriod = 10 * time.Minute

// serviceEvents records a Service's Event.
type serviceEvents interface {
	CreateServiceEvent(ctx context.Context, kind string, e cluster.ServiceEvent) error
}

// serviceWatcher lists and watches a cluster's Services (*cluster.GKE).
type serviceWatcher interface {
	serviceEvents
	Get(ctx context.Context, kind, path string) ([]byte, error)
	WatchServices(ctx context.Context, kind, resourceVersion string) (io.ReadCloser, error)
}

// svcWatch is one cluster's running watch; listed is closed once its
// first list is done.
type svcWatch struct {
	kind   string
	cancel context.CancelFunc
	done   chan struct{}
	listed chan struct{}
}

// watch starts the cluster's Service watch unless it runs, and returns
// it.
func (l *gkeServiceLBs) watch(ctx context.Context, kc serviceWatcher, nn gke.NodeNetwork) *svcWatch {
	l.wmu.Lock()
	defer l.wmu.Unlock()
	if w := l.watches[nn.Cluster]; w != nil {
		if w.kind == nn.Kind {
			return w
		}
		l.unwatchLocked(nn.Cluster)
	}
	ctx, cancel := context.WithCancel(ctx)
	w := &svcWatch{kind: nn.Kind, cancel: cancel, done: make(chan struct{}), listed: make(chan struct{})}
	l.watches[nn.Cluster] = w
	go func() {
		defer close(w.done)
		l.watchServices(ctx, kc, nn, w.listed)
	}()
	return w
}

// startWatch starts a new cluster's Service watch when its API is up,
// before its create operation is DONE (#2493), and waits for its first
// list, so every Service made after the operation is DONE reaches the
// watch as an add and each of its changes as an update. A cluster whose
// API does not answer yet is left to the loop's first sync.
func (l *gkeServiceLBs) startWatch(ctx context.Context, kc gkeClusterAPI, nn gke.NodeNetwork) {
	if l.ctx == nil {
		return
	}
	uid, err := l.kubeSystemUID(ctx, kc, nn.Kind)
	if err != nil {
		return
	}
	l.mu.Lock()
	l.clusters[nn.Cluster] = gkelbClusterOf(nn, uid)
	l.mu.Unlock()
	w := l.watch(l.ctx, kc, nn)
	t := time.NewTimer(30 * time.Second)
	defer t.Stop()
	select {
	case <-w.listed:
	case <-ctx.Done():
	case <-t.C:
	}
}

// gkeClusterAPI is a cluster's API as the loop and the watch use it
// (*cluster.GKE).
type gkeClusterAPI interface {
	serviceWatcher
	KubeSystemUID(ctx context.Context, kind string) (string, error)
}

// kubeSystemUID is the kind cluster's kube-system UID, kept once read.
func (l *gkeServiceLBs) kubeSystemUID(ctx context.Context, kc gkeClusterAPI, kind string) (string, error) {
	l.wmu.Lock()
	uid := l.uids[kind]
	l.wmu.Unlock()
	if uid != "" {
		return uid, nil
	}
	uid, err := kc.KubeSystemUID(ctx, kind)
	if err != nil {
		return "", err
	}
	l.wmu.Lock()
	l.uids[kind] = uid
	l.wmu.Unlock()
	return uid, nil
}

// gkeClusterUp is gke.Options.ClusterUp: the new cluster's Service watch
// (#2493), once the load balancer loop runs.
func (s *computeService) gkeClusterUp(ctx context.Context, nn gke.NodeNetwork) {
	l := s.gkeLBs.Load()
	if l == nil || s.gke == nil || s.gke.kind == nil {
		return
	}
	l.startWatch(ctx, s.gke.kind, nn)
}

// unwatch ends the cluster's watch and forgets its Services.
func (l *gkeServiceLBs) unwatch(clusterName string) {
	l.wmu.Lock()
	defer l.wmu.Unlock()
	l.unwatchLocked(clusterName)
}

// unwatchLocked is unwatch, with wmu held.
func (l *gkeServiceLBs) unwatchLocked(clusterName string) {
	if w := l.watches[clusterName]; w != nil {
		w.cancel()
		<-w.done
		delete(l.watches, clusterName)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.clusters, clusterName)
	delete(l.listed, clusterName)
	l.forgetLocked(clusterName + "/")
}

// forgetLocked forgets what is kept of each Service whose key (cluster/
// namespace/name) is prefix or starts with it, a cluster's with
// "cluster/", with mu held.
func (l *gkeServiceLBs) forgetLocked(prefix string) {
	match := func(k string) bool {
		return k == prefix || strings.HasPrefix(k, prefix) && strings.HasSuffix(prefix, "/")
	}
	for k := range l.seen {
		if match(k) {
			delete(l.seen, k)
		}
	}
	for k := range l.added {
		if match(k) {
			delete(l.added, k)
		}
	}
	for k := range l.pending {
		if match(strings.TrimSuffix(strings.TrimSuffix(k, "|ilb"), "|netlb")) {
			delete(l.pending, k)
		}
	}
	for k := range l.retries {
		if match(strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(k, "|ilb"), "|netlb"), svcController)) {
			delete(l.retries, k)
		}
	}
	for k := range l.held {
		if match(k) {
			delete(l.held, k)
		}
	}
	// A recorder's correlator outlives the Services it recorded on (its
	// keys hold their UIDs): only a cluster's go with it.
	if strings.HasSuffix(prefix, "/") {
		for k := range l.correlators {
			if strings.HasPrefix(k, prefix) {
				delete(l.correlators, k)
			}
		}
		for k := range l.queueLimits {
			if strings.HasPrefix(k, prefix) {
				delete(l.queueLimits, k)
			}
		}
	}
}

// errShortWatch is client-go's VeryShortWatchError: the watch ended within
// a second with no event, which the Reflector takes as an error, so the
// Services are listed again.
var errShortWatch = errors.New("very short watch: unexpected watch close - watch lasted less than a second and no items received")

// watchServices lists the cluster's Services and watches them from the
// list until ctx ends: a watch that ends cleanly is opened again from the
// last resourceVersion it delivered, one that ends with an error lists
// again first, as client-go's Reflector does. A cluster being deleted
// fails its list until the loop sees it gone (a sync, a few seconds), so
// a failing list is logged only once it has failed for ten tries in a
// row.
func (l *gkeServiceLBs) watchServices(ctx context.Context, kc serviceWatcher, nn gke.NodeNetwork, first chan struct{}) {
	failed := 0
	rv, listed := "", false
	// The informer's resync, from its start (#2492).
	resync := time.NewTicker(gkeResyncPeriod)
	defer resync.Stop()
	for ctx.Err() == nil {
		var err error
		if !listed {
			if rv, err = l.relist(ctx, kc, nn); err == nil {
				failed, listed = 0, true
				if first != nil {
					close(first)
					first = nil
				}
			} else {
				failed++
			}
		}
		if listed {
			start := time.Now()
			var n int
			rv, n, err = l.follow(ctx, kc, nn, rv, resync.C)
			if err == nil && n == 0 && time.Since(start) < time.Second {
				err = errShortWatch
			}
			if err == nil {
				continue // the API server closed it: watch again from rv
			}
			listed = false
		}
		// A very short watch is logged by neither (client-go logs it
		// only verbosely); a deleted cluster's watch ends so until the
		// loop sees the cluster gone.
		if ctx.Err() == nil && !errors.Is(err, errShortWatch) && (failed == 0 || failed >= 10) {
			l.logf(nn.Cluster, "watching the Services: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Second):
		}
	}
}

// relist reads the cluster's Services, as an informer's list does, and
// returns the list's resourceVersion to watch from. Each listed Service
// reaches observe as a new read, as the informer's relist hands each to
// the update handler.
func (l *gkeServiceLBs) relist(ctx context.Context, kc serviceWatcher, nn gke.NodeNetwork) (string, error) {
	raw, err := kc.Get(ctx, nn.Kind, "/api/v1/services")
	if err != nil {
		return "", err
	}
	var list struct {
		Metadata struct{ ResourceVersion string }
		Items    []k8sService
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return "", err
	}
	live := map[string]bool{}
	for _, k := range list.Items {
		live[nn.Cluster+"/"+k.key()] = true
		l.observe(ctx, kc, nn, k)
	}
	l.mu.Lock()
	for k := range l.seen {
		if strings.HasPrefix(k, nn.Cluster+"/") && !live[k] {
			l.forgetLocked(k)
		}
	}
	for k := range l.added {
		if strings.HasPrefix(k, nn.Cluster+"/") && !live[k] {
			l.forgetLocked(k)
		}
	}
	l.mu.Unlock()
	return list.Metadata.ResourceVersion, nil
}

// follow reads the watch from rv until it ends, and returns the last
// resourceVersion it delivered (rv for none) and how many events it
// delivered: a nil error when the API server closed it, an error for an
// ERROR event (such as 410 Gone). Each tick of resync resyncs the
// Services, between two of the watch's events.
func (l *gkeServiceLBs) follow(ctx context.Context, kc serviceWatcher, nn gke.NodeNetwork, rv string, resync <-chan time.Time) (string, int, error) {
	r, err := kc.WatchServices(ctx, nn.Kind, rv)
	if err != nil {
		return rv, 0, err
	}
	defer r.Close()
	type watchEvent struct {
		Type   string
		Object json.RawMessage
	}
	type decoded struct {
		ev  watchEvent
		err error
	}
	events := make(chan decoded)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		dec := json.NewDecoder(r)
		for {
			var d decoded
			d.err = dec.Decode(&d.ev)
			select {
			case events <- d:
			case <-stop:
				return
			}
			if d.err != nil {
				return
			}
		}
	}()
	n := 0
	for {
		var d decoded
		select {
		case <-ctx.Done():
			return rv, n, ctx.Err()
		case <-resync:
			l.resync(ctx, kc, nn)
			continue
		case d = <-events:
		}
		ev := d.ev
		if err := d.err; err != nil {
			if errors.Is(err, io.EOF) {
				return rv, n, nil
			}
			return rv, n, err
		}
		n++
		var k k8sService
		switch ev.Type {
		case "ADDED", "MODIFIED", "DELETED", "BOOKMARK":
			if err := json.Unmarshal(ev.Object, &k); err != nil {
				return rv, n, err
			}
			if k.Metadata.ResourceVersion != "" {
				rv = k.Metadata.ResourceVersion
			}
		case "ERROR":
			return rv, n, fmt.Errorf("the watch ended: %s", ev.Object)
		}
		switch ev.Type {
		case "ADDED", "MODIFIED":
			l.observe(ctx, kc, nn, k)
		case "DELETED":
			l.mu.Lock()
			l.forgetLocked(nn.Cluster + "/" + k.key())
			l.mu.Unlock()
		}
	}
}

// resync is the informer's resync: each Service it holds reaches the
// handlers as both old and new (#2492).
func (l *gkeServiceLBs) resync(ctx context.Context, kc serviceEvents, nn gke.NodeNetwork) {
	l.mu.Lock()
	c, known := l.clusters[nn.Cluster]
	var svcs []k8sService
	for key, k := range l.seen {
		if strings.HasPrefix(key, nn.Cluster+"/") {
			svcs = append(svcs, k)
		}
	}
	l.mu.Unlock()
	if !known {
		return
	}
	sort.Slice(svcs, func(i, j int) bool { return svcs[i].key() < svcs[j].key() })
	for _, k := range svcs {
		l.deliver(ctx, kc, nn, k, handle(c, &k, k))
	}
}

// observe takes one read of a Service, as the informer hands it to the
// controllers' handlers: its first is their add (ADD, l.add), each later
// one their update, whose change from the read before records
// ingress-gce's Events for it. Every read is a new object, as each of
// the informer's is (a watch event's, or a relist's), so a relisted
// Service with trafficDistribution set records the internal
// controller's TrafficDistribution Event (#2442).
func (l *gkeServiceLBs) observe(ctx context.Context, kc serviceEvents, nn gke.NodeNetwork, k k8sService) {
	key := nn.Cluster + "/" + k.key()
	l.mu.Lock()
	prev, ok := l.seen[key]
	l.seen[key] = k
	c, known := l.clusters[nn.Cluster]
	l.mu.Unlock()
	if !known {
		return
	}
	if !ok {
		l.add(ctx, kc, nn, c, k)
		return
	}
	l.deliver(ctx, kc, nn, k, handle(c, &prev, k))
}

// deliver records the handlers' Events for the Service k, and marks it
// for a sync by each controller that enqueued it: the loop's next sync
// of its load balancer records SyncLoadBalancerSuccessful for each
// (#2492), as the controllers' queues sync a Service once for however
// many times it was enqueued meanwhile.
func (l *gkeServiceLBs) deliver(ctx context.Context, kc serviceEvents, nn gke.NodeNetwork, k k8sService, h handled) {
	key := nn.Cluster + "/" + k.key()
	l.mu.Lock()
	if h.ilb {
		l.pending[key+"|ilb"] = true
	}
	if h.netLB {
		l.pending[key+"|netlb"] = true
	}
	// A Service its work queue is retrying is synced again at once
	// (#2496), the service controller's too (#2511): the informer's
	// enqueue adds it to the queue while the rate-limited add waits.
	// An update a sync has read already adds nothing (#2587).
	l.enqueueSeq++
	for ctrl, on := range map[string]bool{"|ilb": h.ilb, "|netlb": h.netLB, svcController: h.svc} {
		if r := l.retries[key+ctrl]; on && r != nil {
			r.enqueue(k, h.resync, l.enqueueSeq)
		}
	}
	l.mu.Unlock()
	for _, e := range h.events {
		l.occur(ctx, kc, nn, k, e)
	}
}

// add handles the Service's first sighting once, by whichever of the
// watch and the loop sees it first: ingress-gce's L4 controllers' add
// handlers record ADD for a Service they take (addEvents).
func (l *gkeServiceLBs) add(ctx context.Context, kc serviceEvents, nn gke.NodeNetwork, c gkelb.Cluster, k k8sService) {
	key := nn.Cluster + "/" + k.key()
	l.mu.Lock()
	if l.added[key] == k.Metadata.UID {
		l.mu.Unlock()
		return
	}
	l.added[key] = k.Metadata.UID
	l.mu.Unlock()
	l.deliver(ctx, kc, nn, k, handle(c, nil, k))
}
