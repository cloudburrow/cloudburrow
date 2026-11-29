package compute

import (
	"context"
	"net/http"
	"sort"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

// poolVM is a managed VM as listManagedInstances lists it.
type poolVM struct{ status, target, action string }

// standbyFixture is a zonal group of the official REST client, its clock
// and helpers: list (name -> poolVM), settle (the clock moved past the
// initial delay, the roll loop run, the group stable), sizes.
type standbyFixture struct {
	t     *testing.T
	ctx   context.Context
	s     *Server
	now   *time.Time
	igms  *computeapi.InstanceGroupManagersClient
	group string
}

const standbyProject, standbyZone = "p2275", "us-central1-a"

func newStandbyFixture(t *testing.T) *standbyFixture {
	t.Helper()
	ctx := context.Background()
	s, now, _, _ := zoneFullFixture(t)
	_, opts := newTestServerFrom(t, s)
	igms, err := computeapi.NewInstanceGroupManagersRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { igms.Close() })
	return &standbyFixture{t: t, ctx: ctx, s: s, now: now, igms: igms}
}

func (f *standbyFixture) wait(op *computeapi.Operation, err error) error {
	if err == nil {
		err = op.Wait(f.ctx)
	}
	waitIdle(f.t, f.s)
	return err
}

func (f *standbyFixture) must(what string) func(*computeapi.Operation, error) {
	return func(op *computeapi.Operation, err error) {
		f.t.Helper()
		if err := f.wait(op, err); err != nil {
			f.t.Fatalf("%s: %v", what, err)
		}
	}
}

func (f *standbyFixture) get() *computepb.InstanceGroupManager {
	f.t.Helper()
	g, err := f.igms.Get(f.ctx, &computepb.GetInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone, InstanceGroupManager: f.group})
	if err != nil {
		f.t.Fatal(err)
	}
	return g
}

func (f *standbyFixture) patch(what string, g *computepb.InstanceGroupManager) error {
	return f.wait(f.igms.Patch(f.ctx, &computepb.PatchInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone, InstanceGroupManager: f.group, InstanceGroupManagerResource: g}))
}

func (f *standbyFixture) resize(n int32) {
	f.t.Helper()
	f.must("resize")(f.igms.Resize(f.ctx, &computepb.ResizeInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone, InstanceGroupManager: f.group, Size: n}))
}

func (f *standbyFixture) list() map[string]poolVM {
	f.t.Helper()
	out := map[string]poolVM{}
	it := f.igms.ListManagedInstances(f.ctx, &computepb.ListManagedInstancesInstanceGroupManagersRequest{Project: standbyProject, Zone: standbyZone, InstanceGroupManager: f.group})
	for {
		mi, err := it.Next()
		if err != nil {
			return out
		}
		out[mi.GetName()] = poolVM{mi.GetInstanceStatus(), mi.GetTargetStatus(), mi.GetCurrentAction()}
	}
}

// byTarget are the VMs of l of each targetStatus, sorted.
func byTarget(l map[string]poolVM) map[string][]string {
	out := map[string][]string{}
	for n, v := range l {
		out[v.target] = append(out[v.target], n)
	}
	for _, v := range out {
		sort.Strings(v)
	}
	return out
}

// settle moves the clock by d, runs the roll loop's pass and waits for
// the group to be stable with every VM at its targetStatus.
func (f *standbyFixture) settle(what string, d time.Duration) map[string]poolVM {
	f.t.Helper()
	f.s.mu.Lock()
	*f.now = f.now.Add(d)
	f.s.mu.Unlock()
	var l map[string]poolVM
	waitFor(f.t, what+": stable", func() bool {
		f.s.rollOnce()
		waitIdle(f.t, f.s)
		if !f.get().GetStatus().GetIsStable() {
			return false
		}
		l = f.list()
		for _, v := range l {
			want := map[string]string{"RUNNING": stRunning, "STOPPED": stTerminated, "SUSPENDED": stSuspended}[v.target]
			if v.status != want || v.action != "NONE" {
				return false
			}
		}
		return true
	})
	return l
}

