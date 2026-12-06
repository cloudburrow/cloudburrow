package compute

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/googleapi"
	"google.golang.org/protobuf/proto"
)

// abandonCode is an abandonInstances error's HTTP status, 0 for none.
func abandonCode(err error) int {
	if err == nil {
		return 0
	}
	var ae *googleapi.Error
	if errors.As(err, &ae) {
		return ae.Code
	}
	return -1
}

// vmMeta is a VM's metadata items, key -> value.
func vmMeta(t *testing.T, s *Server, zone, name string) (obj, map[string]string) {
	t.Helper()
	o, err := s.Call(http.MethodGet, standbyProject, "zones/"+zone+"/instances/"+name, nil, nil)
	if err != nil {
		t.Fatalf("instances.get %s: %v", name, err)
	}
	out := map[string]string{}
	for _, it := range listOf(objOf(o["metadata"])["items"]) {
		out[str(objOf(it), "key")] = str(objOf(it), "value")
	}
	return o, out
}

// TestMIGAbandonInstances2319 (#2319), the official compute/apiv1 REST
// client, as instanceGroupManagers.abandonInstances and add-remove-vms-
// in-mig document it (read 2026-11-30): of a zonal group of 3, one VM
// abandoned: the operation is DONE at once, the VM listed ABANDONING with
// targetStatus ABANDONED (currentActions.abandoning 1, the group not
// stable) and targetSize already 2; no VM is made or deleted for it; once
// removed it is no longer listed, nor in the instance group, and keeps
// running outside the group, its created-by metadata gone, the rest
// (instance-template) kept; the group is stable at 2. Refused (400): a VM
// not in the group, the abandoned VM again, no instances, 1001 instances.
// Deleting the group leaves the abandoned VM.
func TestMIGAbandonInstances2319(t *testing.T) {
	f := newStandbyFixture(t)
	f.group = "ab"
	f.must("insert")(f.igms.Insert(f.ctx, &computepb.InsertInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String("ab"), BaseInstanceName: proto.String("ab"),
			InstanceTemplate: proto.String("global/instanceTemplates/t"), TargetSize: proto.Int32(3)}}))
	l := f.settle("made", 0)
	if len(l) != 3 {
		t.Fatalf("made: %v", l)
	}
	var names []string
	for n := range l {
		names = append(names, n)
	}
	gone := names[0]
	abandon := func(insts ...string) error {
		return f.wait(f.igms.AbandonInstances(f.ctx, &computepb.AbandonInstancesInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
			InstanceGroupManager: "ab", InstanceGroupManagersAbandonInstancesRequestResource: &computepb.InstanceGroupManagersAbandonInstancesRequest{Instances: insts}}))
	}
	if err := abandon("zones/" + standbyZone + "/instances/" + gone); err != nil {
		t.Fatalf("abandonInstances: %v", err)
	}
	l = f.list()
	if v := l[gone]; v.action != "ABANDONING" || v.target != "ABANDONED" || v.status != stRunning || len(l) != 3 {
		t.Fatalf("being abandoned: %v", l)
	}
	g := f.get()
	if g.GetTargetSize() != 2 || g.GetCurrentActions().GetAbandoning() != 1 || g.GetStatus().GetIsStable() {
		t.Fatalf("being abandoned: targetSize %d, currentActions %v, status %v", g.GetTargetSize(), g.GetCurrentActions(), g.GetStatus())
	}
	// The loops make or delete no VM for it meanwhile.
	f.s.rollOnce()
	waitIdle(t, f.s)
	if l := f.list(); len(l) != 3 || l[gone].action != "ABANDONING" {
		t.Fatalf("before its removal: %v", l)
	}
	// Removed: no longer listed, still running outside the group.
	l = f.settle("abandoned", abandonDelay+time.Second)
	if _, ok := l[gone]; ok || len(l) != 2 {
		t.Fatalf("after its removal: %v", l)
	}
	if g := f.get(); g.GetTargetSize() != 2 || g.GetCurrentActions().GetAbandoning() != 0 || g.GetCurrentActions().GetNone() != 2 {
		t.Fatalf("after its removal: targetSize %d, currentActions %v", g.GetTargetSize(), g.GetCurrentActions())
	}
	o, md := vmMeta(t, f.s, standbyZone, gone)
	if str(o, "status") != stRunning {
		t.Fatalf("the abandoned VM: status %s, want RUNNING", str(o, "status"))
	}
	if _, ok := md["created-by"]; ok || md["instance-template"] == "" {
		t.Fatalf("the abandoned VM's metadata: %v", md)
	}
	ig, err := f.s.Call(http.MethodPost, standbyProject, "zones/"+standbyZone+"/instanceGroups/ab/listInstances", nil, obj{})
	if err != nil {
		t.Fatal(err)
	}
	if b := fmt.Sprint(ig["items"]); strings.Contains(b, "/"+gone) || len(listOf(ig["items"])) != 2 {
		t.Fatalf("instanceGroups.listInstances: %s", b)
	}
	if ig, _ := f.s.Call(http.MethodGet, standbyProject, "zones/"+standbyZone+"/instanceGroups/ab", nil, nil); vpcFloat(ig["size"]) != 2 {
		t.Fatalf("instance group size %v, want 2", ig["size"])
	}

	// Refused: not one of the group's, again, a malformed URL, none, more
	// than 1000.
	many := make([]string, 1001)
	for i := range many {
		many[i] = fmt.Sprintf("zones/%s/instances/%s", standbyZone, names[1])
	}
	for what, insts := range map[string][]string{"a VM not in the group": {"zones/" + standbyZone + "/instances/nope"},
		"the abandoned VM again": {"zones/" + standbyZone + "/instances/" + gone}, "no instances": nil, "1001 instances": many,
		"a malformed URL": {"zones/" + standbyZone + "/instance/" + names[1] + "/x"}, "a URL that is not a VM": {"zones/" + standbyZone}} {
		if err := abandon(insts...); abandonCode(err) != 400 {
			t.Errorf("abandonInstances of %s: %v, want 400", what, err)
		}
	}
	if g := f.get(); g.GetTargetSize() != 2 {
		t.Fatalf("after the refused requests: targetSize %d", g.GetTargetSize())
	}

	// The group's deletion leaves the VM it abandoned.
	f.must("delete")(f.igms.Delete(f.ctx, &computepb.DeleteInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone, InstanceGroupManager: "ab"}))
	if o, _ := vmMeta(t, f.s, standbyZone, gone); str(o, "status") != stRunning {
		t.Fatalf("the abandoned VM after the group's deletion: %v", o["status"])
	}
}

