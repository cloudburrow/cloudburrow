package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/gkelb"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// ilbSvc2442 is an internal LoadBalancer Service's JSON at rv, with the
// extra annotations ann (",\"k\":\"v\"...") and trafficDistribution td
// ("" for none).
func ilbSvc2442(name, uid, rv, ann, td string) string {
	tdf := ""
	if td != "" {
		tdf = `,"trafficDistribution":"` + td + `"`
	}
	return `{"metadata":{"name":"` + name + `","namespace":"default","uid":"` + uid + `","resourceVersion":"` + rv + `",
		"annotations":{"networking.gke.io/load-balancer-type":"Internal"` + ann + `}},
		"spec":{"type":"LoadBalancer","externalTrafficPolicy":"Cluster","sessionAffinity":"None"` + tdf + `,
		"ports":[{"name":"t","protocol":"TCP","port":80,"targetPort":8080,"nodePort":31234}]}}`
}

// waitEvents waits up to 10 s for at least n Events.
func waitEvents(f *fakeServiceWatcher, n int) []cluster.ServiceEvent {
	var got []cluster.ServiceEvent
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if got = f.recorded(); len(got) >= n {
			break
		}
	}
	return got
}

// A watch that ends with an error (410 Gone) lists the Services again,
// and the relist hands each to the update handler as a new object, as
// client-go's Reflector and informer do (#2442): the internal
// controller's pointer comparison of TrafficDistribution records its
// Event for the Service that has it set, and nothing for the one without.
func TestGKEServiceWatchRelistTrafficDistribution2442(t *testing.T) {
	td := ilbSvc2442("td", "u1", "10", "", "PreferClose")
	plain := ilbSvc2442("plain", "u2", "10", "", "")
	list := `{"metadata":{"resourceVersion":"10"},"items":[` + td + `,` + plain + `]}`
	f := &fakeServiceWatcher{
		lists: []string{list, list},
		streams: []string{`{"type":"ERROR","object":{"kind":"Status","apiVersion":"v1","status":"Failure",` +
			`"message":"too old resource version: 10 (11)","reason":"Expired","code":410}}` + "\n"},
	}
	l := newGKEServiceLBs(nil, nil, "")
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	l.clusters[nn.Cluster] = gkelb.Cluster{Version: "1.35.1-gke.1", Subsetting: true}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l.watch(ctx, f, nn)
	got := waitEvents(f, 3)
	time.Sleep(300 * time.Millisecond)
	got = f.recorded()
	l.unwatch(nn.Cluster)
	if len(got) != 3 {
		t.Fatalf("events %+v, want two ADDs and one TrafficDistribution", got)
	}
	adds := map[string]bool{}
	for _, e := range got[:2] {
		if e.Reason != "ADD" || e.Message != "default/"+e.Name || e.Component != gkeLBController {
			t.Errorf("event %+v, want ADD", e)
		}
		adds[e.Name] = true
	}
	if !adds["td"] || !adds["plain"] {
		t.Errorf("ADDs %v, want td and plain", adds)
	}
	e := got[2]
	if e.Name != "td" || e.Reason != "TrafficDistribution" || e.Type != "Normal" || e.Component != gkeLBController {
		t.Fatalf("event %+v, want td's TrafficDistribution", e)
	}
	// The source prints the two *string fields with %v: two addresses,
	// which differ, as each read is a new object.
	old, cur, ok := strings.Cut(e.Message, " -> ")
	if !ok || !strings.HasPrefix(old, "0x") || !strings.HasPrefix(cur, "0x") || old == cur {
		t.Errorf("message %q, want two different addresses", e.Message)
	}
	f.mu.Lock()
	gets, rvs := f.gets, append([]string(nil), f.rvs...)
	f.mu.Unlock()
	if gets != 2 || len(rvs) < 2 || rvs[0] != "10" || rvs[1] != "10" {
		t.Errorf("listed %d times, watched from %v: want a relist after the 410, then a watch from its 10", gets, rvs)
	}
}

// A watch that ends within a second with no event is client-go's "very
// short watch", an error: the Services are listed again (#2442).
func TestGKEServiceWatchVeryShortWatchRelists2442(t *testing.T) {
	list := `{"metadata":{"resourceVersion":"10"},"items":[` + ilbSvc2442("plain", "u2", "10", "", "") + `]}`
	f := &fakeServiceWatcher{lists: []string{list}, streams: []string{""}}
	l := newGKEServiceLBs(nil, nil, "")
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	l.clusters[nn.Cluster] = gkelb.Cluster{Version: "1.35.1-gke.1", Subsetting: true}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l.watch(ctx, f, nn)
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		f.mu.Lock()
		n := f.gets
		f.mu.Unlock()
		if n >= 2 {
			break
		}
	}
	l.unwatch(nn.Cluster)
	f.mu.Lock()
	gets := f.gets
	f.mu.Unlock()
	if gets < 2 {
		t.Errorf("listed %d times, want a relist after the very short watch", gets)
	}
	// One ADD only: the relist's read is an update, not an add.
	if got := f.recorded(); len(got) != 1 || got[0].Reason != "ADD" {
		t.Errorf("events %+v, want one ADD", got)
	}
}

