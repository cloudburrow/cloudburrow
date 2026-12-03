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

// poolNames are the VM names target pool name lists, sorted.
func poolNames(t *testing.T, s *Server, region, name string) []string {
	t.Helper()
	o, err := s.Call(http.MethodGet, standbyProject, "regions/"+region+"/targetPools/"+name, nil, nil)
	if err != nil {
		t.Fatalf("targetPools.get %s: %v", name, err)
	}
	var out []string
	for _, e := range listOf(o["instances"]) {
		s, _ := e.(string)
		out = append(out, lastSeg(s))
	}
	sort.Strings(out)
	return out
}

func tpVMNames(l map[string]poolVM) []string {
	var out []string
	for n := range l {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func tpSame(a, b []string) bool { return strings.Join(a, ",") == strings.Join(b, ",") }

// TestMIGTargetPools2319 (#2319), the official compute/apiv1 REST client,
// as instanceGroupManagers (targetPools), setTargetPools, patch and
// add-remove-vms-in-mig document them (read 2026-12-02): a zonal group
// made with a target pool puts its VMs in it, and the VM a resize makes;
// a pool of another region or one that does not exist is refused, and a
// stale fingerprint (412); setTargetPools puts every VM in the new pools
// (DONE at once, a new fingerprint), patch's targetPools replaces them
// (the VMs leave the pools dropped), an empty list clears them; a VM made
// again (recreateInstances) stays in its pool; abandonInstances takes the
// VM out of the group's pools but not out of one it was assigned to by
// hand; deleteInstances takes it out of every pool; deleting the group
// takes its VMs out.
func TestMIGTargetPools2319(t *testing.T) {
	f := newStandbyFixture(t)
	f.group = "tp"
	for _, p := range []struct{ region, name string }{{"us-central1", "tp1"}, {"us-central1", "tp2"}, {"europe-west1", "far"}} {
		if _, err := f.s.Call(http.MethodPost, standbyProject, "regions/"+p.region+"/targetPools", nil, obj{"name": p.name}); err != nil {
			t.Fatalf("targetPools.insert %s: %v", p.name, err)
		}
	}
	waitIdle(t, f.s)
	insert := func(name string, pools ...string) error {
		return f.wait(f.igms.Insert(f.ctx, &computepb.InsertInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
			InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String(name), BaseInstanceName: proto.String(name),
				InstanceTemplate: proto.String("global/instanceTemplates/t"), TargetSize: proto.Int32(2), TargetPools: pools}}))
	}
	if err := insert("tpfar", "regions/europe-west1/targetPools/far"); abandonCode(err) != 400 {
		t.Fatalf("insert with a pool of another region: %v, want 400", err)
	}
	if err := insert("tpnone", "regions/us-central1/targetPools/nope"); abandonCode(err) != 404 {
		t.Fatalf("insert with a pool that does not exist: %v, want 404", err)
	}
	if err := insert("tp", "regions/us-central1/targetPools/tp1"); err != nil {
		t.Fatalf("insert: %v", err)
	}
	l := f.settle("made", 0)
	vms := tpVMNames(l)
	if len(vms) != 2 || !tpSame(poolNames(t, f.s, "us-central1", "tp1"), vms) {
		t.Fatalf("tp1 after insert: %v, want %v", poolNames(t, f.s, "us-central1", "tp1"), vms)
	}
	g := f.get()
	if tp := g.GetTargetPools(); len(tp) != 1 || !strings.HasSuffix(tp[0], "/projects/"+standbyProject+"/regions/us-central1/targetPools/tp1") || !strings.HasPrefix(tp[0], "http") {
		t.Fatalf("targetPools %v", tp)
	}
	f.resize(3)
	vms = tpVMNames(f.settle("resized", 0))
	if !tpSame(poolNames(t, f.s, "us-central1", "tp1"), vms) {
		t.Fatalf("tp1 after the resize: %v, want %v", poolNames(t, f.s, "us-central1", "tp1"), vms)
	}
	a, b, c := vms[0], vms[1], vms[2]
	// a is assigned to tp2 by hand.
	if _, err := f.s.Call(http.MethodPost, standbyProject, "regions/us-central1/targetPools/tp2/addInstance", nil,
		obj{"instances": []any{obj{"instance": "zones/" + standbyZone + "/instances/" + a}}}); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, f.s)
	set := func(fp string, pools ...string) error {
		return f.wait(f.igms.SetTargetPools(f.ctx, &computepb.SetTargetPoolsInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
			InstanceGroupManager: "tp", InstanceGroupManagersSetTargetPoolsRequestResource: &computepb.InstanceGroupManagersSetTargetPoolsRequest{
				TargetPools: pools, Fingerprint: proto.String(fp)}}))
	}
	if err := set("c3RhbGU=", "regions/us-central1/targetPools/tp2"); abandonCode(err) != 412 {
		t.Fatalf("setTargetPools with a stale fingerprint: %v, want 412", err)
	}
	if err := set(g.GetFingerprint(), "regions/europe-west1/targetPools/far"); abandonCode(err) != 400 {
		t.Fatalf("setTargetPools with a pool of another region: %v, want 400", err)
	}
	fp := f.get().GetFingerprint()
	if err := set(fp, "regions/us-central1/targetPools/tp1", "https://compute.googleapis.com/compute/v1/projects/"+standbyProject+"/regions/us-central1/targetPools/tp2"); err != nil {
		t.Fatalf("setTargetPools: %v", err)
	}
	if g := f.get(); len(g.GetTargetPools()) != 2 || g.GetFingerprint() == fp {
		t.Fatalf("after setTargetPools: targetPools %v, fingerprint %s (was %s)", g.GetTargetPools(), g.GetFingerprint(), fp)
	}
	for _, p := range []string{"tp1", "tp2"} {
		if got := poolNames(t, f.s, "us-central1", p); !tpSame(got, vms) {
			t.Fatalf("%s after setTargetPools: %v, want %v", p, got, vms)
		}
	}

	// Abandoned: out of the group's pools, not out of the one it was
	// assigned to by hand.
	if err := f.wait(f.igms.AbandonInstances(f.ctx, &computepb.AbandonInstancesInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
		InstanceGroupManager: "tp", InstanceGroupManagersAbandonInstancesRequestResource: &computepb.InstanceGroupManagersAbandonInstancesRequest{
			Instances: []string{"zones/" + standbyZone + "/instances/" + a}}})); err != nil {
		t.Fatal(err)
	}
	f.settle("abandoned", abandonDelay+time.Second)
	if got := poolNames(t, f.s, "us-central1", "tp1"); !tpSame(got, []string{b, c}) {
		t.Fatalf("tp1 after the abandon: %v, want %v", got, []string{b, c})
	}
	if got := poolNames(t, f.s, "us-central1", "tp2"); !tpSame(got, vms) {
		t.Fatalf("tp2 after the abandon: %v, want %v (a kept: assigned by hand)", got, vms)
	}

	// Deleted: out of every pool.
	f.must("deleteInstances")(f.igms.DeleteInstances(f.ctx, &computepb.DeleteInstancesInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
		InstanceGroupManager: "tp", InstanceGroupManagersDeleteInstancesRequestResource: &computepb.InstanceGroupManagersDeleteInstancesRequest{
			Instances: []string{"zones/" + standbyZone + "/instances/" + b}}}))
	f.settle("deleted", 0)
	if got := poolNames(t, f.s, "us-central1", "tp1"); !tpSame(got, []string{c}) {
		t.Fatalf("tp1 after deleteInstances: %v", got)
	}
	if got := poolNames(t, f.s, "us-central1", "tp2"); !tpSame(got, []string{a, c}) {
		t.Fatalf("tp2 after deleteInstances: %v", got)
	}

	// Patch's targetPools replaces them.
	if err := f.patch("pools", &computepb.InstanceGroupManager{Fingerprint: proto.String(f.get().GetFingerprint()),
		TargetPools: []string{"regions/us-central1/targetPools/tp1"}}); err != nil {
		t.Fatalf("patch targetPools: %v", err)
	}
	f.settle("patched", 0)
	if got := poolNames(t, f.s, "us-central1", "tp2"); !tpSame(got, []string{a}) {
		t.Fatalf("tp2 after the patch: %v, want only %s", got, a)
	}
	if got := poolNames(t, f.s, "us-central1", "tp1"); !tpSame(got, []string{c}) {
		t.Fatalf("tp1 after the patch: %v", got)
	}

	// A VM made again stays in its pool.
	f.must("recreateInstances")(f.igms.RecreateInstances(f.ctx, &computepb.RecreateInstancesInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
		InstanceGroupManager: "tp", InstanceGroupManagersRecreateInstancesRequestResource: &computepb.InstanceGroupManagersRecreateInstancesRequest{
			Instances: []string{"zones/" + standbyZone + "/instances/" + c}}}))
	f.settle("recreated", 0)
	if got := poolNames(t, f.s, "us-central1", "tp1"); !tpSame(got, []string{c}) {
		t.Fatalf("tp1 after recreateInstances: %v", got)
	}

	// An empty list clears them (fingerprint optional).
	if err := f.wait(f.igms.SetTargetPools(f.ctx, &computepb.SetTargetPoolsInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
		InstanceGroupManager: "tp", InstanceGroupManagersSetTargetPoolsRequestResource: &computepb.InstanceGroupManagersSetTargetPoolsRequest{}})); err != nil {
		t.Fatalf("setTargetPools []: %v", err)
	}
	if g := f.get(); len(g.GetTargetPools()) != 0 {
		t.Fatalf("after clearing: %v", g.GetTargetPools())
	}
	if got := poolNames(t, f.s, "us-central1", "tp1"); len(got) != 0 {
		t.Fatalf("tp1 after clearing: %v", got)
	}
	// Set again, then the group deleted: its VMs leave the pool.
	if err := set(f.get().GetFingerprint(), "regions/us-central1/targetPools/tp1"); err != nil {
		t.Fatal(err)
	}
	if got := poolNames(t, f.s, "us-central1", "tp1"); !tpSame(got, []string{c}) {
		t.Fatalf("tp1 set again: %v", got)
	}
	f.must("delete")(f.igms.Delete(f.ctx, &computepb.DeleteInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone, InstanceGroupManager: "tp"}))
	waitIdle(t, f.s)
	if got := poolNames(t, f.s, "us-central1", "tp1"); len(got) != 0 {
		t.Fatalf("tp1 after the group's deletion: %v", got)
	}
	if got := poolNames(t, f.s, "us-central1", "tp2"); !tpSame(got, []string{a}) {
		t.Fatalf("tp2 after the group's deletion: %v", got)
	}
}

