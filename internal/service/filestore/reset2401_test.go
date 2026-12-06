package filestore

import (
	"context"
	"testing"
	"time"

	"cloud.google.com/go/filestore/apiv1/filestorepb"
)

// heldBackend is MemoryBackend whose Ensure waits for hold.
type heldBackend struct {
	*MemoryBackend
	hold chan struct{}
}

func (b *heldBackend) Ensure(ctx context.Context, key, ip string, spec Spec) (string, error) {
	select {
	case <-b.hold:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	return b.MemoryBackend.Ensure(ctx, key, ip, spec)
}

// TestResetProjectWaitsForACreate (#2401): a project's reset during an
// instance's create waits for it, then removes the server it started;
// the server was started after the reset and left.
func TestResetProjectWaitsForACreate(t *testing.T) {
	ctx := context.Background()
	be := &heldBackend{MemoryBackend: &MemoryBackend{}, hold: make(chan struct{})}
	s, err := NewServer("", Options{Backend: be})
	if err != nil {
		t.Fatal(err)
	}
	zone := "projects/p/locations/us-central1-a"
	if _, err := s.CreateInstance(ctx, &filestorepb.CreateInstanceRequest{Parent: zone, InstanceId: "a", Instance: &filestorepb.Instance{
		Tier: filestorepb.Instance_ZONAL, FileShares: []*filestorepb.FileShareConfig{{Name: "vol1", CapacityGb: 1024}},
		Networks: []*filestorepb.NetworkConfig{{Network: "default"}}}}); err != nil {
		t.Fatal(err)
	}
	key := s.ServerKey(zone + "/instances/a")
	done := make(chan error, 1)
	go func() { done <- s.ResetProject(ctx, "p") }()
	select {
	case err := <-done:
		t.Fatalf("ResetProject returned %v while the create ran", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(be.hold)
	if err := <-done; err != nil {
		t.Fatalf("ResetProject: %v", err)
	}
	if be.Running(key) {
		t.Errorf("the server the create started still runs after the reset")
	}
}