func (f *standbyFixture) sizes(what string, size, stopped, suspended int32) {
	f.t.Helper()
	g := f.get()
	if g.GetTargetSize() != size || g.GetTargetStoppedSize() != stopped || g.GetTargetSuspendedSize() != suspended {
		f.t.Fatalf("%s: targetSize %d, targetStoppedSize %d, targetSuspendedSize %d; want %d, %d, %d", what, g.GetTargetSize(), g.GetTargetStoppedSize(), g.GetTargetSuspendedSize(), size, stopped, suspended)
	}
	l := byTarget(f.list())
	if len(l["RUNNING"]) != int(size) || len(l["STOPPED"]) != int(stopped) || len(l["SUSPENDED"]) != int(suspended) {
		f.t.Fatalf("%s: VMs by targetStatus %v; want %d, %d, %d", what, l, size, stopped, suspended)
	}
	ig, err := f.s.Call(http.MethodGet, standbyProject, "zones/"+standbyZone+"/instanceGroups/"+f.group, nil, nil)
	if err != nil || vpcFloat(ig["size"]) != float64(size+stopped+suspended) {
		f.t.Fatalf("%s: instance group size %v (%v), want %d", what, ig["size"], err, size+stopped+suspended)
	}
}

func sameNames(a, b map[string]poolVM) bool {
	if len(a) != len(b) {
		return false
	}
	for n := range a {
		if _, ok := b[n]; !ok {
			return false
		}
	}
	return true
}

