package main

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// #2992: Cloud DNS answers a pod it knows has no VPC egress at once,
// without syncing Cloud Run's pods (#2990). When such a pod was deleted
// and a Cloud Run pod with Direct VPC egress or a connector was given its
// address before the next sync, Cloud DNS took the new pod for the old
// one and did not answer its network's private zones; on Google a
// revision with VPC egress resolves them from its first request. A watch
// of the cluster's pods now forgets the address when the old pod is
// marked for deletion, or when another pod is given it, and a stale
// sync's list does not bring it back.

const (
	reusedIP  = "10.244.0.9"
	reusedNet = "projects/p/global/networks/n"
	// The old pod without VPC egress, marked for deletion, then deleted.
	plainStopping = `{"type":"MODIFIED","object":{"metadata":{"name":"old","uid":"u-old","resourceVersion":"21","deletionTimestamp":"2026-12-16T10:00:00Z"},"status":{"phase":"Running","podIP":"10.244.0.9"}}}`
	plainDeleted  = `{"type":"DELETED","object":{"metadata":{"name":"old","uid":"u-old","resourceVersion":"22","deletionTimestamp":"2026-12-16T10:00:00Z"},"status":{"phase":"Running","podIP":"10.244.0.9"}}}`
	// The new Cloud Run pod with Direct VPC egress: made without an
	// address, then given the old pod's.
	egressAdded   = `{"type":"ADDED","object":{"metadata":{"name":"new","uid":"u-new","resourceVersion":"23","annotations":{"cloudburrow.dev/vpc-egress":"{}"}},"status":{"phase":"Pending"}}}`
	egressRunning = `{"type":"MODIFIED","object":{"metadata":{"name":"new","uid":"u-new","resourceVersion":"24","annotations":{"cloudburrow.dev/vpc-egress":"{}"}},"status":{"phase":"Running","podIP":"10.244.0.9"}}}`
)

// reusedIPDNS is Cloud DNS that knows the old pod at reusedIP without VPC
// egress, kept by a pod watch, whose sync finds the new pod with VPC
// egress there and lists the old pod again as a list taken before its
// deletion would; syncs counts the syncs.
func reusedIPDNS(t *testing.T) (*cloudDNS, *int) {
	t.Helper()
	api, err := compute.New(compute.Options{})
	if err != nil {
		t.Fatal(err)
	}
	c := &cloudDNS{compute: api}
	syncs := 0
	c.setRunRefresh(func(context.Context) {
		syncs++
		c.setRunPods(map[string]string{reusedIP: reusedNet})
		if c.seedPlainPods(map[string]string{reusedIP: "u-old"}) {
			t.Error("a stale sync's list replaced the pods the watch keeps")
		}
	})
	if !c.seedPlainPods(map[string]string{reusedIP: "u-old", "10.244.0.5": "u-coredns"}) {
		t.Fatal("the first sync's list was not taken")
	}
	c.setPodWatch(true)
	return c, &syncs
}

// watchEvents applies pod watch events as the watch reads them.
func watchEvents(t *testing.T, c *cloudDNS, events ...string) string {
	t.Helper()
	rv, err := readPodWatch(strings.NewReader(strings.Join(events, "\n")), c.podEvent)
	if err != nil {
		t.Fatal(err)
	}
	return rv
}

// newPodResolvesItsNetwork is the new pod's first query from the reused
// address: its network, after one sync.
func newPodResolvesItsNetwork(t *testing.T, c *cloudDNS, syncs *int) {
	t.Helper()
	p, ok := c.pod(net.ParseIP(reusedIP))
	if !ok || p.Network != reusedNet || *syncs != 1 {
		t.Fatalf("the new pod with VPC egress at the reused address: %+v %v after %d syncs, want %s after 1", p, ok, *syncs, reusedNet)
	}
}

func TestCloudDNSReusedPodAddressDeletedFirst2992(t *testing.T) {
	c, syncs := reusedIPDNS(t)
	// Before: the old pod is answered without a sync.
	if _, ok := c.pod(net.ParseIP(reusedIP)); ok || *syncs != 0 {
		t.Fatalf("the old pod without VPC egress: %v after %d syncs", ok, *syncs)
	}
	// Its deletion is written before its kubelet frees the address.
	if rv := watchEvents(t, c, plainStopping); rv != "21" {
		t.Fatalf("resourceVersion %q, want 21", rv)
	}
	if c.plainPod(net.ParseIP(reusedIP)) {
		t.Fatal("a pod marked for deletion still holds its address")
	}
	watchEvents(t, c, plainDeleted, egressAdded, egressRunning)
	newPodResolvesItsNetwork(t, c, syncs)
	// The other pods without VPC egress are still answered at once.
	c.lastRefresh = time.Time{}
	if _, ok := c.pod(net.ParseIP("10.244.0.5")); ok || *syncs != 1 {
		t.Fatalf("CoreDNS's pod: %v after %d syncs", ok, *syncs)
	}
}

