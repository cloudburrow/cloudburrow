package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// svcWatch is one cluster's running watch.
type svcWatch struct {
	kind   string
	cancel context.CancelFunc
	done   chan struct{}
}

// watch starts the cluster's Service watch unless it runs.
func (l *gkeServiceLBs) watch(ctx context.Context, kc serviceWatcher, nn gke.NodeNetwork) {
	if w := l.watches[nn.Cluster]; w != nil {
		if w.kind == nn.Kind {
			return
		}
		l.unwatch(nn.Cluster)
	}
	ctx, cancel := context.WithCancel(ctx)
	w := &svcWatch{kind: nn.Kind, cancel: cancel, done: make(chan struct{})}
	l.watches[nn.Cluster] = w
	go func() {
		defer close(w.done)
		l.watchServices(ctx, kc, nn)
	}()
}

// unwatch ends the cluster's watch and forgets its Services.
func (l *gkeServiceLBs) unwatch(clusterName string) {
	if w := l.watches[clusterName]; w != nil {
		w.cancel()
		<-w.done
		delete(l.watches, clusterName)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.clusters, clusterName)
	for k := range l.seen {
		if strings.HasPrefix(k, clusterName+"/") {
			delete(l.seen, k)
		}
	}
	for k := range l.added {
		if strings.HasPrefix(k, clusterName+"/") {
			delete(l.added, k)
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
func (l *gkeServiceLBs) watchServices(ctx context.Context, kc serviceWatcher, nn gke.NodeNetwork) {
	failed := 0
	rv, listed := "", false
	for ctx.Err() == nil {
		var err error
		if !listed {
			if rv, err = l.relist(ctx, kc, nn); err == nil {
				failed, listed = 0, true
			} else {
				failed++
			}
		}
		if listed {
			start := time.Now()
			var n int
			rv, n, err = l.follow(ctx, kc, nn, rv)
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
			delete(l.seen, k)
		}
	}
	for k := range l.added {
		if strings.HasPrefix(k, nn.Cluster+"/") && !live[k] {
			delete(l.added, k)
		}
	}
	l.mu.Unlock()
	return list.Metadata.ResourceVersion, nil
}

// follow reads the watch from rv until it ends, and returns the last
// resourceVersion it delivered (rv for none) and how many events it
// delivered: a nil error when the API server closed it, an error for an
// ERROR event (such as 410 Gone).
func (l *gkeServiceLBs) follow(ctx context.Context, kc serviceWatcher, nn gke.NodeNetwork, rv string) (string, int, error) {
	r, err := kc.WatchServices(ctx, nn.Kind, rv)
	if err != nil {
		return rv, 0, err
	}
	defer r.Close()
	dec := json.NewDecoder(r)
	n := 0
	for {
		var ev struct {
			Type   string
			Object json.RawMessage
		}
		if err := dec.Decode(&ev); err != nil {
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
			key := nn.Cluster + "/" + k.key()
			l.mu.Lock()
			delete(l.seen, key)
			delete(l.added, key)
			l.mu.Unlock()
		}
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
	for _, e := range changeEvents(c, prev, k) {
		l.recordEvent(ctx, kc, nn, k, "changed: "+e.reason+" "+e.message, e)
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
	for i, e := range addEvents(c, k) {
		l.recordEvent(ctx, kc, nn, k, fmt.Sprintf("added %s %d", k.Metadata.UID, i), e)
	}
}
