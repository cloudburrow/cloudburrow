package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/gkelb"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// calls2683 is a Compute Engine API that records the calls the load
// balancer syncs make, and fails those fail picks.
type calls2683 struct {
	gkelb.API
	mu    sync.Mutex
	calls []string
	fail  func(method, path string) error
}

func (c *calls2683) Call(method, project, path string, query map[string][]string, body map[string]any) (map[string]any, error) {
	c.mu.Lock()
	c.calls = append(c.calls, method+" "+path)
	fail := c.fail
	c.mu.Unlock()
	if fail != nil {
		if err := fail(method, path); err != nil {
			return nil, err
		}
	}
	return c.API.Call(method, project, path, query, body)
}

// take returns and clears the calls: all, and the writes (any call but a
// read: GET, listNetworkEndpoints, listInstances).
func (c *calls2683) take() (all, writes []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	all, c.calls = c.calls, nil
	for _, s := range all {
		if !strings.HasPrefix(s, "GET ") && !strings.HasSuffix(s, "/listNetworkEndpoints") && !strings.HasSuffix(s, "/listInstances") {
			writes = append(writes, s)
		}
	}
	return all, writes
}

// lbFixture2683 is a Compute Engine API with a network, a subnetwork and
// a cluster's two nodes, for gkelb's Reconciler.
func lbFixture2683(t *testing.T) (*calls2683, gkelb.Cluster, []gkelb.Node) {
	t.Helper()
	s, err := compute.New(compute.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Stop(context.Background()) })
	const nw, sub = "projects/proj/global/networks/vpc", "projects/proj/regions/us-central1/subnetworks/sub"
	for _, c := range []struct {
		path string
		body map[string]any
	}{
		{"global/networks", map[string]any{"name": "vpc", "autoCreateSubnetworks": false}},
		{"regions/us-central1/subnetworks", map[string]any{"name": "sub", "network": nw, "ipCidrRange": "10.0.0.0/24"}},
	} {
		if _, err := s.Call("POST", "proj", c.path, nil, c.body); err != nil {
			t.Fatalf("POST %s: %v", c.path, err)
		}
	}
	const cl = "projects/proj/locations/us-central1/clusters/c"
	tags := []string{"gke-c-12345678-node"}
	if st := s.SetGKENodes([]compute.GKENode{
		{Name: "gke-c-pool-1", Project: "proj", Zone: "us-central1-a", Network: nw, Subnetwork: sub, Cluster: cl, Pool: "pool", Tags: tags},
		{Name: "gke-c-pool-2", Project: "proj", Zone: "us-central1-b", Network: nw, Subnetwork: sub, Cluster: cl, Pool: "pool", Tags: tags},
	}); len(st) != 2 {
		t.Fatalf("nodes %v", st)
	}
	c := gkelb.Cluster{Project: "proj", Region: "us-central1", ClusterID: "0123abcd4567ef89", KubeSystemUID: "kubesystem-uid1",
		Network: nw, Subnetwork: sub, NodeTag: tags[0], Subsetting: true, Version: "1.36.4-gke.0"}
	return &calls2683{API: s}, c, []gkelb.Node{{Name: "gke-c-pool-1", Zone: "us-central1-a"}, {Name: "gke-c-pool-2", Zone: "us-central1-b"}}
}

// queue2683 runs the loop's passes over one cluster's Services as
// syncCluster does, on gkelb's Reconciler: each pass hands each Service
// to Sync unless its work queue skips it, and records each sync's
// outcome on the queue.
type queue2683 struct {
	t     *testing.T
	l     *gkeServiceLBs
	f     *fakeServiceWatcher
	r     *gkelb.Reconciler
	nn    gke.NodeNetwork
	c     gkelb.Cluster
	nodes []gkelb.Node
	made  []string
}