// A Service changed right after it is created records its ADD before its
// change's Event, as ingress-gce's add handler runs before its update
// handler (#2442): the ADD is the watch's, not the loop's next read.
func TestGKEServiceAddBeforeChange2442(t *testing.T) {
	v1 := ilbSvc2442("new", "u3", "11", "", "")
	v2 := ilbSvc2442("new", "u3", "12", `,"a":"b"`, "")
	f := &fakeServiceWatcher{
		lists:   []string{`{"metadata":{"resourceVersion":"10"},"items":[]}`},
		streams: []string{`{"type":"ADDED","object":` + v1 + "}\n" + `{"type":"MODIFIED","object":` + v2 + "}\n"},
	}
	l := newGKEServiceLBs(nil, nil, "")
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	c := gkelb.Cluster{Version: "1.35.1-gke.1", Subsetting: true}
	l.clusters[nn.Cluster] = c
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l.watch(ctx, f, nn)
	got := waitEvents(f, 2)
	time.Sleep(200 * time.Millisecond)
	// The loop's read of the same Service afterwards records no second
	// ADD.
	var k k8sService
	if err := json.Unmarshal([]byte(v2), &k); err != nil {
		t.Fatal(err)
	}
	l.add(ctx, f, nn, c, k)
	got = f.recorded()
	l.unwatch(nn.Cluster)
	if len(got) != 2 || got[0].Reason != "ADD" || got[0].Message != "default/new" || got[1].Reason != "Annotations" {
		t.Fatalf("events %+v, want ADD then Annotations", got)
	}
}

// The loop seeing a Service first records its ADD, and the watch's later
// first sighting records none; a recreated Service (a new UID) records
// its own (#2442).
func TestGKEServiceAddOnce2442(t *testing.T) {
	f := &fakeServiceWatcher{}
	l := newGKEServiceLBs(nil, nil, "")
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	c := gkelb.Cluster{Version: "1.35.1-gke.1", Subsetting: true}
	l.clusters[nn.Cluster] = c
	read := func(s string) k8sService {
		var k k8sService
		if err := json.Unmarshal([]byte(s), &k); err != nil {
			t.Fatal(err)
		}
		return k
	}
	ctx := context.Background()
	l.add(ctx, f, nn, c, read(ilbSvc2442("s", "u1", "5", "", "")))
	l.observe(ctx, f, nn, read(ilbSvc2442("s", "u1", "5", "", "")))
	l.add(ctx, f, nn, c, read(ilbSvc2442("s", "u2", "9", "", "")))
	got := f.recorded()
	if len(got) != 2 || got[0].Reason != "ADD" || got[0].UID != "u1" || got[1].Reason != "ADD" || got[1].UID != "u2" {
		t.Errorf("events %+v, want one ADD for u1 and one for u2", got)
	}
}

