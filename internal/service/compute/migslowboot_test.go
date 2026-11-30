package compute

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

// slowBootVMs is a VM backend whose starts block until gate is closed,
// then succeed, or fail while fail is set: VMs that boot for longer than
// zoneOperations.wait waits (on a cold runner, the VM image is pulled
// first).
type slowBootVMs struct {
	fakeVMs
	gate chan struct{}
	fail *atomic.Bool
}

func (f slowBootVMs) Start(ctx context.Context, vm VMSpec) error {
	select {
	case <-f.gate:
	case <-ctx.Done():
		return ctx.Err()
	}
	if f.fail.Load() {
		return errors.New("ZONE_RESOURCE_POOL_EXHAUSTED: the VM did not boot")
	}
	return nil
}

// slowBootFixture is a server whose VMs boot until release is called,
// with an operation wait of 50ms, and the official REST client's group
// manager client.
func slowBootFixture(t *testing.T, fail bool) (*standbyFixture, func()) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	vms := slowBootVMs{gate: make(chan struct{}), fail: new(atomic.Bool)}
	vms.fail.Store(fail)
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
	released := false
	release := func() {
		if !released {
			released = true
			close(vms.gate)
		}
	}
	t.Cleanup(release)
	f := &standbyFixture{t: t, ctx: ctx, s: s, now: &now, igms: igms, group: "slow"}
	op, err := igms.Insert(ctx, &computepb.InsertInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String("slow"), BaseInstanceName: proto.String("slow"),
			InstanceTemplate: proto.String("global/instanceTemplates/t"), TargetSize: proto.Int32(0), TargetSuspendedSize: proto.Int32(1),
			StandbyPolicy: &computepb.InstanceGroupManagerStandbyPolicy{Mode: proto.String("SCALE_OUT_POOL"), InitialDelaySec: proto.Int32(20)}}})
	if err == nil {
		err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	// Well past the operation wait: the group's VM still boots.
	time.Sleep(500 * time.Millisecond)
	l := f.list()
	if len(l) != 1 {
		t.Fatalf("booting: %v, want one VM", l)
	}
	for n, v := range l {
		if v.status != stProvisioning || v.action != "CREATING" {
			t.Fatalf("%s booting: %+v, want PROVISIONING, CREATING", n, v)
		}
	}
	return f, release
}

func (f *standbyFixture) advance(d time.Duration) {
	f.s.mu.Lock()
	*f.now = f.now.Add(d)
	f.s.mu.Unlock()
}

// TestMIGStandbyPoolVMBootsPastTheOperationWait (#2283, main run
// 46352489254): a standby pool VM whose boot outlasts zoneOperations.wait
// (two minutes; 50ms here) runs through its whole initial delay once it
// has booted, as "the number of seconds that the MIG should wait to
// suspend or stop a VM after that VM was created" has it: RUNNING with
// currentAction SUSPENDING until 20 seconds after its boot, and only then
// suspended. The group took the VM for made when the wait gave up, counted
// the delay from then, and suspended it the moment it booted.
func TestMIGStandbyPoolVMBootsPastTheOperationWait(t *testing.T) {
	f, release := slowBootFixture(t, false)
	// The boot takes longer than the initial delay.
	f.advance(30 * time.Second)
	release()
	waitFor(t, "the VM booted", func() bool {
		for _, v := range f.list() {
			return v.status == stRunning
		}
		return false
	})
	waitIdle(t, f.s)
	f.s.rollOnce()
	waitIdle(t, f.s)
	for n, v := range f.list() {
		if v.status != stRunning || v.target != "SUSPENDED" || v.action != "SUSPENDING" {
			t.Fatalf("%s just booted: %+v, want RUNNING through its initial delay (targetStatus SUSPENDED, currentAction SUSPENDING)", n, v)
		}
	}
	if f.get().GetStatus().GetIsStable() {
		t.Fatal("the group stable through its VM's initial delay")
	}
	f.advance(19 * time.Second)
	f.s.rollOnce()
	waitIdle(t, f.s)
	for n, v := range f.list() {
		if v.status != stRunning || v.action != "SUSPENDING" {
			t.Fatalf("%s 19s after its boot: %+v, want RUNNING, SUSPENDING", n, v)
		}
	}
	l := f.settle("the initial delay passed", 2*time.Second)
	if p := byTarget(l); len(p["SUSPENDED"]) != 1 || len(l) != 1 {
		t.Fatalf("after the initial delay: %v", l)
	}
}

// TestMIGCreationFailingPastTheOperationWaitIsRetried (#2220): a VM whose
// creation fails after zoneOperations.wait has given up stays a pending
// member, listed with its last attempt's error, and the group makes it
// again; it was dropped as made, then deleted by its failed creation,
// and never made again.
func TestMIGCreationFailingPastTheOperationWaitIsRetried(t *testing.T) {
	f, release := slowBootFixture(t, true)
	release()
	waitIdle(t, f.s)
	waitFor(t, "the failed attempt recorded", func() bool {
		f.s.mu.Lock()
		defer f.s.mu.Unlock()
		for _, v := range pendingOf(f.s.res[zoneRel(standbyProject, standbyZone, "instanceGroupManagers", "slow")]) {
			e, _ := v.(map[string]any)
			return e["inFlight"] == false && len(listOf(e["errors"])) == 1
		}
		return false
	})
	if l := f.list(); len(l) != 1 {
		t.Fatalf("after the failed creation: %v, want the VM listed, to be made again", l)
	}
	f.advance(time.Minute)
	f.s.mu.Lock()
	again := f.s.retryManagersLocked()
	f.s.mu.Unlock()
	if !again {
		t.Fatal("the group did not make the VM again")
	}
}