// pass is one of the loop's passes at now over ks; it returns the
// Services it synced (by namespace/name) and their results.
func (q *queue2683) pass(now time.Time, ks ...k8sService) map[string]gkelb.Result {
	ctx := context.Background()
	q.l.mu.Lock()
	q.l.listed[q.nn.Cluster] = max(q.l.enqueueSeq, 1)
	q.l.mu.Unlock()
	var svcs []gkelb.Service
	byKey := map[string]k8sService{}
	for _, k := range ks {
		q.l.add(ctx, q.f, q.nn, q.c, k)
		byKey[k.key()] = k
		svcs = append(svcs, q.l.queued(q.nn, q.c, lbServiceOf(k), now))
	}
	res, holding, _ := q.r.Sync(q.c, q.nodes, svcs, q.made)
	q.made = holding
	synced := map[string]gkelb.Result{}
	for key, rs := range res {
		if rs.Skipped {
			continue
		}
		synced[key] = rs
		q.l.keepHeld(q.nn, key, rs)
		if rs.Err != nil {
			q.l.failedSync(ctx, q.f, q.nn, byKey[key], rs.Mode, rs.Err, now)
			continue
		}
		q.l.ensured(ctx, q.f, q.nn, byKey[key], rs.Mode)
	}
	return synced
}

func newQueue2683(t *testing.T) (*queue2683, *calls2683) {
	api, c, nodes := lbFixture2683(t)
	l := newGKEServiceLBs(nil, nil, "")
	nn := gke.NodeNetwork{Cluster: "projects/proj/locations/us-central1/clusters/c", Kind: "cloudburrow-gke-c"}
	l.clusters[nn.Cluster] = c
	return &queue2683{t: t, l: l, f: &fakeServiceWatcher{}, r: &gkelb.Reconciler{API: api}, nn: nn, c: c, nodes: nodes}, api
}

// successes2683 is how many SyncLoadBalancerSuccessful Events f counts.
func successes2683(f *fakeServiceWatcher) int {
	n := 0
	for _, e := range f.recorded() {
		if e.Reason == "SyncLoadBalancerSuccessful" {
			n = max(n, e.Count)
		}
	}
	return n
}

// #2683: a Service of an L4 controller whose sync succeeded is synced
// again only when enqueued, as ingress-gce's work queue forgets it
// (pkg/utils/taskqueue.go runInternal, v1.44.2): the loop's passes, 3 s
// apart for ten minutes, make no Compute Engine call for it; the
// informer's resync syncs it, and that sync writes no forwarding rule,
// backend service, health check or firewall rule, only the address
// manager's hold and release; a forwarding rule deleted by hand is not
// made again until an update the handlers take enqueues the Service.
func TestGKESyncedServiceWaitsForItsEnqueue2683(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		k    k8sService
	}{
		{"internal", svc2492(ilbSvc2442("web", "u1", "10", "", ""))},
		{"external", svc2492(rbsSvc2492("10", "", false))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, api := newQueue2683(t)
			k := tc.k
			now := t2496
			if got := q.pass(now, k); len(got) != 1 || got[k.key()].Err != nil {
				t.Fatalf("the first pass synced %+v", got)
			}
			rule := q.pass(now, k) // nothing: the first pass's result
			if len(rule) != 0 {
				t.Fatalf("a second pass synced %+v", rule)
			}
			if successes2683(q.f) != 1 {
				t.Fatalf("Events %+v, want one SyncLoadBalancerSuccessful", q.f.recorded())
			}
			api.take()
			// Ten minutes of passes, 3 s apart, short of the resync.
			for i := 1; i < 200; i++ {
				now = t2496.Add(time.Duration(i) * 3 * time.Second)
				if got := q.pass(now, k); len(got) != 0 {
					t.Fatalf("pass %d synced %+v without an enqueue", i, got)
				}
			}
			all, writes := api.take()
			if len(writes) != 0 {
				t.Fatalf("the passes wrote %v", writes)
			}
			for _, c := range all {
				if !strings.Contains(c, "/networkEndpointGroups/") && !strings.Contains(c, "/instanceGroups/") {
					t.Fatalf("the passes called %s: only the groups follow the nodes", c)
				}
			}
			// The informer's resync: old and new are one object.
			q.l.deliver(ctx, q.f, q.nn, k, handle(q.c, &k, k))
			now = now.Add(3 * time.Second)
			res := q.pass(now, k)
			if len(res) != 1 {
				t.Fatalf("the resync's pass synced %+v", res)
			}
			_, writes = api.take()
			for _, w := range writes {
				if !strings.Contains(w, "/addresses") {
					t.Errorf("the resync's sync of an unchanged Service wrote %s", w)
				}
			}
			if successes2683(q.f) != 2 {
				t.Fatalf("Events %+v, want the resync's SyncLoadBalancerSuccessful", q.f.recorded())
			}
			if got := q.pass(now.Add(3*time.Second), k); len(got) != 0 {
				t.Fatalf("the pass after the resync synced %+v", got)
			}
			// The forwarding rule deleted by hand stays deleted ...
			rel := res[k.key()].Rule
			if _, err := q.r.API.Call(http.MethodDelete, "proj", strings.TrimPrefix(rel, "projects/proj/"), nil, nil); err != nil {
				t.Fatalf("delete %s: %v", rel, err)
			}
			for i := 2; i < 10; i++ {
				if got := q.pass(now.Add(time.Duration(i)*3*time.Second), k); len(got) != 0 {
					t.Fatalf("synced %+v after the rule's deletion, without an enqueue", got)
				}
			}
			if _, err := q.r.API.Call(http.MethodGet, "proj", strings.TrimPrefix(rel, "projects/proj/"), nil, nil); err == nil {
				t.Fatalf("%s was made again without an enqueue", rel)
			}
			// ... until an update the handlers take (an annotation).
			upd := k
			upd.Metadata.ResourceVersion = "11"
			upd.Metadata.Annotations = map[string]string{"example.com/x": "1"}
			for a, v := range k.Metadata.Annotations {
				upd.Metadata.Annotations[a] = v
			}
			h := handle(q.c, &k, upd)
			if !h.ilb && !h.netLB {
				t.Fatal("the annotation's update enqueues nothing")
			}
			q.l.deliver(ctx, q.f, q.nn, upd, h)
			if got := q.pass(now.Add(time.Minute), upd); len(got) != 1 || got[k.key()].Err != nil {
				t.Fatalf("the update's pass synced %+v", got)
			}
			if _, err := q.r.API.Call(http.MethodGet, "proj", strings.TrimPrefix(rel, "projects/proj/"), nil, nil); err != nil {
				t.Fatalf("%s not made again at the enqueue: %v", rel, err)
			}
			// A change of the cluster's load balancer settings restarts the
			// controllers: every Service is synced again.
			q.c.Version = "1.36.5-gke.0"
			q.l.mu.Lock()
			q.l.restartQueuesLocked(q.nn.Cluster)
			q.l.mu.Unlock()
			if got := q.pass(now.Add(2*time.Minute), upd); len(got) != 1 {
				t.Fatalf("the restart's pass synced %+v", got)
			}
		})
	}
}