// ingress-gce's add handlers' ADD: which Services each controller takes
// on its informer's first sighting (#2442).
func TestGKEServiceAddEvents2442(t *testing.T) {
	read := func(s string) k8sService {
		var k k8sService
		if err := json.Unmarshal([]byte(s), &k); err != nil {
			t.Fatal(err)
		}
		return k
	}
	sub := gkelb.Cluster{Version: "1.35.1-gke.1", Subsetting: true}
	legacy := gkelb.Cluster{Version: "1.35.1-gke.1"}
	rbsSvc := `{"metadata":{"name":"r","namespace":"default","annotations":{"cloud.google.com/l4-rbs":"enabled"}},"spec":{"type":"LoadBalancer"}}`
	tp := `{"metadata":{"name":"tp","namespace":"default"},"spec":{"type":"LoadBalancer"}}`
	cip := `{"metadata":{"name":"c","namespace":"default"},"spec":{"type":"ClusterIP"}}`
	finILB := `{"metadata":{"name":"f","namespace":"default","finalizers":["gke.networking.io/l4-ilb-v2"],"deletionTimestamp":"2026-12-03T00:00:00Z"},"spec":{"type":"ClusterIP"}}`
	finNetLB := `{"metadata":{"name":"g","namespace":"default","finalizers":["gke.networking.io/l4-netlb-v2"],"deletionTimestamp":"2026-12-03T00:00:00Z"},"spec":{"type":"LoadBalancer"}}`
	other := `{"metadata":{"name":"o","namespace":"default"},"spec":{"type":"LoadBalancer","loadBalancerClass":"example.com/lb"}}`
	for _, tc := range []struct {
		name string
		c    gkelb.Cluster
		svc  string
		want int
	}{
		{"internal, subsetting", sub, ilbSvc2442("i", "u", "1", "", ""), 1},
		{"internal, legacy", legacy, ilbSvc2442("i", "u", "1", "", ""), 0},
		{"backend service based", sub, rbsSvc, 1},
		{"target pool", sub, tp, 0},
		{"ClusterIP", sub, cip, 0},
		{"internal finalizer, being deleted", sub, finILB, 1},
		{"external finalizer, being deleted", sub, finNetLB, 1},
		{"another class", sub, other, 0},
	} {
		got := addEvents(tc.c, read(tc.svc))
		if len(got) != tc.want {
			t.Errorf("%s: %+v, want %d ADD", tc.name, got, tc.want)
		}
		for _, e := range got {
			if e.typ != "Normal" || e.reason != "ADD" || e.component != gkeLBController {
				t.Errorf("%s: %+v", tc.name, e)
			}
		}
	}
}

// Removing the L4LBConfig annotation records ingress-gce's warning, then
// the Annotations change, from both controllers where their sources do
// (#2442); adding it records only the change.
func TestGKEServiceL4LBConfigAnnotationRemoved2442(t *testing.T) {
	read := func(s string) k8sService {
		var k k8sService
		if err := json.Unmarshal([]byte(s), &k); err != nil {
			t.Fatal(err)
		}
		return k
	}
	sub := gkelb.Cluster{Version: "1.35.1-gke.1", Subsetting: true}
	with := read(ilbSvc2442("i", "u", "1", `,"networking.gke.io/l4lb-config":"cfg"`, ""))
	without := read(ilbSvc2442("i", "u", "2", "", ""))
	got := changeEvents(sub, with, without)
	if len(got) != 2 {
		t.Fatalf("internal: %+v, want the warning and Annotations", got)
	}
	if w := got[0]; w.typ != "Warning" || w.reason != "L4LBConfigAnnotationRemoved" || w.message != "L4LBConfig annotation has been removed" ||
		w.component != gkeLBController {
		t.Errorf("internal warning %+v", w)
	}
	if got[1].reason != "Annotations" || got[1].message != "map[networking.gke.io/l4lb-config:cfg networking.gke.io/load-balancer-type:Internal] -> map[networking.gke.io/load-balancer-type:Internal]" {
		t.Errorf("internal change %+v", got[1])
	}
	if e, ok := changeEvent(sub, with, without); !ok || e.reason != "Annotations" {
		t.Errorf("changeEvent %+v %v, want the Annotations change", e, ok)
	}
	if got := changeEvents(sub, without, with); len(got) != 1 || got[0].reason != "Annotations" {
		t.Errorf("adding it: %+v, want only Annotations", got)
	}

	rbsOf := func(ann string) k8sService {
		return read(`{"metadata":{"name":"r","namespace":"default","annotations":{"cloud.google.com/l4-rbs":"enabled"` + ann + `}},
			"spec":{"type":"LoadBalancer","externalTrafficPolicy":"Cluster"}}`)
	}
	got = changeEvents(sub, rbsOf(`,"networking.gke.io/l4lb-config":"cfg"`), rbsOf(""))
	if len(got) != 2 || got[0].reason != "L4LBConfigAnnotationRemoved" || got[0].typ != "Warning" || got[1].reason != "Annotations" {
		t.Errorf("external: %+v, want the warning and Annotations", got)
	}
	// The internal controller warns only for a Service that wants its
	// load balancer before and after: a Type change records Type alone.
	cip := read(`{"metadata":{"name":"i","namespace":"default","annotations":{"networking.gke.io/load-balancer-type":"Internal","networking.gke.io/l4lb-config":"cfg"}},"spec":{"type":"LoadBalancer"}}`)
	cip2 := read(`{"metadata":{"name":"i","namespace":"default","annotations":{"networking.gke.io/load-balancer-type":"Internal"}},"spec":{"type":"ClusterIP"}}`)
	if got := changeEvents(sub, cip, cip2); len(got) != 1 || got[0].reason != "Type" {
		t.Errorf("type change: %+v, want Type alone", got)
	}
}