// TestMIGTargetPoolsRegional2319 (#2319): regionInstanceGroupManagers with
// targetPools on insert, and setTargetPools, through the official client:
// both VMs (two zones) join the pool, then move to the new pool, the
// group's existing VMs included (the resource's "automatically apply to
// all of the instances"); a pool of another region is refused.
func TestMIGTargetPoolsRegional2319(t *testing.T) {
	s, _, _, rigms := zoneFullFixture(t)
	ctx := context.Background()
	for _, p := range []struct{ region, name string }{{"us-central1", "rp1"}, {"us-central1", "rp2"}, {"europe-west1", "far"}} {
		if _, err := s.Call(http.MethodPost, standbyProject, "regions/"+p.region+"/targetPools", nil, obj{"name": p.name}); err != nil {
			t.Fatal(err)
		}
	}
	waitIdle(t, s)
	wait := func(op *computeapi.Operation, err error) error {
		if err == nil {
			err = op.Wait(ctx)
		}
		return err
	}
	g := regionalGroup("rtp", "EVEN", nil, 2)
	g.TargetPools = []string{"regions/us-central1/targetPools/rp1"}
	if err := wait(rigms.Insert(ctx, &computepb.InsertRegionInstanceGroupManagerRequest{Project: standbyProject, Region: "us-central1", InstanceGroupManagerResource: g})); err != nil {
		t.Fatal(err)
	}
	var vms []string
	waitFor(t, "two VMs in rp1", func() bool {
		s.rollOnce()
		waitIdle(t, s)
		vms = poolNames(t, s, "us-central1", "rp1")
		return len(vms) == 2
	})
	set := func(pools ...string) error {
		return wait(rigms.SetTargetPools(ctx, &computepb.SetTargetPoolsRegionInstanceGroupManagerRequest{Project: standbyProject, Region: "us-central1",
			InstanceGroupManager: "rtp", RegionInstanceGroupManagersSetTargetPoolsRequestResource: &computepb.RegionInstanceGroupManagersSetTargetPoolsRequest{TargetPools: pools}}))
	}
	if err := set("regions/europe-west1/targetPools/far"); abandonCode(err) != 400 {
		t.Fatalf("regional setTargetPools with a pool of another region: %v, want 400", err)
	}
	if err := set("regions/us-central1/targetPools/rp2"); err != nil {
		t.Fatal(err)
	}
	if got := poolNames(t, s, "us-central1", "rp2"); !tpSame(got, vms) {
		t.Fatalf("rp2: %v, want %v", got, vms)
	}
	if got := poolNames(t, s, "us-central1", "rp1"); len(got) != 0 {
		t.Fatalf("rp1 after the move: %v", got)
	}
	rg, err := rigms.Get(ctx, &computepb.GetRegionInstanceGroupManagerRequest{Project: standbyProject, Region: "us-central1", InstanceGroupManager: "rtp"})
	if err != nil || len(rg.GetTargetPools()) != 1 || !strings.HasSuffix(rg.GetTargetPools()[0], "/targetPools/rp2") {
		t.Fatalf("regional group: %v, %v", rg.GetTargetPools(), err)
	}
}