// #2683: a sync that fails is retried on the work queue's backoff (5 ms
// doubled), not at each pass: through gkelb's Reconciler, the passes 3 s
// apart sync the Service less and less often while the error lasts, and
// once a retry succeeds, not at all.
func TestGKEFailedSyncRetriesWithBackoff2683(t *testing.T) {
	q, api := newQueue2683(t)
	k := svc2492(rbsSvc2492("10", "", false))
	var mu sync.Mutex
	failing := true
	api.fail = func(method, path string) error {
		mu.Lock()
		defer mu.Unlock()
		if failing && method == http.MethodGet && strings.Contains(path, "/backendServices/") {
			return &statusErr2503{503, "backendError", "backend unavailable"}
		}
		return nil
	}
	var syncs []int
	for i := 0; i < 300; i++ {
		if i == 100 {
			mu.Lock()
			failing = false
			mu.Unlock()
		}
		res := q.pass(t2496.Add(time.Duration(i)*3*time.Second), k)
		if len(res) == 0 {
			continue
		}
		syncs = append(syncs, i)
		if err := res[k.key()].Err; (err != nil) != (i < 100) {
			t.Fatalf("pass %d: %v", i, err)
		}
	}
	// The retries are due 5 ms·(2^n−1) after the first failure (each
	// pass replays those due since the one before, #2496), so the passes
	// that sync are 0, 1, 2, 4, 7, 14, 28, 55: the gaps double. The error
	// ends at pass 100; the retry due at 328 s (pass 110) succeeds, and is
	// the last sync.
	want := "[0 1 2 4 7 14 28 55 110]"
	if got := fmt.Sprint(syncs); got != want {
		t.Fatalf("passes that synced %s, want %s", got, want)
	}
	if r := q.l.retries[q.nn.Cluster+"/"+k.key()+"|netlb"]; r == nil || !r.forgotten || r.failures != 0 {
		t.Fatalf("the queue after the success %+v, want the Service forgotten", r)
	}
}
