package main

import (
	"errors"
	"sync"
	"testing"
)

// Only Docker's own "no such container" excuses a failed import as a node
// that is gone; any other inspect failure is reported.
func TestNoSuchContainer(t *testing.T) {
	for _, c := range []struct {
		err  string
		gone bool
	}{
		{"docker inspect -f {{.State.Running}} n: exit status 1: Error response from daemon: No such container: n", true},
		{"docker inspect -f {{.State.Running}} n: exit status 1: Error: No such object: n", true},
		{"docker inspect -f {{.State.Running}} n: exit status 1: error: no such object: n", true},
		{"docker inspect -f {{.State.Running}} n: exit status 1: Cannot connect to the Docker daemon", false},
		{"docker inspect -f {{.State.Running}} n: context deadline exceeded", false},
	} {
		if got := noSuchContainer(errors.New(c.err)); got != c.gone {
			t.Errorf("noSuchContainer(%q) = %v, want %v", c.err, got, c.gone)
		}
	}
}

// importGroup and followPulls importing the same image into a node take
// the same lock; another image's is another lock.
func TestImportLockPerImage(t *testing.T) {
	n := &node_{}
	var wg sync.WaitGroup
	locks := make([]*sync.Mutex, 8)
	for i := range locks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			locks[i] = n.importLock("registry.k8s.io/kube-proxy:v1.35.8@sha256:5d64")
		}()
	}
	wg.Wait()
	for _, m := range locks[1:] {
		if m != locks[0] {
			t.Fatal("two locks for one image")
		}
	}
	if n.importLock("registry.k8s.io/coredns/coredns:v1.13.1@sha256:9b91") == locks[0] {
		t.Error("one lock for two images")
	}
}

// A Kubernetes Engine node's routes into its VPC (vpc0) are let by when
// public-looking (main run 49075073682's gke 3/32: an on-premises site's
// LAN, 11.0.73.0/24, routed through its VPN tunnel, was sent to the sink,
// "Connection reset by peer"), but never the default route, a /7 or
// wider, the metadata server, or anything overlapping a Google range.
func TestVPCRoutes(t *testing.T) {
	routes := "default via 10.73.1.1 dev vpc0 onlink\n" +
		"10.0.0.0/14 via 10.128.0.3 dev vpc0 onlink src 10.128.0.2\n" +
		"10.128.0.0/20 dev vpc0 scope link src 10.128.0.2\n" +
		"11.0.73.0/24 via 10.128.0.9 dev vpc0 onlink src 10.128.0.2\n" +
		"11.0.73.0/24 via 10.128.0.9 dev vpc0 onlink\n" +
		"203.0.113.0/24 via 10.128.0.9 dev vpc0 onlink\n" +
		"169.254.169.254 via 10.128.0.9 dev vpc0 onlink\n" +
		"142.250.10.0/24 via 10.128.0.9 dev vpc0 onlink\n" +
		"199.36.153.8/30 via 10.128.0.9 dev vpc0 onlink\n" +
		"140.0.0.0/4 via 10.128.0.9 dev vpc0 onlink\n" +
		"64.0.0.0/7 via 10.128.0.9 dev vpc0 onlink\n" +
		"35.1.2.3 via 10.128.0.9 dev vpc0 onlink\n"
	got := vpcRoutes(routes)
	want := []string{"11.0.73.0/24", "35.1.2.3/32"}
	if len(got) != len(want) {
		t.Fatalf("vpcRoutes = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("vpcRoutes = %v, want %v", got, want)
		}
	}
}