// TestMIGAbandonRegional2319 (#2319): regionInstanceGroupManagers.
// abandonInstances through the official client, of a regional group of 2
// across two zones, the instance by its partial URL
// (zones/ZONE/instances/NAME, as the reference gives it) and by its full
// URL: ABANDONING, then out of the group, running; targetSize 0.
func TestMIGAbandonRegional2319(t *testing.T) {
	s, now, _, rigms := zoneFullFixture(t)
	ctx := context.Background()
	op, err := rigms.Insert(ctx, &computepb.InsertRegionInstanceGroupManagerRequest{Project: standbyProject, Region: "us-central1",
		InstanceGroupManagerResource: regionalGroup("rab", "EVEN", nil, 2)})
	if err == nil {
		err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
	list := func() map[string]*computepb.ManagedInstance {
		out := map[string]*computepb.ManagedInstance{}
		it := rigms.ListManagedInstances(ctx, &computepb.ListManagedInstancesRegionInstanceGroupManagersRequest{Project: standbyProject, Region: "us-central1", InstanceGroupManager: "rab"})
		for {
			mi, err := it.Next()
			if err != nil {
				return out
			}
			out[mi.GetName()] = mi
		}
	}
	waitFor(t, "two running VMs", func() bool {
		waitIdle(t, s)
		n := 0
		for _, mi := range list() {
			if mi.GetInstanceStatus() == stRunning && mi.GetCurrentAction() == "NONE" {
				n++
			}
		}
		return n == 2
	})
	var urls []string
	zones := map[string]string{}
	for n, mi := range list() {
		zones[n] = zoneOfRel(Rel(mi.GetInstance(), standbyProject))
		if len(urls) == 0 {
			urls = append(urls, "zones/"+zones[n]+"/instances/"+n)
		} else {
			urls = append(urls, mi.GetInstance())
		}
	}
	op, err = rigms.AbandonInstances(ctx, &computepb.AbandonInstancesRegionInstanceGroupManagerRequest{Project: standbyProject, Region: "us-central1",
		InstanceGroupManager: "rab", RegionInstanceGroupManagersAbandonInstancesRequestResource: &computepb.RegionInstanceGroupManagersAbandonInstancesRequest{Instances: urls}})
	if err == nil {
		err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("abandonInstances: %v", err)
	}
	for n, mi := range list() {
		if mi.GetCurrentAction() != "ABANDONING" || mi.GetTargetStatus() != "ABANDONED" {
			t.Fatalf("%s being abandoned: %v", n, mi)
		}
	}
	g, err := rigms.Get(ctx, &computepb.GetRegionInstanceGroupManagerRequest{Project: standbyProject, Region: "us-central1", InstanceGroupManager: "rab"})
	if err != nil || g.GetTargetSize() != 0 || g.GetCurrentActions().GetAbandoning() != 2 {
		t.Fatalf("being abandoned: %v, %v", g, err)
	}
	s.mu.Lock()
	*now = now.Add(abandonDelay + time.Second)
	s.mu.Unlock()
	s.rollOnce()
	waitIdle(t, s)
	if l := list(); len(l) != 0 {
		t.Fatalf("after the removal: %v", l)
	}
	for n, z := range zones {
		if o, md := vmMeta(t, s, z, n); str(o, "status") != stRunning || md["created-by"] != "" {
			t.Fatalf("%s abandoned: status %s, metadata %v", n, str(o, "status"), md)
		}
	}
}

// TestMIGAbandonStandbyPool2319 (#2319): a stopped standby pool VM
// abandoned lowers targetStoppedSize, not targetSize (targetSize counts
// the running VMs, as deleteInstances of it does, #2275); it stays
// stopped outside the group and the group makes no new pool VM; a running
// VM abandoned lowers targetSize, the pool kept.
func TestMIGAbandonStandbyPool2319(t *testing.T) {
	f := newStandbyFixture(t)
	f.group = "abs"
	f.must("insert")(f.igms.Insert(f.ctx, &computepb.InsertInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String("abs"), BaseInstanceName: proto.String("abs"),
			InstanceTemplate: proto.String("global/instanceTemplates/t"), TargetSize: proto.Int32(1), TargetStoppedSize: proto.Int32(1),
			StandbyPolicy: &computepb.InstanceGroupManagerStandbyPolicy{Mode: proto.String("MANUAL"), InitialDelaySec: proto.Int32(0)}}}))
	l := f.settle("the pool stopped", time.Second)
	p := byTarget(l)
	if len(p["STOPPED"]) != 1 || len(p["RUNNING"]) != 1 {
		t.Fatalf("the pool: %v", l)
	}
	stopped, running := p["STOPPED"][0], p["RUNNING"][0]
	abandon := func(vm string) {
		t.Helper()
		f.must("abandonInstances")(f.igms.AbandonInstances(f.ctx, &computepb.AbandonInstancesInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone,
			InstanceGroupManager: "abs", InstanceGroupManagersAbandonInstancesRequestResource: &computepb.InstanceGroupManagersAbandonInstancesRequest{
				Instances: []string{"zones/" + standbyZone + "/instances/" + vm}}}))
	}
	abandon(stopped)
	if v := f.list()[stopped]; v.action != "ABANDONING" || v.target != "ABANDONED" {
		t.Fatalf("the pool VM being abandoned: %v", v)
	}
	l = f.settle("the pool VM abandoned", abandonDelay+time.Second)
	f.sizes("the pool VM abandoned", 1, 0, 0)
	if o, md := vmMeta(t, f.s, standbyZone, stopped); str(o, "status") != stTerminated || md["created-by"] != "" {
		t.Fatalf("the abandoned pool VM: %s, %v", str(o, "status"), md)
	}
	f.must("targetStoppedSize 1")(f.igms.Patch(f.ctx, &computepb.PatchInstanceGroupManagerRequest{Project: standbyProject, Zone: standbyZone, InstanceGroupManager: "abs",
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{TargetStoppedSize: proto.Int32(1)}}))
	f.settle("the pool refilled", time.Second)
	abandon(running)
	f.settle("the running VM abandoned", abandonDelay+time.Second)
	f.sizes("the running VM abandoned", 0, 1, 0)
	if o, _ := vmMeta(t, f.s, standbyZone, running); str(o, "status") != stRunning {
		t.Fatalf("the abandoned running VM: %s", str(o, "status"))
	}
}

