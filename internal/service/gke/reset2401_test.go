package gke

import (
	"context"
	"testing"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
)

// slowCancelBackend is fakeBackend whose Create, once cancelled, still
// makes its cluster a moment later, as kind's containers outlive the
// cancelled `kind create`; and whose Delete of a cluster not yet made
// finds nothing to delete.
type slowCancelBackend struct {
	*fakeBackend
	started, made chan struct{}
}

func (b *slowCancelBackend) Create(ctx context.Context, kind, image string, standard bool) (Access, error) {
	close(b.started)
	<-ctx.Done()
	time.Sleep(50 * time.Millisecond)
	_, _ = b.fakeBackend.Create(context.Background(), kind, image, standard)
	close(b.made)
	return Access{}, ctx.Err()
}

// TestDeleteAllWaitsForACancelledCreate (#2401): a project's reset during
// a cluster's create deletes the backing cluster the create makes; it was
// deleted before the cancelled create had made it, and left.
func TestDeleteAllWaitsForACancelledCreate(t *testing.T) {
	f := &slowCancelBackend{fakeBackend: newFake(), started: make(chan struct{}), made: make(chan struct{})}
	s, err := NewServer(f, Options{Instance: "cloudburrow-t", Versions: []Version{{GKE: "1.36.4-gke.0", Image: "kindest/node:v1.36.4"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if _, err := s.CreateCluster(context.Background(), &containerpb.CreateClusterRequest{Parent: "projects/p1/locations/us-central1-a",
		Cluster: &containerpb.Cluster{Name: "c1", InitialNodeCount: 1}}); err != nil {
		t.Fatal(err)
	}
	<-f.started
	if err := s.DeleteAll(context.Background(), "p1"); err != nil {
		t.Fatalf("DeleteAll: %v", err)
	}
	<-f.made
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.created) != 0 {
		t.Errorf("backing clusters left after the reset: %v", f.created)
	}
}
