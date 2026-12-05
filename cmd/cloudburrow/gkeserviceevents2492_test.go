package main

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/gkelb"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// rbsSvc2492 is a backend service based external LoadBalancer Service's
// JSON at rv, with the finalizers fins (`"a","b"`) and, when class, GKE's
// external class and the internal type annotation (a conflict).
func rbsSvc2492(rv, fins string, class bool) string {
	ann, cls := `"cloud.google.com/l4-rbs":"enabled"`, ""
	if class {
		ann, cls = `"networking.gke.io/load-balancer-type":"Internal"`, `"loadBalancerClass":"networking.gke.io/l4-regional-external",`
	}
	return `{"metadata":{"name":"web","namespace":"default","uid":"u1","resourceVersion":"` + rv + `","finalizers":[` + fins + `],
		"annotations":{` + ann + `}},
		"spec":{` + cls + `"type":"LoadBalancer","externalTrafficPolicy":"Cluster","sessionAffinity":"None",
		"ports":[{"name":"t","protocol":"TCP","port":80,"targetPort":8080,"nodePort":31234}]}}`
}

// svc2492 is the Service of the JSON js.
func svc2492(js string) k8sService {
	var k k8sService
	if err := json.Unmarshal([]byte(js), &k); err != nil {
		panic(err)
	}
	return k
}

