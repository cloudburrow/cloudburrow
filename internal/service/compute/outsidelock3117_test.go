package compute

import (
	"net/http"
	"sync"
	"testing"
	"time"
)

// The Compute Engine API must never ask another service while it holds
// s.mu (#3117): Kubernetes Engine holds its own lock while it asks
// Compute Engine (gke's nodeNetworksLocked lists the subnetworks through
// ListSubnetworks, pickPodRangeLocked and CreateCluster read them), so
// asking it back with s.mu held is a lock-order inversion. On main run
// 50117738506 a zonal instanceGroupManagers.list (Terraform reading
// default-pool's group) held s.mu and waited in Options.ExtraGroups for
// gke's lock, while gke's node sync held that lock and waited in
// ListSubnetworks for s.mu: both APIs hung until the package timed out.

// otherService stands in for Kubernetes Engine: its hooks take its own
// lock, as gke.Server.InstanceGroupManagers and NetworkUsers take its mu.
type otherService struct {
	mu      sync.Mutex
	entered chan struct{}
}

// with runs f with o's lock held, as the real hooks read their state.
func (o *otherService) with(f func()) {
	select {
	case o.entered <- struct{}{}:
	default:
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	f()
}

// interleave runs do while o's lock is held by a holder that, once do has
// reached o's hook, asks Compute Engine (ListSubnetworks) as gke's
// nodeNetworksLocked does with its lock held. It fails when that ask does
// not answer: do reached the hook with s.mu held.
func interleave(t *testing.T, s *Server, o *otherService, what string, do func() error) {
	t.Helper()
	o.mu.Lock()
	done := make(chan error, 1)
	go func() { done <- do() }()
	select {
	case <-o.entered:
	case err := <-done:
		o.mu.Unlock()
		t.Fatalf("%s did not ask the other service (err %v)", what, err)
	case <-time.After(10 * time.Second):
		o.mu.Unlock()
		t.Fatalf("%s did not reach the other service's hook", what)
	}
	listed := make(chan struct{})
	go func() {
		s.ListSubnetworks("p3117")
		close(listed)
	}()
	select {
	case <-listed:
	case <-time.After(5 * time.Second):
		// Undo the deadlock so the test ends: the hook goes on, releases
		// s.mu, and the listing answers.
		o.mu.Unlock()
		<-listed
		<-done
		t.Fatalf("%s held Compute Engine's lock while it waited for the other service's (#3117)", what)
	}
	o.mu.Unlock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not answer once the other service's lock was free", what)
	}
}

func TestInstanceGroupManagersListNeverHoldsTheLockAcrossKubernetesEngine3117(t *testing.T) {
	o := &otherService{entered: make(chan struct{}, 1)}
	pool := map[string]map[string]any{"gke-c-default-pool-1234abcd-grp": {
		"kind": "compute#instanceGroupManager", "name": "gke-c-default-pool-1234abcd-grp", "targetSize": 1.0}}
	s, err := New(Options{VMs: fakeVMs{free: 1 << 40},
		ExtraGroups: func(project, zone string) map[string]map[string]any {
			var out map[string]map[string]any
			o.with(func() { out = pool })
			return out
		}})
	if err != nil {
		t.Fatal(err)
	}
	// The project exists, as Terraform's network and subnetwork made it.
	s.ListSubnetworks("p3117")

	var got obj
	interleave(t, s, o, "instanceGroupManagers.list", func() error {
		var err error
		got, err = s.Do(call{method: http.MethodGet, project: "p3117", parts: []string{"zones", "us-central1-a", "instanceGroupManagers"}})
		return err
	})
	items, _ := got["items"].([]obj)
	if len(items) != 1 || str(items[0], "name") != "gke-c-default-pool-1234abcd-grp" {
		t.Fatalf("the list has not the pool's group: %v", got)
	}

	// instanceGroupManagers.get of the pool's group asks too.
	interleave(t, s, o, "instanceGroupManagers.get", func() error {
		var err error
		got, err = s.Do(call{method: http.MethodGet, project: "p3117", parts: []string{"zones", "us-central1-a", "instanceGroupManagers", "gke-c-default-pool-1234abcd-grp"}})
		return err
	})
	if str(got, "name") != "gke-c-default-pool-1234abcd-grp" {
		t.Fatalf("get: %v", got)
	}
	// A group of neither is still not found.
	if _, err := s.Do(call{method: http.MethodGet, project: "p3117", parts: []string{"zones", "us-central1-a", "instanceGroupManagers", "nope"}}); err == nil {
		t.Fatal("get of a missing group: no error")
	}
}

func TestNetworkDeletesNeverHoldTheLockAcrossKubernetesEngine3117(t *testing.T) {
	o := &otherService{entered: make(chan struct{}, 1)}
	var users []string
	s, err := New(Options{NetworkUsers: func(rel string) []string {
		var out []string
		o.with(func() { out = users })
		return out
	}})
	if err != nil {
		t.Fatal(err)
	}
	const p = "p3117"
	mk := func(parts []string, body obj) {
		t.Helper()
		if _, err := s.Do(call{method: http.MethodPost, project: p, parts: parts, body: body}); err != nil {
			t.Fatal(err)
		}
	}
	mk([]string{"global", "networks"}, obj{"name": "n", "autoCreateSubnetworks": false})
	mk([]string{"regions", "us-central1", "subnetworks"}, obj{"name": "s", "network": "global/networks/n", "ipCidrRange": "10.9.0.0/24"})

	// A cluster on the subnetwork keeps it, as before.
	users = []string{"projects/p3117/locations/us-central1-a/clusters/c"}
	subnet := []string{"regions", "us-central1", "subnetworks", "s"}
	var derr error
	interleave(t, s, o, "subnetworks.delete", func() error {
		_, derr = s.Do(call{method: http.MethodDelete, project: p, parts: subnet})
		return nil
	})
	if derr == nil {
		t.Fatal("the subnetwork a cluster uses was deleted")
	}
	users = nil
	interleave(t, s, o, "subnetworks.delete", func() error {
		_, err := s.Do(call{method: http.MethodDelete, project: p, parts: subnet})
		return err
	})

	network := []string{"global", "networks", "n"}
	users = []string{"projects/p3117/locations/us-central1-a/clusters/c"}
	interleave(t, s, o, "networks.delete", func() error {
		_, derr = s.Do(call{method: http.MethodDelete, project: p, parts: network})
		return nil
	})
	if derr == nil {
		t.Fatal("the network a cluster uses was deleted")
	}
	users = nil
	interleave(t, s, o, "networks.delete", func() error {
		_, err := s.Do(call{method: http.MethodDelete, project: p, parts: network})
		return err
	})
}
