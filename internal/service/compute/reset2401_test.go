package compute

import (
	"context"
	"sync"
	"testing"
	"time"
)

// runningVMs is a VMBackend that keeps what runs and what is stored: the
// instances started and not stopped, the disks and snapshots kept.
type runningVMs struct {
	fakeVMs
	mu      sync.Mutex
	vms     map[string]bool
	disks   map[string]bool
	snaps   map[string]bool
	release chan struct{} // when set, Start waits for it
}

func newRunningVMs() *runningVMs {
	return &runningVMs{vms: map[string]bool{}, disks: map[string]bool{}, snaps: map[string]bool{}}
}

func (r *runningVMs) CreateDisk(_ context.Context, d DiskSpec) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.disks[d.Key] = true
	return nil
}

func (r *runningVMs) DeleteDisk(_ context.Context, d DiskSpec) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.disks, d.Key)
	return nil
}

func (r *runningVMs) Snapshot(_ context.Context, _ DiskSpec, key string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.snaps[key] = true
	return nil
}

func (r *runningVMs) DeleteSnapshot(_ context.Context, key string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.snaps, key)
	return nil
}

func (r *runningVMs) Start(ctx context.Context, vm VMSpec) error {
	r.mu.Lock()
	rel := r.release
	r.mu.Unlock()
	if rel != nil {
		select {
		case <-rel:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.vms[vm.Project+"/"+vm.Name] = true
	return nil
}

func (r *runningVMs) Stop(_ context.Context, vm VMSpec) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.vms, vm.Project+"/"+vm.Name)
	return nil
}

func (r *runningVMs) counts() (vms, disks, snaps int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.vms), len(r.disks), len(r.snaps)
}

func (r *runningVMs) running(project, name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.vms[project+"/"+name]
}

func insertVM(t *testing.T, s *Server, project, name string) {
	t.Helper()
	z := "zones/us-central1-a/"
	out, err := s.Call("POST", project, z+"instances", nil, obj{"name": name, "machineType": z + "machineTypes/e2-small",
		"disks":             []any{obj{"boot": true, "autoDelete": true, "initializeParams": obj{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
		"networkInterfaces": []any{obj{"network": "global/networks/default"}}})
	if err != nil {
		t.Fatalf("insert %s/%s: %v", project, name, err)
	}
	s.waitOp(context.Background(), str(out, "selfLink"))
}

// A project's reset stops its VMs and deletes their disks and its
// snapshots, and leaves another project's (#2401).
func TestResetProjectStopsVMs(t *testing.T) {
	vms := newRunningVMs()
	s, err := New(Options{VMs: vms})
	if err != nil {
		t.Fatal(err)
	}
	insertVM(t, s, "p", "vm1")
	insertVM(t, s, "q", "vm1")
	out, err := s.Call("POST", "p", "global/snapshots", nil, obj{"name": "s1", "sourceDisk": "zones/us-central1-a/disks/vm1"})
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	s.waitOp(context.Background(), str(out, "selfLink"))
	if v, d, sn := vms.counts(); v != 2 || d != 2 || sn != 1 {
		t.Fatalf("before the reset: %d VMs, %d disks, %d snapshots; want 2, 2, 1", v, d, sn)
	}
	if err := s.ResetProject(context.Background(), "p"); err != nil {
		t.Fatalf("ResetProject: %v", err)
	}
	if vms.running("p", "vm1") {
		t.Errorf("p's VM still runs after its reset")
	}
	if !vms.running("q", "vm1") {
		t.Errorf("q's VM stopped with p's reset")
	}
	if v, d, sn := vms.counts(); v != 1 || d != 1 || sn != 0 {
		t.Errorf("after p's reset: %d VMs, %d disks, %d snapshots; want 1, 1, 0", v, d, sn)
	}
	if err := s.ResetProject(context.Background(), ""); err != nil {
		t.Fatalf("ResetProject(\"\"): %v", err)
	}
	if v, d, sn := vms.counts(); v != 0 || d != 0 || sn != 0 {
		t.Errorf("after a full reset: %d VMs, %d disks, %d snapshots", v, d, sn)
	}
}

// A VM being inserted when its project is reset is waited for, then
// stopped (#2401).
func TestResetProjectWaitsForAnInsert(t *testing.T) {
	vms := newRunningVMs()
	vms.release = make(chan struct{})
	s, err := New(Options{VMs: vms})
	if err != nil {
		t.Fatal(err)
	}
	z := "zones/us-central1-a/"
	if _, err := s.Call("POST", "p", z+"instances", nil, obj{"name": "vm1", "machineType": z + "machineTypes/e2-small",
		"disks":             []any{obj{"boot": true, "autoDelete": true, "initializeParams": obj{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
		"networkInterfaces": []any{obj{"network": "global/networks/default"}}}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.ResetProject(context.Background(), "p") }()
	select {
	case err := <-done:
		t.Fatalf("ResetProject returned %v while the insert ran", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(vms.release)
	if err := <-done; err != nil {
		t.Fatalf("ResetProject: %v", err)
	}
	if v, d, _ := vms.counts(); v != 0 || d != 0 {
		t.Errorf("after the reset: %d VMs, %d disks; want none", v, d)
	}
}