func reasons(es []gkeEvent) []string {
	var out []string
	for _, e := range es {
		out = append(out, e.reason)
	}
	return out
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// warnL4FinalizerRemoved (l4lbcommon.go): an update that removes one of
// the L4 finalizers from a Service not being deleted records
// UnexpectedlyRemovedFinalizer, once from each controller that runs its
// update handler on the Service (the internal one with GKE subsetting,
// the external one always); a Service being deleted records none (#2492).
func TestGKEServiceUnexpectedlyRemovedFinalizer2492(t *testing.T) {
	plain := gkelb.Cluster{Version: "1.35.1-gke.1"}
	sub := gkelb.Cluster{Version: "1.35.1-gke.1", Subsetting: true}
	with := svc2492(rbsSvc2492("10", `"gke.networking.io/l4-netlb-v2"`, false))
	without := svc2492(rbsSvc2492("11", ``, false))
	h := handle(plain, &with, without)
	// The removal alone is no difference needsUpdate compares, and the
	// Service still wants its load balancer: no sync.
	if !sameStrings(reasons(h.events), []string{"UnexpectedlyRemovedFinalizer"}) || h.netLB || h.ilb {
		t.Fatalf("handled %+v, want the external controller's warning alone", h)
	}
	if e := h.events[0]; e.typ != "Warning" || e.component != gkeLBController ||
		e.message != "Finalizer gke.networking.io/l4-netlb-v2 was unexpectedly removed from the service." {
		t.Errorf("event %+v", e)
	}
	if got := reasons(handle(sub, &with, without).events); !sameStrings(got, []string{"UnexpectedlyRemovedFinalizer", "UnexpectedlyRemovedFinalizer"}) {
		t.Errorf("with GKE subsetting: %v, want both controllers' warnings", got)
	}
	// The service controller's finalizer, from a legacy load balancer's
	// Service: the external controller warns although it is not backend
	// service based.
	legacy := svc2492(`{"metadata":{"name":"old","namespace":"default","uid":"u2","resourceVersion":"5",
		"finalizers":["service.kubernetes.io/load-balancer-cleanup"]},"spec":{"type":"LoadBalancer"}}`)
	gone := legacy
	gone.Metadata.Finalizers, gone.Metadata.ResourceVersion = nil, "6"
	if h := handle(plain, &legacy, gone); !sameStrings(reasons(h.events), []string{"UnexpectedlyRemovedFinalizer"}) || h.netLB || h.ilb {
		t.Errorf("legacy: %+v, want one warning and no sync", h)
	}
	deleting := without
	deleting.Metadata.DeletionTimestamp = "2026-12-03T00:00:00Z"
	for _, e := range handle(sub, &with, deleting).events {
		if e.reason == "UnexpectedlyRemovedFinalizer" {
			t.Errorf("a Service being deleted: %+v", e)
		}
	}
	// No old Service (the add handler): no warning.
	if got := reasons(handle(sub, nil, without).events); !sameStrings(got, []string{"ADD"}) {
		t.Errorf("add: %v, want ADD alone", got)
	}
}

// The external controller's shouldProcessService warns of a Service of
// its class with the internal type annotation each time it runs: in the
// add handler (before ADD), each update and each resync (#2492). A
// Service of the internal class, or with no class, records none.
func TestGKEServiceConflictingConfiguration2492(t *testing.T) {
	c := gkelb.Cluster{Version: "1.35.1-gke.1", Subsetting: true}
	k := svc2492(rbsSvc2492("10", ``, true))
	add := handle(c, nil, k)
	if !sameStrings(reasons(add.events), []string{"ConflictingConfiguration", "ADD"}) || !add.netLB || add.ilb {
		t.Fatalf("add: %+v", add)
	}
	if e := add.events[0]; e.typ != "Warning" || e.component != gkeLBController ||
		e.message != `loadBalancerClass conflicts with networking.gke.io/load-balancer-type: "Internal" annotation. External LoadBalancer Service provisioned.` {
		t.Errorf("event %+v", e)
	}
	// A resync: the same object as old and new.
	if h := handle(c, &k, k); !sameStrings(reasons(h.events), []string{"ConflictingConfiguration"}) || !h.netLB {
		t.Errorf("resync: %+v, want the warning and a sync", h)
	}
	// An update with no difference the controller compares (a status
	// change): the warning, no sync.
	st := k
	st.Metadata.ResourceVersion = "11"
	if h := handle(c, &k, st); !sameStrings(reasons(h.events), []string{"ConflictingConfiguration"}) || h.netLB {
		t.Errorf("status update: %+v, want the warning alone", h)
	}
	// The type annotation's value is compared as is.
	lower := k
	lower.Metadata.Annotations = map[string]string{"networking.gke.io/load-balancer-type": "internal"}
	if got := reasons(handle(c, nil, lower).events); !sameStrings(got, []string{"ADD"}) {
		t.Errorf("lowercase internal: %v", got)
	}
	noClass := svc2492(rbsSvc2492("10", ``, false))
	noClass.Metadata.Annotations["networking.gke.io/load-balancer-type"] = "Internal"
	for _, e := range handle(c, nil, noClass).events {
		if e.reason == "ConflictingConfiguration" {
			t.Errorf("no class: %+v", e)
		}
	}
}

// Each sync a controller enqueued records SyncLoadBalancerSuccessful
// (#2492): the add's, an update's, and each resync's, however many
// enqueues came between two syncs; the repeat counts the same Event, as
// client-go's EventCorrelator does.
func TestGKEServiceSyncLoadBalancerSuccessfulEachSync2492(t *testing.T) {
	defer func(p time.Duration) { gkeResyncPeriod = p }(gkeResyncPeriod)
	gkeResyncPeriod = 300 * time.Millisecond
	svc := rbsSvc2492("10", `"gke.networking.io/l4-netlb-v2"`, false)
	f := &fakeServiceWatcher{lists: []string{`{"metadata":{"resourceVersion":"10"},"items":[` + svc + `]}`}}
	l := newGKEServiceLBs(nil, nil, "")
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	c := gkelb.Cluster{Version: "1.35.1-gke.1"}
	l.clusters[nn.Cluster] = c
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	k := svc2492(svc)
	w := l.watch(ctx, f, nn)
	<-w.listed
	got := waitEvents(f, 1)
	if len(got) != 1 || got[0].Reason != "ADD" {
		t.Fatalf("events %+v, want ADD", got)
	}
	l.ensured(ctx, f, nn, k, gkelb.ModeNetLBRBS)
	l.ensured(ctx, f, nn, k, gkelb.ModeNetLBRBS) // nothing enqueued since
	got = f.recorded()
	if len(got) != 2 || got[1].Reason != "SyncLoadBalancerSuccessful" || got[1].Message != "Successfully ensured IPv4 External LoadBalancer resources" ||
		got[1].Count != 1 || got[1].Event == "" {
		t.Fatalf("events %+v, want one SyncLoadBalancerSuccessful", got)
	}
	// The resync enqueues the Service again; two resyncs before a sync
	// are one sync.
	time.Sleep(2*gkeResyncPeriod + 100*time.Millisecond)
	l.ensured(ctx, f, nn, k, gkelb.ModeNetLBRBS)
	l.unwatch(nn.Cluster)
	got = f.recorded()
	if len(got) != 3 {
		t.Fatalf("events %+v, want a second sync's Event", got)
	}
	if e := got[2]; e.Reason != "SyncLoadBalancerSuccessful" || e.Count != 2 || e.Event != got[1].Event {
		t.Errorf("repeat %+v, want count 2 of Event %s", e, got[1].Event)
	}
}

// A failed sync leaves the Service enqueued, so its retry's success
// records the Event; a Service that no longer wants its load balancer
// is not synced to success.
func TestGKEServiceSyncAfterFailure2492(t *testing.T) {
	l := newGKEServiceLBs(nil, nil, "")
	f := &fakeServiceWatcher{}
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	k := svc2492(ilbSvc2442("ilb", "u1", "10", "", ""))
	l.deliver(context.Background(), f, nn, k, handled{ilb: true})
	// The external controller's sync is not the internal one's.
	l.ensured(context.Background(), f, nn, k, gkelb.ModeNetLBRBS)
	if got := f.recorded(); len(got) != 0 {
		t.Fatalf("events %+v, want none", got)
	}
	l.ensured(context.Background(), f, nn, k, gkelb.ModeILBSubsetting)
	if got := f.recorded(); len(got) != 1 || got[0].Message != "Successfully ensured IPv4 load balancer resources" {
		t.Fatalf("events %+v", got)
	}
}

// failingPatches fails every repeat's patch (an Event gone, past its time
// to live).
type failingPatches struct{ fakeServiceWatcher }

func (f *failingPatches) CreateServiceEvent(ctx context.Context, kind string, e cluster.ServiceEvent) error {
	if e.Count > 1 && !e.Create {
		return errors.New(`events "web.1" not found`)
	}
	return f.fakeServiceWatcher.CreateServiceEvent(ctx, kind, e)
}

// A repeat of an Event recorded on the Service counts it: the same name,
// count 2; a different message is another Event. A repeat whose Event is
// gone is created again with its name and count, as client-go's
// recordEvent does when its patch finds NotFound (#2496).
func TestGKEServiceEventCount2492(t *testing.T) {
	l := newGKEServiceLBs(nil, nil, "")
	f := &fakeServiceWatcher{}
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	k := svc2492(rbsSvc2492("10", ``, true))
	ctx := context.Background()
	l.occur(ctx, f, nn, k, conflictingConfiguration)
	l.occur(ctx, f, nn, k, conflictingConfiguration)
	l.occur(ctx, f, nn, k, gkeEvent{"Normal", "ADD", "default/web", gkeLBController})
	got := f.recorded()
	if len(got) != 3 || got[0].Count != 1 || got[1].Count != 2 || got[0].Event != got[1].Event || got[2].Count != 1 || got[2].Event == got[0].Event {
		t.Fatalf("events %+v", got)
	}
	g := &failingPatches{}
	l = newGKEServiceLBs(nil, nil, "")
	l.occur(ctx, g, nn, k, conflictingConfiguration)
	time.Sleep(time.Millisecond)
	l.occur(ctx, g, nn, k, conflictingConfiguration)
	got = g.recorded()
	if len(got) != 2 || got[1].Count != 2 || !got[1].Create || got[1].Event != got[0].Event || !got[1].First.Equal(got[0].First) {
		t.Fatalf("events %+v, want the repeat created again as count 2 of the same Event", got)
	}
}

// clusterAPI2493 is a cluster's API whose kube-system UID is known.
type clusterAPI2493 struct{ *fakeServiceWatcher }

func (clusterAPI2493) KubeSystemUID(context.Context, string) (string, error) { return "ks-uid", nil }

// A new cluster's Service watch starts when its API is up, before its
// create operation is DONE (#2493): startWatch keeps the cluster's
// settings and returns once the watch has listed, so a Service made and
// changed right after records its ADD and its change.
func TestGKEServiceWatchStartsWithCluster2493(t *testing.T) {
	first := rbsSvc2492("11", ``, false)
	second := rbsSvc2492("12", `"gke.networking.io/l4-netlb-v2"`, false)
	third := `{"metadata":{"name":"web","namespace":"default","uid":"u1","resourceVersion":"13","finalizers":["gke.networking.io/l4-netlb-v2"],
		"annotations":{"cloud.google.com/l4-rbs":"enabled"}},
		"spec":{"type":"LoadBalancer","externalTrafficPolicy":"Local","sessionAffinity":"None",
		"ports":[{"name":"t","protocol":"TCP","port":80,"targetPort":8080,"nodePort":31234}]}}`
	f := &fakeServiceWatcher{lists: []string{`{"metadata":{"resourceVersion":"10"},"items":[]}`},
		streams: []string{`{"type":"ADDED","object":` + first + "}\n" + `{"type":"MODIFIED","object":` + second + "}\n" +
			`{"type":"MODIFIED","object":` + third + "}\n"}}
	l := newGKEServiceLBs(nil, nil, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l.ctx = ctx
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x", ClusterID: "abc",
		MasterVersion: "1.35.1-gke.1"}
	l.startWatch(ctx, clusterAPI2493{f}, nn)
	l.mu.Lock()
	c, ok := l.clusters[nn.Cluster]
	l.mu.Unlock()
	if !ok || c.KubeSystemUID != "ks-uid" || c.ClusterID != "abc" {
		t.Fatalf("cluster settings %+v, %v", c, ok)
	}
	got := waitEvents(f, 2)
	time.Sleep(200 * time.Millisecond)
	got = f.recorded()
	l.unwatch(nn.Cluster)
	if len(got) != 2 || got[0].Reason != "ADD" || got[1].Reason != "ExternalTrafficPolicy" || got[1].Message != "Cluster -> Local" {
		t.Fatalf("events %+v, want ADD, then ExternalTrafficPolicy", got)
	}
	f.mu.Lock()
	rvs := append([]string(nil), f.rvs...)
	f.mu.Unlock()
	if len(rvs) == 0 || rvs[0] != "10" {
		t.Errorf("watched from %v, want the list's 10", rvs)
	}
}
