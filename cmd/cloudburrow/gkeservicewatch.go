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
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// Each cluster's Service watch (#2438). ingress-gce's L4 controllers see
// a Service's changes through an informer, which watches the Services:
// each update reaches their update handler, whose needsUpdate records the
// change's Event. The load balancer loop reads the Services every few
// seconds, which would see two updates between two reads as one, so a
// watch per cluster delivers each update, as the informer does, and its
// change's Event is recorded as it arrives.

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
}

// watchServices lists the cluster's Services and watches them from the
// list, again after each watch ends, until ctx ends. A cluster being
// deleted fails its list until the loop sees it gone (a sync, a few
// seconds), so a failing list is logged only once it has failed for ten
// tries in a row.
func (l *gkeServiceLBs) watchServices(ctx context.Context, kc serviceWatcher, nn gke.NodeNetwork) {
	failed := 0
	for ctx.Err() == nil {
		rv, err := l.relist(ctx, kc, nn)
		if err == nil {
			failed = 0
			err = l.follow(ctx, kc, nn, rv)
		} else {
			failed++
		}
		if err != nil && ctx.Err() == nil && !errors.Is(err, io.EOF) && (failed == 0 || failed >= 10) {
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
// returns the list's resourceVersion to watch from. A Service that changed
// since it was last seen records its change.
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
	l.mu.Unlock()
	return list.Metadata.ResourceVersion, nil
}

// follow reads the watch from rv until it ends: nil when the API server
// closed it, an error for an ERROR event (such as 410 Gone).
func (l *gkeServiceLBs) follow(ctx context.Context, kc serviceWatcher, nn gke.NodeNetwork, rv string) error {
	r, err := kc.WatchServices(ctx, nn.Kind, rv)
	if err != nil {
		return err
	}
	defer r.Close()
	dec := json.NewDecoder(r)
	for {
		var ev struct {
			Type   string
			Object json.RawMessage
		}
		if err := dec.Decode(&ev); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		switch ev.Type {
		case "ADDED", "MODIFIED":
			var k k8sService
			if err := json.Unmarshal(ev.Object, &k); err != nil {
				return err
			}
			l.observe(ctx, kc, nn, k)
		case "DELETED":
			var k k8sService
			if err := json.Unmarshal(ev.Object, &k); err != nil {
				return err
			}
			l.mu.Lock()
			delete(l.seen, nn.Cluster+"/"+k.key())
			l.mu.Unlock()
		case "ERROR":
			return fmt.Errorf("the watch ended: %s", ev.Object)
		}
	}
}

// observe takes one read of a Service: a change from the read before
// records ingress-gce's Event for it. The same resourceVersion is the same
// object (an informer's resync hands its handler one object twice), so it
// is no change.
func (l *gkeServiceLBs) observe(ctx context.Context, kc serviceEvents, nn gke.NodeNetwork, k k8sService) {
	key := nn.Cluster + "/" + k.key()
	l.mu.Lock()
	prev, ok := l.seen[key]
	l.seen[key] = k
	c, known := l.clusters[nn.Cluster]
	l.mu.Unlock()
	if !ok || !known || (k.Metadata.ResourceVersion != "" && prev.Metadata.ResourceVersion == k.Metadata.ResourceVersion) {
		return
	}
	if e, ok := changeEvent(c, prev, k); ok {
		l.recordEvent(ctx, kc, nn, k, "changed: "+e.reason+" "+e.message, e)
	}
}
