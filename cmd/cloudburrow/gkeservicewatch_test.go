package main

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/cluster"
	"github.com/cloudburrow/cloudburrow/internal/gkelb"
	"github.com/cloudburrow/cloudburrow/internal/service/gke"
)

// fakeServiceWatcher serves one list and one watch stream, then the final
// list and a watch that stays open; it keeps the Events recorded.
type fakeServiceWatcher struct {
	mu      sync.Mutex
	lists   []string
	streams []string
	rvs     []string
	events  []cluster.ServiceEvent
	gets    int
}

func (f *fakeServiceWatcher) Get(_ context.Context, kind, path string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if path != "/api/v1/services" || kind != "cloudburrow-gke-x" {
		return nil, io.ErrUnexpectedEOF
	}
	f.gets++
	l := f.lists[0]
	if len(f.lists) > 1 {
		f.lists = f.lists[1:]
	}
	return []byte(l), nil
}

func (f *fakeServiceWatcher) WatchServices(ctx context.Context, _, rv string) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rvs = append(f.rvs, rv)
	if len(f.streams) == 0 {
		r, w := io.Pipe()
		go func() { <-ctx.Done(); w.Close() }()
		return r, nil
	}
	s := f.streams[0]
	f.streams = f.streams[1:]
	return io.NopCloser(strings.NewReader(s)), nil
}

func (f *fakeServiceWatcher) CreateServiceEvent(_ context.Context, _ string, e cluster.ServiceEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, e)
	return nil
}

// inlineEvents makes the fake an inlineEventSink: its writes never block.
func (f *fakeServiceWatcher) inlineEvents() {}

func (f *fakeServiceWatcher) recorded() []cluster.ServiceEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]cluster.ServiceEvent(nil), f.events...)
}

// Two updates of a Service that land between two of the loop's reads each
// record their Event, as ingress-gce's informer hands each update to its
// controllers' needsUpdate (#2438): the Service watch delivers both. The
// first list's sighting is the add handler's ADD, first (#2442).
func TestGKEServiceWatchRecordsEachUpdate2438(t *testing.T) {
	svc := func(rv, ann, policy string) string {
		return `{"metadata":{"name":"mix","namespace":"default","uid":"u1","resourceVersion":"` + rv + `",
			"annotations":{"cloud.google.com/l4-rbs":"enabled"` + ann + `}},
			"spec":{"type":"LoadBalancer","externalTrafficPolicy":"` + policy + `","sessionAffinity":"None",
			"ports":[{"name":"t","protocol":"TCP","port":80,"targetPort":8080,"nodePort":31234}]}}`
	}
	first := svc("10", "", "Cluster")
	second := svc("11", `,"a":"b"`, "Cluster")
	third := svc("12", `,"a":"b"`, "Local")
	f := &fakeServiceWatcher{
		lists: []string{`{"metadata":{"resourceVersion":"10"},"items":[` + first + `]}`,
			`{"metadata":{"resourceVersion":"12"},"items":[` + third + `]}`},
		streams: []string{`{"type":"MODIFIED","object":` + second + "}\n" + `{"type":"BOOKMARK","object":{"metadata":{"resourceVersion":"11"}}}` +
			"\n" + `{"type":"MODIFIED","object":` + third + "}\n"},
	}
	l := newGKEServiceLBs(nil, nil, "")
	nn := gke.NodeNetwork{Cluster: "projects/p/locations/us-central1-c/clusters/x", Kind: "cloudburrow-gke-x"}
	l.clusters[nn.Cluster] = gkelb.Cluster{Version: "1.35.1-gke.1"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l.watch(ctx, f, nn)
	var got []cluster.ServiceEvent
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if got = f.recorded(); len(got) >= 3 {
			break
		}
	}
	// The watch the API server closed is opened again from the last
	// event's resourceVersion, with no relist (#2442): nothing more.
	time.Sleep(1500 * time.Millisecond)
	got = f.recorded()
	l.unwatch(nn.Cluster)
	if len(got) != 3 {
		t.Fatalf("events %+v, want ADD, then the Annotations and ExternalTrafficPolicy ones", got)
	}
	if got[0].Reason != "ADD" || got[0].Message != "default/mix" {
		t.Errorf("first event %+v, want ADD default/mix", got[0])
	}
	got = got[1:]
	if got[0].Reason != "Annotations" || got[0].Message != "map[cloud.google.com/l4-rbs:enabled] -> map[a:b cloud.google.com/l4-rbs:enabled]" ||
		got[1].Reason != "ExternalTrafficPolicy" || got[1].Message != "Cluster -> Local" {
		t.Errorf("events %+v", got)
	}
	for _, e := range got {
		if e.Namespace != "default" || e.Name != "mix" || e.UID != "u1" || e.Type != "Normal" || e.Component != gkeLBController {
			t.Errorf("event %+v", e)
		}
	}
	f.mu.Lock()
	rvs := append([]string(nil), f.rvs...)
	f.mu.Unlock()
	if len(rvs) < 2 || rvs[0] != "10" || rvs[1] != "12" {
		t.Errorf("watched from %v, want 10 then the last event's 12", rvs)
	}
	f.mu.Lock()
	gets := f.gets
	f.mu.Unlock()
	if gets != 1 {
		t.Errorf("listed %d times, want once: a cleanly closed watch is not a relist", gets)
	}
	if len(l.watches) != 0 || len(l.seen) != 0 || len(l.clusters) != 0 {
		t.Errorf("after unwatch: %d watches, %d seen, %d clusters", len(l.watches), len(l.seen), len(l.clusters))
	}
}
