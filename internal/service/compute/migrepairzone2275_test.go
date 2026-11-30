package compute

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/googleapi"
	"google.golang.org/protobuf/proto"
)

// zoneFullVMs is a VM backend whose starts fail in one zone: a zone
// without the capacity for another VM.
type zoneFullVMs struct {
	fakeVMs
	mu   *sync.Mutex
	full *string
}

func (f zoneFullVMs) Start(ctx context.Context, vm VMSpec) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if vm.Zone == *f.full {
		return errors.New("ZONE_RESOURCE_POOL_EXHAUSTED: the zone '" + vm.Zone + "' does not have enough resources available to fulfill the request")
	}
	return nil
}

func zoneFullFixture(t *testing.T) (*Server, *time.Time, func(string), *computeapi.RegionInstanceGroupManagersClient) {
	t.Helper()
	now := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)
	mu, full := &sync.Mutex{}, new(string)
	s, err := New(Options{VMs: zoneFullVMs{mu: mu, full: full}, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Call("POST", "p2275", "global/instanceTemplates", nil, obj{"name": "t", "properties": obj{"machineType": "e2-small",
		"disks":             []any{map[string]any{"boot": true, "autoDelete": true, "initializeParams": map[string]any{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
		"networkInterfaces": []any{map[string]any{"network": "global/networks/default"}}}}); err != nil {
		t.Fatal(err)
	}
	_, opts := newTestServerFrom(t, s)
	rigms, err := computeapi.NewRegionInstanceGroupManagersRESTClient(context.Background(), opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rigms.Close() })
	return s, &now, func(z string) { mu.Lock(); *full = z; mu.Unlock() }, rigms
}

func regionalGroup(name, shape string, lc *computepb.InstanceGroupManagerInstanceLifecyclePolicy, size int32) *computepb.InstanceGroupManager {
	return &computepb.InstanceGroupManager{Name: proto.String(name), BaseInstanceName: proto.String(name),
		InstanceTemplate: proto.String("global/instanceTemplates/t"), TargetSize: proto.Int32(size),
		DistributionPolicy: &computepb.DistributionPolicy{TargetShape: proto.String(shape), Zones: []*computepb.DistributionPolicyZoneConfiguration{
			{Zone: proto.String("zones/us-central1-a")}, {Zone: proto.String("zones/us-central1-b")}}},
		UpdatePolicy:            &computepb.InstanceGroupManagerUpdatePolicy{InstanceRedistributionType: proto.String("NONE")},
		InstanceLifecyclePolicy: lc}
}

func changingZone(v string) *computepb.InstanceGroupManagerInstanceLifecyclePolicy {
	return &computepb.InstanceGroupManagerInstanceLifecyclePolicy{ForceUpdateOnRepair: proto.String("YES"),
		OnRepair: &computepb.InstanceGroupManagerInstanceLifecyclePolicyOnRepair{AllowChangingZone: proto.String(v)}}
}

// TestMIGRepairChangingZoneValidation (#2275): onRepair.allowChangingZone
// YES through the official client, taken for a regional group of the
// BALANCED or ANY shape with forceUpdateOnRepair YES and read back; refused
// for a zonal group, without forceUpdateOnRepair YES, with the EVEN or
// ANY_SINGLE_ZONE shape, and on a patch turning forceUpdateOnRepair off.
func TestMIGRepairChangingZoneValidation(t *testing.T) {
	ctx := context.Background()
	s, _, _, rigms := zoneFullFixture(t)
	insert := func(g *computepb.InstanceGroupManager) error {
		op, err := rigms.Insert(ctx, &computepb.InsertRegionInstanceGroupManagerRequest{Project: "p2275", Region: "us-central1", InstanceGroupManagerResource: g})
		if err == nil {
			err = op.Wait(ctx)
		}
		return err
	}
	for _, shape := range []string{"BALANCED", "ANY"} {
		name := "ok-" + strings.ToLower(shape)
		if err := insert(regionalGroup(name, shape, changingZone("YES"), 0)); err != nil {
			t.Fatalf("%s with allowChangingZone YES: %v", shape, err)
		}
		g, err := rigms.Get(ctx, &computepb.GetRegionInstanceGroupManagerRequest{Project: "p2275", Region: "us-central1", InstanceGroupManager: name})
		if err != nil {
			t.Fatal(err)
		}
		if lc := g.GetInstanceLifecyclePolicy(); lc.GetOnRepair().GetAllowChangingZone() != "YES" || lc.GetForceUpdateOnRepair() != "YES" {
			t.Fatalf("%s read back: %v", shape, lc)
		}
	}
	for _, c := range []struct {
		what string
		g    *computepb.InstanceGroupManager
		want string
	}{
		{"EVEN", regionalGroup("bad1", "EVEN", changingZone("YES"), 0), "EVEN target distribution shape"},
		{"ANY_SINGLE_ZONE", regionalGroup("bad2", "ANY_SINGLE_ZONE", changingZone("YES"), 0), "ANY_SINGLE_ZONE target distribution shape"},
		{"no forceUpdateOnRepair", regionalGroup("bad3", "BALANCED", &computepb.InstanceGroupManagerInstanceLifecyclePolicy{
			OnRepair: &computepb.InstanceGroupManagerInstanceLifecyclePolicyOnRepair{AllowChangingZone: proto.String("YES")}}, 0), "forceUpdateOnRepair YES"},
		{"unknown value", regionalGroup("bad4", "BALANCED", changingZone("SOMETIMES"), 0), "Must be one of [YES, NO]"},
	} {
		err := insert(c.g)
		if computeCodeOf(err) != 400 || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want 400 naming %q", c.what, err, c.want)
		}
	}
	// A zonal group.
	_, z := s.Call("POST", "p2275", "zones/us-central1-a/instanceGroupManagers", nil, obj{"name": "zonal", "instanceTemplate": "global/instanceTemplates/t",
		"instanceLifecyclePolicy": obj{"forceUpdateOnRepair": "YES", "onRepair": obj{"allowChangingZone": "YES"}}})
	if z == nil || !strings.Contains(z.Error(), "only for regional managed instance groups") {
		t.Errorf("zonal group with allowChangingZone YES: %v", z)
	}
	// Patch: forceUpdateOnRepair off while changing zone is allowed.
	op, err := rigms.Patch(ctx, &computepb.PatchRegionInstanceGroupManagerRequest{Project: "p2275", Region: "us-central1", InstanceGroupManager: "ok-balanced",
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{InstanceLifecyclePolicy: &computepb.InstanceGroupManagerInstanceLifecyclePolicy{ForceUpdateOnRepair: proto.String("NO")}}})
	if err == nil {
		err = op.Wait(ctx)
	}
	if computeCodeOf(err) != 400 || !strings.Contains(err.Error(), "forceUpdateOnRepair YES") {
		t.Errorf("patch forceUpdateOnRepair NO with allowChangingZone YES: %v", err)
	}
	// NO, then both off together.
	op, err = rigms.Patch(ctx, &computepb.PatchRegionInstanceGroupManagerRequest{Project: "p2275", Region: "us-central1", InstanceGroupManager: "ok-balanced",
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{InstanceLifecyclePolicy: &computepb.InstanceGroupManagerInstanceLifecyclePolicy{ForceUpdateOnRepair: proto.String("NO"),
			OnRepair: &computepb.InstanceGroupManagerInstanceLifecyclePolicyOnRepair{AllowChangingZone: proto.String("NO")}}}})
	if err == nil {
		err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("patch both off: %v", err)
	}
	g, _ := rigms.Get(ctx, &computepb.GetRegionInstanceGroupManagerRequest{Project: "p2275", Region: "us-central1", InstanceGroupManager: "ok-balanced"})
	if lc := g.GetInstanceLifecyclePolicy(); lc.GetOnRepair().GetAllowChangingZone() != "NO" || lc.GetForceUpdateOnRepair() != "NO" {
		t.Fatalf("after patch: %v", lc)
	}
}

func computeCodeOf(err error) int {
	if err == nil {
		return 0
	}
	var ge *googleapi.Error
	if errors.As(err, &ge) {
		return ge.Code
	}
	return -1
}

// TestMIGRepairsInAnotherZone (#2275): a regional group (BALANCED,
// forceUpdateOnRepair YES, allowChangingZone YES) whose VM in
// us-central1-a is stopped outside it repairs the VM; with that zone out
// of capacity the creation fails there twice (recorded for listErrors,
// naming the VM in us-central1-a), and the VM is then made, by its name,
// in us-central1-b: its instance URL names the new zone and the group is
// stable. With allowChangingZone NO the repair stays in its zone, pending
// there, until the zone has capacity again.
func TestMIGRepairsInAnotherZone(t *testing.T) {
	ctx := context.Background()
	for _, allow := range []string{"YES", "NO"} {
		t.Run("allowChangingZone="+allow, func(t *testing.T) {
			s, now, fullZone, rigms := zoneFullFixture(t)
			op, err := rigms.Insert(ctx, &computepb.InsertRegionInstanceGroupManagerRequest{Project: "p2275", Region: "us-central1",
				InstanceGroupManagerResource: regionalGroup("web", "BALANCED", changingZone(allow), 2)})
			if err == nil {
				err = op.Wait(ctx)
			}
			if err != nil {
				t.Fatal(err)
			}
			waitIdle(t, s)
			list := func() []*computepb.ManagedInstance {
				var out []*computepb.ManagedInstance
				it := rigms.ListManagedInstances(ctx, &computepb.ListManagedInstancesRegionInstanceGroupManagersRequest{Project: "p2275", Region: "us-central1", InstanceGroupManager: "web"})
				for {
					mi, err := it.Next()
					if err != nil {
						return out
					}
					out = append(out, mi)
				}
			}
			var victim string
			for _, mi := range list() {
				if strings.Contains(mi.GetInstance(), "/zones/us-central1-a/") {
					victim = mi.GetName()
				}
			}
			if victim == "" {
				t.Fatalf("no VM in us-central1-a: %v", list())
			}
			fullZone("us-central1-a")
			if _, err := s.Call(http.MethodPost, "p2275", "zones/us-central1-a/instances/"+victim+"/stop", nil, obj{}); err != nil {
				t.Fatal(err)
			}
			waitIdle(t, s)
			for i := 0; i < 8; i++ {
				s.mu.Lock() // create goroutines read the clock under s.mu (holdDueLocked, #2283)
				*now = now.Add(time.Minute)
				s.mu.Unlock()
				retryPass(t, s)
			}
			var got *computepb.ManagedInstance
			for _, mi := range list() {
				if mi.GetName() == victim {
					got = mi
				}
			}
			if got == nil {
				t.Fatalf("%s not listed: %v", victim, list())
			}
			g, err := rigms.Get(ctx, &computepb.GetRegionInstanceGroupManagerRequest{Project: "p2275", Region: "us-central1", InstanceGroupManager: "web"})
			if err != nil {
				t.Fatal(err)
			}
			var errs []*computepb.InstanceManagedByIgmError
			it := rigms.ListErrors(ctx, &computepb.ListErrorsRegionInstanceGroupManagersRequest{Project: "p2275", Region: "us-central1", InstanceGroupManager: "web"})
			for {
				e, err := it.Next()
				if err != nil {
					break
				}
				errs = append(errs, e)
			}
			if len(errs) == 0 || !strings.HasSuffix(errs[len(errs)-1].GetInstanceActionDetails().GetInstance(), "/zones/us-central1-a/instances/"+victim) {
				t.Fatalf("listErrors = %v, want the failure in us-central1-a", errs)
			}
			if allow == "YES" {
				if !strings.HasSuffix(got.GetInstance(), "/zones/us-central1-b/instances/"+victim) || got.GetInstanceStatus() != "RUNNING" || got.GetCurrentAction() != "NONE" {
					t.Fatalf("repaired VM = %v, want %s running in us-central1-b", got, victim)
				}
				if !g.GetStatus().GetIsStable() || g.GetTargetSize() != 2 {
					t.Fatalf("group after the repair: %v", g)
				}
				if _, err := s.Call(http.MethodGet, "p2275", "zones/us-central1-a/instances/"+victim, nil, nil); err == nil {
					t.Fatal("the VM is still in us-central1-a")
				}
				return
			}
			if !strings.HasSuffix(got.GetInstance(), "/zones/us-central1-a/instances/"+victim) || got.GetCurrentAction() != "RECREATING" || g.GetStatus().GetIsStable() {
				t.Fatalf("with allowChangingZone NO: %v; group %v", got, g)
			}
			fullZone("")
			for i := 0; i < 3; i++ {
				s.mu.Lock() // create goroutines read the clock under s.mu (holdDueLocked, #2283)
				*now = now.Add(time.Minute)
				s.mu.Unlock()
				retryPass(t, s)
			}
			for _, mi := range list() {
				if mi.GetName() == victim && (!strings.Contains(mi.GetInstance(), "/zones/us-central1-a/") || mi.GetInstanceStatus() != "RUNNING") {
					t.Fatalf("after the zone has capacity again: %v", mi)
				}
			}
		})
	}
}

// TestMIGStoppedAndSuspendedSizes (#2275): through the official client,
// stopInstances lowers targetSize and raises targetStoppedSize,
// suspendInstances does the same with targetSuspendedSize, and
// startInstances and resumeInstances undo them; the group stays stable
// without making a VM in place of the stopped one, its instance group's
// size counting them all; a resize down deletes a running VM, not the
// stopped one; deleteInstances of the stopped one lowers
// targetStoppedSize; only running VMs are stopped or suspended and only
// stopped ones started; with repairs off VMs cannot be stopped; a bad
// size or standby policy is refused (400; the pool itself, #2283, in
// migstandby2283_test.go).
func TestMIGStoppedAndSuspendedSizes(t *testing.T) {
	ctx := context.Background()
	s, _, _, _ := zoneFullFixture(t)
	_, opts := newTestServerFrom(t, s)
	igms, err := computeapi.NewInstanceGroupManagersRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer igms.Close()
	const project, zone = "p2275", "us-central1-a"
	wait := func(op *computeapi.Operation, err error) error {
		if err == nil {
			err = op.Wait(ctx)
		}
		waitIdle(t, s)
		return err
	}
	must := func(what string) func(*computeapi.Operation, error) {
		return func(op *computeapi.Operation, err error) {
			t.Helper()
			if err := wait(op, err); err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
	}
	must("insert")(igms.Insert(ctx, &computepb.InsertInstanceGroupManagerRequest{Project: project, Zone: zone,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String("pool"), BaseInstanceName: proto.String("pool"),
			InstanceTemplate: proto.String("global/instanceTemplates/t"), TargetSize: proto.Int32(3)}}))
	get := func() *computepb.InstanceGroupManager {
		t.Helper()
		g, err := igms.Get(ctx, &computepb.GetInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: "pool"})
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	sizes := func(what string, size, stopped, suspended int32) {
		t.Helper()
		var g *computepb.InstanceGroupManager
		waitFor(t, what+": the group stable", func() bool { g = get(); return g.GetStatus().GetIsStable() })
		if g.TargetStoppedSize == nil || g.TargetSuspendedSize == nil || g.GetTargetSize() != size || g.GetTargetStoppedSize() != stopped || g.GetTargetSuspendedSize() != suspended {
			t.Fatalf("%s: targetSize %d, targetStoppedSize %v, targetSuspendedSize %v; want %d, %d, %d", what, g.GetTargetSize(), g.TargetStoppedSize, g.TargetSuspendedSize, size, stopped, suspended)
		}
		ig, err := s.Call(http.MethodGet, project, "zones/"+zone+"/instanceGroups/pool", nil, nil)
		if err != nil || vpcFloat(ig["size"]) != float64(size+stopped+suspended) {
			t.Fatalf("%s: instance group size %v (%v), want %d", what, ig["size"], err, size+stopped+suspended)
		}
	}
	sizes("inserted", 3, 0, 0)
	names := func() map[string]string {
		out := map[string]string{}
		it := igms.ListManagedInstances(ctx, &computepb.ListManagedInstancesInstanceGroupManagersRequest{Project: project, Zone: zone, InstanceGroupManager: "pool"})
		for {
			mi, err := it.Next()
			if err != nil {
				return out
			}
			out[mi.GetName()] = mi.GetInstanceStatus()
		}
	}
	var vms []string
	for n := range names() {
		vms = append(vms, n)
	}
	url := func(n string) string { return "zones/" + zone + "/instances/" + n }
	stop := func(n string) error {
		return wait(igms.StopInstances(ctx, &computepb.StopInstancesInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: "pool",
			InstanceGroupManagersStopInstancesRequestResource: &computepb.InstanceGroupManagersStopInstancesRequest{Instances: []string{url(n)}}}))
	}
	start := func(n string) error {
		return wait(igms.StartInstances(ctx, &computepb.StartInstancesInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: "pool",
			InstanceGroupManagersStartInstancesRequestResource: &computepb.InstanceGroupManagersStartInstancesRequest{Instances: []string{url(n)}}}))
	}
	if err := stop(vms[0]); err != nil {
		t.Fatal(err)
	}
	sizes("one stopped", 2, 1, 0)
	if got := names(); len(got) != 3 || got[vms[0]] != stTerminated {
		t.Fatalf("after stopInstances: %v", got)
	}
	if err := stop(vms[0]); computeCodeOf(err) != 400 {
		t.Errorf("stopInstances of a stopped VM: %v", err)
	}
	if err := start(vms[1]); computeCodeOf(err) != 400 {
		t.Errorf("startInstances of a running VM: %v", err)
	}
	must("suspend")(igms.SuspendInstances(ctx, &computepb.SuspendInstancesInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: "pool",
		InstanceGroupManagersSuspendInstancesRequestResource: &computepb.InstanceGroupManagersSuspendInstancesRequest{Instances: []string{url(vms[1])}}}))
	sizes("one suspended", 1, 1, 1)
	must("resume")(igms.ResumeInstances(ctx, &computepb.ResumeInstancesInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: "pool",
		InstanceGroupManagersResumeInstancesRequestResource: &computepb.InstanceGroupManagersResumeInstancesRequest{Instances: []string{url(vms[1])}}}))
	sizes("resumed", 2, 1, 0)
	// A resize down deletes a running VM, the stopped one kept.
	must("resize")(igms.Resize(ctx, &computepb.ResizeInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: "pool", Size: 1}))
	sizes("resized to 1", 1, 1, 0)
	if got := names(); len(got) != 2 || got[vms[0]] != stTerminated {
		t.Fatalf("after resize: %v", got)
	}
	if err := start(vms[0]); err != nil {
		t.Fatal(err)
	}
	sizes("started", 2, 0, 0)
	if err := stop(vms[0]); err != nil {
		t.Fatal(err)
	}
	must("deleteInstances")(igms.DeleteInstances(ctx, &computepb.DeleteInstancesInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: "pool",
		InstanceGroupManagersDeleteInstancesRequestResource: &computepb.InstanceGroupManagersDeleteInstancesRequest{Instances: []string{url(vms[0])}}}))
	sizes("stopped VM deleted", 1, 0, 0)
	// The standby pool the group fills itself (#2283): its policy is
	// checked (the rest in migstandby2283_test.go).
	for what, g := range map[string]*computepb.InstanceGroupManager{
		"targetStoppedSize -1": {TargetStoppedSize: proto.Int32(-1)},
		"standbyPolicy.mode":   {StandbyPolicy: &computepb.InstanceGroupManagerStandbyPolicy{Mode: proto.String("POOL")}},
		"initialDelaySec 3601": {StandbyPolicy: &computepb.InstanceGroupManagerStandbyPolicy{InitialDelaySec: proto.Int32(3601)}},
	} {
		if err := wait(igms.Patch(ctx, &computepb.PatchInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: "pool", InstanceGroupManagerResource: g})); computeCodeOf(err) != 400 {
			t.Errorf("patch %s: %v, want 400", what, err)
		}
	}
	must("patch the same sizes")(igms.Patch(ctx, &computepb.PatchInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: "pool",
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{TargetStoppedSize: proto.Int32(0), TargetSuspendedSize: proto.Int32(0),
			StandbyPolicy: &computepb.InstanceGroupManagerStandbyPolicy{Mode: proto.String("MANUAL")}}}))
	// Repairs off: no VM can be stopped.
	must("repairs off")(igms.Patch(ctx, &computepb.PatchInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: "pool",
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{InstanceLifecyclePolicy: &computepb.InstanceGroupManagerInstanceLifecyclePolicy{DefaultActionOnFailure: proto.String("DO_NOTHING")}}}))
	var left string
	for n := range names() {
		left = n
	}
	if err := stop(left); computeCodeOf(err) != 400 || !strings.Contains(err.Error(), "repairs turned off") {
		t.Errorf("stopInstances with repairs off: %v", err)
	}
}

// TestMIGEvenProactiveRefusesStandbyVerbs (#2275): a regional group of
// the EVEN shape with proactive redistribution cannot stop specific VMs.
func TestMIGEvenProactiveRefusesStandbyVerbs(t *testing.T) {
	s, _, _, _ := zoneFullFixture(t)
	if _, err := s.Call("POST", "p2275", "regions/us-central1/instanceGroupManagers", nil, obj{"name": "even", "instanceTemplate": "global/instanceTemplates/t", "targetSize": 1.0}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, s)
	out, err := s.Call("POST", "p2275", "regions/us-central1/instanceGroupManagers/even/listManagedInstances", nil, obj{})
	if err != nil {
		t.Fatal(err)
	}
	vm := str(objOf(listOf(out["managedInstances"])[0]), "instance")
	_, err = s.Call("POST", "p2275", "regions/us-central1/instanceGroupManagers/even/stopInstances", nil, obj{"instances": []any{vm}})
	if err == nil || !strings.Contains(err.Error(), "proactive instance redistribution") {
		t.Fatalf("stopInstances in an EVEN, PROACTIVE group: %v", err)
	}
}
