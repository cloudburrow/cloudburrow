package compute

import (
	"context"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

// gatedVMs is a VM backend whose starts, stops (a delete stops the VM
// first), suspends and resumes each block until the test lets one through
// on the verb's channel: every step of a VM's lifecycle can be listed
// while it is under way.
type gatedVMs struct {
	fakeVMs
	start, stop, suspend, resume chan struct{}
}

func gate(ctx context.Context, ch chan struct{}) error {
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g gatedVMs) Start(ctx context.Context, _ VMSpec) error   { return gate(ctx, g.start) }
func (g gatedVMs) Stop(ctx context.Context, _ VMSpec) error    { return gate(ctx, g.stop) }
func (g gatedVMs) Suspend(ctx context.Context, _ VMSpec) error { return gate(ctx, g.suspend) }
func (g gatedVMs) Resume(ctx context.Context, _ VMSpec) error  { return gate(ctx, g.resume) }

// let lets n of ch's operations through.
func let(t *testing.T, ch chan struct{}, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case ch <- struct{}{}:
		case <-time.After(20 * time.Second):
			t.Fatal("no operation waiting on the backend")
		}
	}
}

// TestMIGStandbyTargetStatusLifecycle2314 (#2314), the official
// compute/apiv1 REST client: listManagedInstances' targetStatus and
// currentAction through a standby pool VM's whole lifecycle, as Google
// documents them (suspended-and-stopped-vms-in-mig: "a new VM is created
// with the intended target state of SUSPENDED or TERMINATED"; the v1
// ManagedInstance targetStatus and currentAction enums; "not identified as
// stable till each managed instance reaches its targetStatus", all read
// 2026-11-30). Being made (PROVISIONING): targetStatus STOPPED or
// SUSPENDED (it was RUNNING), currentAction CREATING, not counted among
// the running VMs; through its initial delay (UNVERIFIED, re-read 2026-11-30: Google lists no
// such VM) STOPPING or SUSPENDING; being stopped or suspended, the same;
// at rest NONE, the group stable; resumed by a scale out, RESUMING with
// targetStatus RUNNING, while the pool's new VM is CREATING with
// targetStatus SUSPENDED; deleted as the pool shrinks, DELETING with
// targetStatus DELETED.
func TestMIGStandbyTargetStatusLifecycle2314(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	vms := gatedVMs{start: make(chan struct{}), stop: make(chan struct{}), suspend: make(chan struct{}), resume: make(chan struct{})}
	s, err := New(Options{VMs: vms, Now: func() time.Time { return now }, OpWaitMax: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call("POST", standbyProject, "global/instanceTemplates", nil, obj{"name": "t", "properties": obj{"machineType": "e2-small",
		"disks":             []any{map[string]any{"boot": true, "autoDelete": true, "initializeParams": map[string]any{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
		"networkInterfaces": []any{map[string]any{"network": "global/networks/default"}}}}); err != nil {
		t.Fatal(err)
	}
	_, opts := newTestServerFrom(t, s)
	igms, err := computeapi.NewInstanceGroupManagersRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { igms.Close() })
	f := &standbyFixture{t: t, ctx: ctx, s: s, now: &now, igms: igms, group: "life"}
	op, err := igms.Insert(ctx, &computepb.InsertInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String("life"), BaseInstanceName: proto.String("life"),
			InstanceTemplate: proto.String("global/instanceTemplates/t"), TargetSize: proto.Int32(0),
			TargetStoppedSize: proto.Int32(1), TargetSuspendedSize: proto.Int32(1),
			StandbyPolicy: &computepb.InstanceGroupManagerStandbyPolicy{Mode: proto.String("SCALE_OUT_POOL"), InitialDelaySec: proto.Int32(20)}}})
	if err == nil {
		err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	// check waits for every VM of l to be listed as want has it: name ->
	// poolVM, or by targetStatus when want is keyed so ("STOPPED", ...).
	check := func(what string, want func(n string, v poolVM) bool, count int) map[string]poolVM {
		t.Helper()
		var l map[string]poolVM
		waitFor(t, what, func() bool {
			l = f.list()
			if len(l) != count {
				return false
			}
			for n, v := range l {
				if !want(n, v) {
					return false
				}
			}
			return true
		})
		return l
	}
	unstable := func(what string) {
		t.Helper()
		if g := f.get(); g.GetStatus().GetIsStable() {
			t.Fatalf("%s: the group stable: %v", what, f.list())
		}
	}
	poolAction := map[string]string{"STOPPED": "STOPPING", "SUSPENDED": "SUSPENDING"}

	// Being made: PROVISIONING, CREATING, targetStatus its pool's.
	l := check("the pool VMs being made", func(_ string, v poolVM) bool {
		return v.status == stProvisioning && v.action == "CREATING" && (v.target == "STOPPED" || v.target == "SUSPENDED")
	}, 2)
	if p := byTarget(l); len(p["STOPPED"]) != 1 || len(p["SUSPENDED"]) != 1 {
		t.Fatalf("being made: %v, want one STOPPED and one SUSPENDED", l)
	}
	// Not among the group's running VMs: a pass of the group's loops
	// makes none for its targetSize of 0.
	s.rollOnce()
	s.mu.Lock()
	_ = s.retryManagersLocked()
	s.mu.Unlock()
	if l := f.list(); len(l) != 2 {
		t.Fatalf("being made: %v, want only the two pool VMs", l)
	}
	if g := f.get(); g.GetTargetSize() != 0 || g.GetCurrentActions().GetCreating() != 2 || g.GetStatus().GetIsStable() {
		t.Fatalf("being made: targetSize %d, currentActions %v, status %v", g.GetTargetSize(), g.GetCurrentActions(), g.GetStatus())
	}
	pool0 := byTarget(l)
	stoppedVM, suspendedVM := pool0["STOPPED"][0], pool0["SUSPENDED"][0]

	// Booted, through the initial delay: RUNNING, STOPPING or SUSPENDING.
	let(t, vms.start, 2)
	waitIdle(t, s)
	s.rollOnce()
	check("through the initial delay", func(_ string, v poolVM) bool {
		return v.status == stRunning && v.action == poolAction[v.target]
	}, 2)
	unstable("through the initial delay")

	// Being stopped and suspended.
	f.advance(21 * time.Second)
	s.rollOnce()
	check("being stopped and suspended", func(n string, v poolVM) bool {
		return v.status == map[string]string{"STOPPED": stStopping, "SUSPENDED": stSuspending}[v.target] && v.action == poolAction[v.target]
	}, 2)
	unstable("being stopped and suspended")
	let(t, vms.stop, 1)
	let(t, vms.suspend, 1)
	l = f.settle("at rest", 0)
	if l[stoppedVM].status != stTerminated || l[suspendedVM].status != stSuspended {
		t.Fatalf("at rest: %v", l)
	}

	// A scale out resumes the suspended VM (targetStatus RUNNING,
	// RESUMING) and makes the pool a new one (SUSPENDED, CREATING).
	op, err = igms.Resize(ctx, &computepb.ResizeInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone, InstanceGroupManager: "life", Size: 1})
	if err == nil {
		err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("resize: %v", err)
	}
	l = check("scaling out", func(n string, v poolVM) bool {
		switch n {
		case suspendedVM:
			return v.target == "RUNNING" && v.action == "RESUMING"
		case stoppedVM:
			return v.target == "STOPPED" && v.action == "NONE" && v.status == stTerminated
		}
		return v.target == "SUSPENDED" && v.action == "CREATING"
	}, 3)
	unstable("scaling out")
	let(t, vms.resume, 1)
	let(t, vms.start, 1)
	waitIdle(t, s)
	f.advance(21 * time.Second)
	s.rollOnce()
	let(t, vms.suspend, 1)
	l = f.settle("scaled out", 0)
	if p := byTarget(l); len(p["RUNNING"]) != 1 || p["RUNNING"][0] != suspendedVM || len(p["STOPPED"]) != 1 || len(p["SUSPENDED"]) != 1 {
		t.Fatalf("scaled out: %v", l)
	}

	// The stopped pool shrunk: its VM DELETING, targetStatus DELETED.
	op, err = igms.Patch(ctx, &computepb.PatchInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone, InstanceGroupManager: "life",
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{TargetStoppedSize: proto.Int32(0)}})
	if err == nil {
		err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("patch: %v", err)
	}
	check("the stopped VM being deleted", func(n string, v poolVM) bool {
		if n == stoppedVM {
			return v.target == "DELETED" && v.action == "DELETING"
		}
		return v.action == "NONE"
	}, 3)
	unstable("deleting")
	let(t, vms.stop, 1)
	l = f.settle("stopped pool deleted", 0)
	if _, ok := l[stoppedVM]; ok || len(l) != 2 {
		t.Fatalf("after deleting the stopped VM: %v", l)
	}
}

// TestMIGStandbyMadeVMActionUntilSeen2314 (#2314): a VM the group made
// whose creation's outcome it has yet to see is listed with that
// creation's action, not NONE: CREATING until the group takes it for made.
func TestMIGStandbyMadeVMActionUntilSeen2314(t *testing.T) {
	s, _ := newTestServer(t, Options{VMs: fakeVMs{}})
	s.mu.Lock()
	defer s.mu.Unlock()
	m := obj{"_pending": map[string]any{}}
	vm := zoneRel("p", "us-central1-a", "instances", "v")
	s.res[vm] = obj{"name": "v", "status": stRunning}
	pendingOf(m)[vm] = map[string]any{"action": "CREATING", "inFlight": true, "standby": "STOPPED"}
	if a := s.memberActionLocked(m, vm, s.res[vm]); a != "CREATING" {
		t.Fatalf("creation in flight: currentAction %s, want CREATING", a)
	}
	if ts := s.targetStatusLocked(m, vm, s.res[vm]); ts != "STOPPED" {
		t.Fatalf("creation in flight: targetStatus %s, want STOPPED", ts)
	}
	pendingEntry(m, vm)["inFlight"] = false
	if a := s.memberActionLocked(m, vm, s.res[vm]); a != "NONE" {
		t.Fatalf("creation seen: currentAction %s, want NONE", a)
	}
	dropPendingLocked(m, vm)
	if ts := s.targetStatusLocked(m, vm, s.res[vm]); ts != "RUNNING" {
		t.Fatalf("no pool: targetStatus %s, want RUNNING", ts)
	}
	s.res[vm]["_deleting"] = true
	if ts := s.targetStatusLocked(m, vm, s.res[vm]); ts != "DELETED" {
		t.Fatalf("deleting: targetStatus %s, want DELETED", ts)
	}
}