func TestCloudDNSReusedPodAddressGivenFirst2992(t *testing.T) {
	c, syncs := reusedIPDNS(t)
	// The new pod's address before the old pod's deletion: the address is
	// the new pod's.
	watchEvents(t, c, egressAdded, egressRunning)
	newPodResolvesItsNetwork(t, c, syncs)
	// The old pod's deletion, late, forgets nothing of the new pod's.
	c.lastRefresh = time.Time{}
	watchEvents(t, c, plainDeleted)
	if c.plainPod(net.ParseIP(reusedIP)) {
		t.Fatal("the reused address is plain again")
	}
}

func TestCloudDNSReusedPodAddressPlainAgain2992(t *testing.T) {
	c, syncs := reusedIPDNS(t)
	// A job's pod without VPC egress is done; a new pod without VPC egress
	// is given its address: answered at once, without a sync.
	watchEvents(t, c,
		`{"type":"MODIFIED","object":{"metadata":{"uid":"u-old","resourceVersion":"31"},"status":{"phase":"Succeeded","podIP":"10.244.0.9"}}}`,
		`{"type":"ADDED","object":{"metadata":{"uid":"u-plain","resourceVersion":"32"},"status":{"phase":"Pending"}}}`,
		`{"type":"MODIFIED","object":{"metadata":{"uid":"u-plain","resourceVersion":"33"},"status":{"phase":"Running","podIP":"10.244.0.9"}}}`,
		`{"type":"BOOKMARK","object":{"metadata":{"resourceVersion":"40"}}}`)
	if _, ok := c.pod(net.ParseIP(reusedIP)); ok || *syncs != 0 {
		t.Fatalf("a new pod without VPC egress at the reused address: %v after %d syncs", ok, *syncs)
	}
}

// The watch's loop: started from the list's resourceVersion, started
// again from the last one it saw when the API ends it, and on an ERROR
// event (410: too old) the pods are left to the next sync's list.
func TestRunPodWatchLoop2992(t *testing.T) {
	c := &cloudDNS{}
	c.seedPlainPods(map[string]string{reusedIP: "u-old"})
	var rvs []string
	streams := []string{
		plainStopping + "\n" + `{"type":"BOOKMARK","object":{"metadata":{"resourceVersion":"30"}}}`,
		`{"type":"ERROR","object":{"kind":"Status","code":410,"reason":"Expired"}}`,
	}
	e := &runVPCEgress{svc: &computeService{cloudDNS: c}, watchPods: func(_ context.Context, rv string) (io.ReadCloser, func() error, error) {
		rvs = append(rvs, rv)
		if len(rvs) > len(streams) {
			t.Fatalf("watch started again from %v", rvs)
		}
		return io.NopCloser(strings.NewReader(streams[len(rvs)-1])), func() error { return nil }, nil
	}}
	c.setPodWatch(true)
	err := e.watchPlainPods(context.Background(), "20")
	if !errors.Is(err, errPodWatch) || len(rvs) != 2 || rvs[0] != "20" || rvs[1] != "30" {
		t.Fatalf("watch = %v from %v, want errPodWatch from [20 30]", err, rvs)
	}
	if c.plainPod(net.ParseIP(reusedIP)) {
		t.Fatal("the watch's events were not applied")
	}
	// The next sync's list is taken again.
	if !c.seedPlainPods(map[string]string{"10.244.0.7": "u-7"}) || !c.plainPod(net.ParseIP("10.244.0.7")) {
		t.Fatal("a sync's list after the watch failed was not taken")
	}
}

// A sync's list starts the watch from its resourceVersion, once.
func TestRunPodWatchStartsFromTheList2992(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := &cloudDNS{}
	done, release := make(chan string, 1), make(chan struct{})
	defer close(release)
	defer cancel()
	e := &runVPCEgress{svc: &computeService{cloudDNS: c}, ctx: ctx, watchPods: func(_ context.Context, rv string) (io.ReadCloser, func() error, error) {
		return io.NopCloser(strings.NewReader(plainDeleted)), func() error {
			done <- rv
			<-release
			return errors.New("ended")
		}, nil
	}}
	e.listedPlainPods(map[string]string{reusedIP: "u-old"}, "20")
	// A second sync while the watch runs leaves the pods to it.
	e.listedPlainPods(map[string]string{reusedIP: "u-stale"}, "21")
	c.mu.Lock()
	stale := c.plainPods[reusedIP] == "u-stale"
	c.mu.Unlock()
	if stale {
		t.Fatal("a sync's list replaced the pods the watch keeps")
	}
	if rv := <-done; rv != "20" {
		t.Fatalf("the watch started from %q, want the first list's 20", rv)
	}
	if c.plainPod(net.ParseIP(reusedIP)) {
		t.Fatal("the deleted pod's address is still plain")
	}
}