// TestMIGStandbyPool2283 (#2283), the official compute/apiv1 REST client,
// as compute/docs/instance-groups/accelerate-mig-scale-out-with-standby-
// pools and suspended-and-stopped-vms-in-mig document it: a zonal group
// made with targetSize 2, targetStoppedSize 1, targetSuspendedSize 1 and
// standbyPolicy MANUAL with initialDelaySec 60 reads its policy back; its
// pool VMs run through their initial delay (targetStatus STOPPED and
// SUSPENDED, currentAction STOPPING and SUSPENDING, the group not stable)
// and are then stopped and suspended; a MANUAL resize up makes a new VM,
// the pool kept; in SCALE_OUT_POOL mode a resize up resumes the suspended
// VM and the pool is replenished with a new one, the next resumes that
// one, and with no suspended pool the stopped VM is started; a resize down deletes running VMs, the pool kept; lowering
// targetStoppedSize deletes the stopped VM, raising targetSuspendedSize
// makes one; targetSize and a pool's size changed together resume a
// suspended VM or stop a running one, no VM made or deleted.
func TestMIGStandbyPool2283(t *testing.T) {
	f := newStandbyFixture(t)
	f.group = "sb"
	f.must("insert")(f.igms.Insert(f.ctx, &computepb.InsertInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String("sb"), BaseInstanceName: proto.String("sb"),
			InstanceTemplate: proto.String("global/instanceTemplates/t"), TargetSize: proto.Int32(2),
			TargetStoppedSize: proto.Int32(1), TargetSuspendedSize: proto.Int32(1),
			StandbyPolicy: &computepb.InstanceGroupManagerStandbyPolicy{Mode: proto.String("MANUAL"), InitialDelaySec: proto.Int32(60)}}}))
	g := f.get()
	if sp := g.GetStandbyPolicy(); sp.GetMode() != "MANUAL" || sp.GetInitialDelaySec() != 60 {
		t.Fatalf("standbyPolicy %v", sp)
	}
	// Through the initial delay the pool VMs run, to be stopped and
	// suspended.
	waitFor(t, "the pool VMs made", func() bool {
		l := f.list()
		n := 0
		for _, v := range l {
			if v.status == stRunning {
				n++
			}
		}
		return n == 4
	})
	for n, v := range f.list() {
		want := map[string]string{"RUNNING": "NONE", "STOPPED": "STOPPING", "SUSPENDED": "SUSPENDING"}[v.target]
		if v.action != want {
			t.Fatalf("%s through its initial delay: %+v, want currentAction %s", n, v, want)
		}
	}
	f.s.rollOnce()
	waitIdle(t, f.s)
	if g := f.get(); g.GetStatus().GetIsStable() || g.GetCurrentActions().GetStopping() != 1 || g.GetCurrentActions().GetSuspending() != 1 {
		t.Fatalf("through the initial delay: status %v, currentActions %v", g.GetStatus(), g.GetCurrentActions())
	}
	first := f.settle("pool filled", 61*time.Second)
	f.sizes("pool filled", 2, 1, 1)
	pool0 := byTarget(first)
	stoppedVM, suspendedVM := pool0["STOPPED"][0], pool0["SUSPENDED"][0]

	// MANUAL: a resize up makes a new VM; the pool is left alone.
	f.resize(3)
	l := f.settle("MANUAL resize to 3", 0)
	f.sizes("MANUAL resize to 3", 3, 1, 1)
	if l[stoppedVM].target != "STOPPED" || l[suspendedVM].target != "SUSPENDED" || len(l) != 5 {
		t.Fatalf("MANUAL resize to 3 took from the pool: %v", l)
	}

	// SCALE_OUT_POOL: suspended VMs first, then stopped; then the pool is
	// replenished.
	if err := f.patch("scale out pool", &computepb.InstanceGroupManager{StandbyPolicy: &computepb.InstanceGroupManagerStandbyPolicy{Mode: proto.String("SCALE_OUT_POOL")}}); err != nil {
		t.Fatal(err)
	}
	if sp := f.get().GetStandbyPolicy(); sp.GetMode() != "SCALE_OUT_POOL" || sp.GetInitialDelaySec() != 60 {
		t.Fatalf("standbyPolicy after patching its mode: %v", sp)
	}
	f.resize(4)
	l = f.settle("scale out to 4", 61*time.Second)
	f.sizes("scale out to 4", 4, 1, 1)
	if l[suspendedVM].target != "RUNNING" || l[stoppedVM].target != "STOPPED" || len(l) != 6 {
		t.Fatalf("scale out to 4: the suspended VM %s not resumed: %v", suspendedVM, l)
	}
	// Suspended VMs go first again: the pool's new one.
	suspended2 := byTarget(l)["SUSPENDED"][0]
	f.resize(5)
	l = f.settle("scale out to 5", 61*time.Second)
	f.sizes("scale out to 5", 5, 1, 1)
	if l[suspended2].target != "RUNNING" || l[stoppedVM].target != "STOPPED" {
		t.Fatalf("scale out to 5: the suspended VM %s not resumed: %v", suspended2, l)
	}
	// With no suspended pool, a stopped VM is started.
	if err := f.patch("suspended 0", &computepb.InstanceGroupManager{TargetSuspendedSize: proto.Int32(0)}); err != nil {
		t.Fatal(err)
	}
	f.settle("suspended 0", 0)
	f.sizes("suspended 0", 5, 1, 0)
	f.resize(6)
	l = f.settle("scale out to 6", 61*time.Second)
	f.sizes("scale out to 6", 6, 1, 0)
	newStopped := byTarget(l)["STOPPED"][0]
	if l[stoppedVM].target != "RUNNING" || newStopped == stoppedVM {
		t.Fatalf("scale out to 6: the stopped VM %s not started: %v", stoppedVM, l)
	}
	if err := f.patch("suspended 1", &computepb.InstanceGroupManager{TargetSuspendedSize: proto.Int32(1)}); err != nil {
		t.Fatal(err)
	}
	l = f.settle("suspended 1", 61*time.Second)
	f.sizes("suspended 1", 6, 1, 1)
	newSuspended := byTarget(l)["SUSPENDED"][0]
	// A resize down deletes running VMs, in either mode.
	f.resize(3)
	l = f.settle("resize to 3", 0)
	f.sizes("resize to 3", 3, 1, 1)
	if l[newSuspended].target != "SUSPENDED" {
		t.Fatalf("resize down took the pool's VM: %v", l)
	}
	// The pool's sizes set directly.
	if err := f.patch("stopped 0", &computepb.InstanceGroupManager{TargetStoppedSize: proto.Int32(0)}); err != nil {
		t.Fatal(err)
	}
	f.settle("stopped 0", 0)
	f.sizes("stopped 0", 3, 0, 1)
	if err := f.patch("suspended 2", &computepb.InstanceGroupManager{TargetSuspendedSize: proto.Int32(2)}); err != nil {
		t.Fatal(err)
	}
	before := f.settle("suspended 2", 61*time.Second)
	f.sizes("suspended 2", 3, 0, 2)
	// Together: one fewer suspended, one more running: a VM resumed.
	if err := f.patch("4 running, 1 suspended", &computepb.InstanceGroupManager{TargetSize: proto.Int32(4), TargetSuspendedSize: proto.Int32(1)}); err != nil {
		t.Fatal(err)
	}
	l = f.settle("4 running, 1 suspended", 0)
	f.sizes("4 running, 1 suspended", 4, 0, 1)
	if !sameNames(before, l) {
		t.Fatalf("resuming one: VMs made or deleted: %v -> %v", before, l)
	}
	// One fewer running, one more stopped: a VM stopped.
	if err := f.patch("3 running, 1 stopped", &computepb.InstanceGroupManager{TargetSize: proto.Int32(3), TargetStoppedSize: proto.Int32(1)}); err != nil {
		t.Fatal(err)
	}
	after := f.settle("3 running, 1 stopped", 61*time.Second)
	f.sizes("3 running, 1 stopped", 3, 1, 1)
	if !sameNames(l, after) {
		t.Fatalf("stopping one: VMs made or deleted: %v -> %v", l, after)
	}
}