// TestMIGAbandonDrains2319 (#2319): with connection draining on a backend
// service of the group, an abandoned VM drains first ("it can take up to
// 60 seconds after the connection draining duration has elapsed before
// the VM instance is removed"): ABANDONING, still a member (unhealthy to the backend service),
// until the timeout passes; then out of the group, running.
func TestMIGAbandonDrains2319(t *testing.T) {
	_, _, clock, call := autohealFixture(t)
	z := "zones/us-central1-a/instanceGroupManagers"
	igm := z + "/web"
	call("POST", z, obj{"name": "web", "instanceTemplate": "global/instanceTemplates/t", "targetSize": 2,
		"namedPorts": []any{obj{"name": "http", "port": 80}}})
	group := "zones/us-central1-a/instanceGroups/web"
	call("POST", "global/backendServices", obj{"name": "bs", "loadBalancingScheme": "EXTERNAL_MANAGED", "portName": "http",
		"healthChecks": []any{"global/healthChecks/hc"}, "connectionDraining": obj{"drainingTimeoutSec": 30},
		"backends": []any{obj{"group": group}}})
	bs := "global/backendServices/bs"
	waitFor(t, "two healthy VMs", func() bool {
		h := groupHealth(call, bs, group)
		return len(h) == 2 && h[firstKey(h)] == "HEALTHY" && h[lastKey(h)] == "HEALTHY"
	})
	var gone string
	for n := range managedByName(call, igm) {
		gone = n
		break
	}
	call("POST", igm+"/abandonInstances", obj{"instances": []any{"zones/us-central1-a/instances/" + gone}})
	mi := managedByName(call, igm)[gone]
	if str(mi, "currentAction") != "ABANDONING" || str(mi, "targetStatus") != "ABANDONED" || str(mi, "instanceStatus") != stRunning {
		t.Fatalf("draining VM: %v", mi)
	}
	if h := groupHealth(call, bs, group); h[gone] != "UNHEALTHY" {
		t.Fatalf("getHealth while draining: %v", h)
	}
	if g := call("GET", igm, nil); g["targetSize"] != 1.0 || objOf(g["currentActions"])["abandoning"] != 1.0 {
		t.Fatalf("group while draining: %v %v", g["targetSize"], g["currentActions"])
	}
	time.Sleep(500 * time.Millisecond)
	if _, ok := managedByName(call, igm)[gone]; !ok {
		t.Fatal("abandoned before its drain ended")
	}
	clock.add(31 * time.Second)
	waitFor(t, "the drained VM out of the group", func() bool {
		_, ok := managedByName(call, igm)[gone]
		return !ok
	})
	vm := call("GET", "zones/us-central1-a/instances/"+gone, nil)
	if str(vm, "status") != stRunning || managerOfVM(vm) != "" {
		t.Fatalf("the abandoned VM: %v, created-by %q", vm["status"], managerOfVM(vm))
	}
	if h := groupHealth(call, bs, group); len(h) != 1 || h[gone] != "" {
		t.Fatalf("getHealth after the abandon: %v", h)
	}
}

func firstKey(m map[string]string) string {
	k := ""
	for n := range m {
		if k == "" || n < k {
			k = n
		}
	}
	return k
}

func lastKey(m map[string]string) string {
	k := ""
	for n := range m {
		if n > k {
			k = n
		}
	}
	return k
}