// TestMIGStandbyPoolRefusals2283 (#2283): scale out pool mode with a
// second instance template (a canary) is refused, either way round; a
// standby pool with repairs off, a suspended pool of GPU VMs, a mode other
// than MANUAL and SCALE_OUT_POOL, an initial delay beyond 3600 seconds and
// a negative size are refused (400); a stopped pool of GPU VMs is made.
func TestMIGStandbyPoolRefusals2283(t *testing.T) {
	f := newStandbyFixture(t)
	if _, err := f.s.Call("POST", standbyProject, "global/instanceTemplates", nil, obj{"name": "gpu", "properties": obj{"machineType": "n1-standard-4",
		"guestAccelerators": []any{map[string]any{"acceleratorType": "nvidia-tesla-t4", "acceleratorCount": 1.0}},
		"scheduling":        map[string]any{"onHostMaintenance": "TERMINATE"},
		"disks":             []any{map[string]any{"boot": true, "autoDelete": true, "initializeParams": map[string]any{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
		"networkInterfaces": []any{map[string]any{"network": "global/networks/default"}}}}); err != nil {
		t.Fatal(err)
	}
	insert := func(g *computepb.InstanceGroupManager) error {
		return f.wait(f.igms.Insert(f.ctx, &computepb.InsertInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone, InstanceGroupManagerResource: g}))
	}
	group := func(name, tpl string) *computepb.InstanceGroupManager {
		return &computepb.InstanceGroupManager{Name: proto.String(name), BaseInstanceName: proto.String(name),
			InstanceTemplate: proto.String("global/instanceTemplates/" + tpl), TargetSize: proto.Int32(0)}
	}
	refused := func(what string, err error) {
		t.Helper()
		if computeCodeOf(err) != 400 {
			t.Errorf("%s: %v, want 400", what, err)
		}
	}
	g := group("gpu", "gpu")
	g.TargetSuspendedSize = proto.Int32(1)
	refused("a suspended pool of GPU VMs", insert(g))
	g = group("gpus", "gpu")
	g.TargetStoppedSize = proto.Int32(1)
	if err := insert(g); err != nil {
		t.Fatalf("a stopped pool of GPU VMs: %v", err)
	}
	g = group("off", "t")
	g.TargetStoppedSize = proto.Int32(1)
	g.InstanceLifecyclePolicy = &computepb.InstanceGroupManagerInstanceLifecyclePolicy{DefaultActionOnFailure: proto.String("DO_NOTHING")}
	refused("a pool with repairs off", insert(g))
	for what, sp := range map[string]*computepb.InstanceGroupManagerStandbyPolicy{
		"mode POOL":            {Mode: proto.String("POOL")},
		"initialDelaySec 3601": {InitialDelaySec: proto.Int32(3601)},
		"initialDelaySec -1":   {InitialDelaySec: proto.Int32(-1)},
	} {
		g = group("bad", "t")
		g.StandbyPolicy = sp
		refused(what, insert(g))
	}
	g = group("neg", "t")
	g.TargetSuspendedSize = proto.Int32(-1)
	refused("targetSuspendedSize -1", insert(g))

	f.group = "canary"
	if _, err := f.s.Call("POST", standbyProject, "global/instanceTemplates", nil, obj{"name": "t2", "properties": f.s.res["projects/"+standbyProject+"/global/instanceTemplates/t"]["properties"]}); err != nil {
		t.Fatal(err)
	}
	g = group("canary", "t")
	g.StandbyPolicy = &computepb.InstanceGroupManagerStandbyPolicy{Mode: proto.String("SCALE_OUT_POOL")}
	if err := insert(g); err != nil {
		t.Fatal(err)
	}
	canary := []*computepb.InstanceGroupManagerVersion{{Name: proto.String("a"), InstanceTemplate: proto.String("global/instanceTemplates/t")},
		{Name: proto.String("b"), InstanceTemplate: proto.String("global/instanceTemplates/t2"), TargetSize: &computepb.FixedOrPercent{Fixed: proto.Int32(1)}}}
	refused("a canary in scale out pool mode", f.patch("canary", &computepb.InstanceGroupManager{Versions: canary}))
	if err := f.patch("manual", &computepb.InstanceGroupManager{StandbyPolicy: &computepb.InstanceGroupManagerStandbyPolicy{Mode: proto.String("MANUAL")}}); err != nil {
		t.Fatal(err)
	}
	if err := f.patch("canary", &computepb.InstanceGroupManager{Versions: canary}); err != nil {
		t.Fatalf("a canary in MANUAL mode: %v", err)
	}
	err := f.patch("scale out pool", &computepb.InstanceGroupManager{StandbyPolicy: &computepb.InstanceGroupManagerStandbyPolicy{Mode: proto.String("SCALE_OUT_POOL")}})
	refused("scale out pool mode with a canary", err)
	if err != nil && !strings.Contains(err.Error(), "second instance template") {
		t.Errorf("scale out pool mode with a canary: %v", err)
	}
	// Repairs cannot be turned off with a pool.
	f.group = "gpus"
	refused("repairs off with a stopped pool", f.patch("repairs off", &computepb.InstanceGroupManager{InstanceLifecyclePolicy: &computepb.InstanceGroupManagerInstanceLifecyclePolicy{DefaultActionOnFailure: proto.String("DO_NOTHING")}}))
}

// TestMIGStandbyAutoscaled2283 (#2283): in an autoscaled group, stopping a
// VM keeps targetSize, the group making a new VM in its place ("the MIG
// immediately creates new VMs to maintain the recommended size"), and the
// autoscaler's scale out draws from the pool in scale out pool mode.
func TestMIGStandbyAutoscaled2283(t *testing.T) {
	f := newStandbyFixture(t)
	f.group = "as"
	f.must("insert")(f.igms.Insert(f.ctx, &computepb.InsertInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String("as"), BaseInstanceName: proto.String("as"),
			InstanceTemplate: proto.String("global/instanceTemplates/t"), TargetSize: proto.Int32(2), TargetSuspendedSize: proto.Int32(1),
			StandbyPolicy: &computepb.InstanceGroupManagerStandbyPolicy{Mode: proto.String("SCALE_OUT_POOL")}}}))
	if _, err := f.s.Call("POST", standbyProject, "zones/"+standbyZone+"/autoscalers", nil, obj{"name": "as", "target": "zones/" + standbyZone + "/instanceGroupManagers/as",
		"autoscalingPolicy": obj{"minNumReplicas": 2.0, "maxNumReplicas": 5.0, "mode": "ON"}}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, f.s)
	l := f.settle("made", 0)
	f.sizes("made", 2, 0, 1)
	running := byTarget(l)["RUNNING"]
	f.must("stop")(f.igms.StopInstances(f.ctx, &computepb.StopInstancesInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone, InstanceGroupManager: "as",
		InstanceGroupManagersStopInstancesRequestResource: &computepb.InstanceGroupManagersStopInstancesRequest{Instances: []string{"zones/" + standbyZone + "/instances/" + running[0]}}}))
	l = f.settle("one stopped", 0)
	f.sizes("one stopped", 2, 1, 1)
	if l[running[0]].target != "STOPPED" || len(l) != 4 {
		t.Fatalf("after stopInstances: %v", l)
	}
	// The autoscaler's minimum raised to 3: its scale out resumes the
	// suspended VM, and the pool is replenished.
	suspended := byTarget(l)["SUSPENDED"][0]
	if _, err := f.s.Call("PATCH", standbyProject, "zones/"+standbyZone+"/autoscalers", map[string][]string{"autoscaler": {"as"}}, obj{"autoscalingPolicy": obj{"minNumReplicas": 3.0, "maxNumReplicas": 5.0, "mode": "ON"}}); err != nil {
		t.Fatal(err)
	}
	f.s.autoscaleOnce(f.ctx)
	waitIdle(t, f.s)
	l = f.settle("autoscaled to 3", 0)
	f.sizes("autoscaled to 3", 3, 1, 1)
	if l[suspended].target != "RUNNING" {
		t.Fatalf("the autoscaler's scale out did not resume %s: %v", suspended, l)
	}
}
