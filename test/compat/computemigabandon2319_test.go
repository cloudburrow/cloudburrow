//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

// createdBy is a VM's created-by metadata value, "" for none.
func createdBy(vm *computepb.Instance) string {
	for _, it := range vm.GetMetadata().GetItems() {
		if it.GetKey() == "created-by" {
			return it.GetValue()
		}
	}
	return ""
}

// TestComputeMIGAbandonInstances2319 (#2319), the official compute/apiv1
// REST client, as instanceGroupManagers.abandonInstances,
// regionInstanceGroupManagers.abandonInstances and add-remove-vms-in-mig
// document them (read 2026-11-30): of a zonal group of 2, one VM
// abandoned: the operation is DONE, the VM listed with currentAction
// ABANDONING and targetStatus ABANDONED, targetSize already 1; it then
// leaves the group (no longer listed, not in instanceGroups.listInstances)
// and keeps running outside it, its created-by metadata gone, and the
// group makes no VM to replace it. Refused (400): a VM not in the group,
// the abandoned VM again, 1001 instances. Of a regional group of 2 across
// two zones, one VM abandoned by its partial URL (zones/ZONE/instances/
// NAME): the same, targetSize 1. The abandoned VMs survive their groups'
// deletion.
// covers: compute.instanceGroupManagers.abandonInstances, compute.regionInstanceGroupManagers.abandonInstances, compute.instanceGroupManagers.listManagedInstances, compute.regionInstanceGroupManagers.listManagedInstances, compute.instanceGroups.listInstances, compute.instances.get
func TestComputeMIGAbandonInstances2319(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	project, zone, region := h.Project(), "us-central1-a", "us-central1"
	tpls, err := computeapi.NewInstanceTemplatesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	igms, _ := computeapi.NewInstanceGroupManagersRESTClient(ctx, opts...)
	rigms, _ := computeapi.NewRegionInstanceGroupManagersRESTClient(ctx, opts...)
	igs, _ := computeapi.NewInstanceGroupsRESTClient(ctx, opts...)
	vms, _ := computeapi.NewInstancesRESTClient(ctx, opts...)
	sfx := time.Now().UnixNano() % 1e6
	tpl, name, rname := fmt.Sprintf("ab-t-%d", sfx), fmt.Sprintf("ab-%d", sfx), fmt.Sprintf("rab-%d", sfx)
	do := func(what string, op *computeapi.Operation, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if err := op.Wait(ctx); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	groupTemplate(t, ctx, tpls, project, tpl, "")
	abandoned := map[string]string{} // name -> zone
	t.Cleanup(func() {
		c := context.Background()
		if op, err := igms.Delete(c, &computepb.DeleteInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name}); err == nil {
			_ = op.Wait(c)
		}
		if op, err := rigms.Delete(c, &computepb.DeleteRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: rname}); err == nil {
			_ = op.Wait(c)
		}
		for n, z := range abandoned {
			if op, err := vms.Delete(c, &computepb.DeleteInstanceRequest{Project: project, Zone: z, Instance: n}); err == nil {
				_ = op.Wait(c)
			}
		}
	})
	op, err := igms.Insert(ctx, &computepb.InsertInstanceGroupManagerRequest{Project: project, Zone: zone,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String(name), BaseInstanceName: proto.String(name),
			InstanceTemplate: proto.String("global/instanceTemplates/" + tpl), TargetSize: proto.Int32(2)}})
	do("the zonal group", op, err)
	op, err = rigms.Insert(ctx, &computepb.InsertRegionInstanceGroupManagerRequest{Project: project, Region: region,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String(rname), BaseInstanceName: proto.String(rname),
			InstanceTemplate: proto.String("global/instanceTemplates/" + tpl), TargetSize: proto.Int32(2),
			DistributionPolicy: &computepb.DistributionPolicy{Zones: []*computepb.DistributionPolicyZoneConfiguration{
				{Zone: proto.String("zones/us-central1-a")}, {Zone: proto.String("zones/us-central1-b")}}},
			UpdatePolicy: &computepb.InstanceGroupManagerUpdatePolicy{InstanceRedistributionType: proto.String("NONE")}}})
	do("the regional group", op, err)
	managed := func() map[string]*computepb.ManagedInstance {
		out := map[string]*computepb.ManagedInstance{}
		it := igms.ListManagedInstances(ctx, &computepb.ListManagedInstancesInstanceGroupManagersRequest{Project: project, Zone: zone, InstanceGroupManager: name})
		for {
			mi, err := it.Next()
			if err != nil {
				return out
			}
			out[mi.GetName()] = mi
		}
	}
	rmanaged := func() map[string]*computepb.ManagedInstance {
		out := map[string]*computepb.ManagedInstance{}
		it := rigms.ListManagedInstances(ctx, &computepb.ListManagedInstancesRegionInstanceGroupManagersRequest{Project: project, Region: region, InstanceGroupManager: rname})
		for {
			mi, err := it.Next()
			if err != nil {
				return out
			}
			out[mi.GetName()] = mi
		}
	}
	settled := func(l map[string]*computepb.ManagedInstance, n int) bool {
		if len(l) != n {
			return false
		}
		for _, mi := range l {
			if mi.GetInstanceStatus() != "RUNNING" || mi.GetCurrentAction() != "NONE" {
				return false
			}
		}
		return true
	}
	waitFor(t, "the zonal group's 2 VMs running", 10*time.Minute, func() bool { return settled(managed(), 2) })
	waitFor(t, "the regional group's 2 VMs running", 10*time.Minute, func() bool { return settled(rmanaged(), 2) })

	// Zonal.
	var gone string
	for n := range managed() {
		gone = n
		break
	}
	abandoned[gone] = zone
	abandon := func(insts ...string) error {
		op, err := igms.AbandonInstances(ctx, &computepb.AbandonInstancesInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name,
			InstanceGroupManagersAbandonInstancesRequestResource: &computepb.InstanceGroupManagersAbandonInstancesRequest{Instances: insts}})
		if err == nil {
			err = op.Wait(ctx)
		}
		return err
	}
	if err := abandon("zones/" + zone + "/instances/" + gone); err != nil {
		t.Fatalf("abandonInstances: %v", err)
	}
	if mi := managed()[gone]; mi != nil && (mi.GetCurrentAction() != "ABANDONING" || mi.GetTargetStatus() != "ABANDONED") {
		t.Fatalf("%s being abandoned: currentAction %s, targetStatus %s", gone, mi.GetCurrentAction(), mi.GetTargetStatus())
	} else if mi == nil {
		t.Logf("%s already out of the group at the first listing", gone)
	}
	g, err := igms.Get(ctx, &computepb.GetInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name})
	if err != nil || g.GetTargetSize() != 1 {
		t.Fatalf("after abandonInstances: targetSize %d, %v; want 1", g.GetTargetSize(), err)
	}
	waitFor(t, gone+" out of the group", 3*time.Minute, func() bool { _, ok := managed()[gone]; return !ok })
	vm, err := vms.Get(ctx, &computepb.GetInstanceRequest{Project: project, Zone: zone, Instance: gone})
	if err != nil || vm.GetStatus() != "RUNNING" || createdBy(vm) != "" {
		t.Fatalf("the abandoned VM: %v, status %s, created-by %q", err, vm.GetStatus(), createdBy(vm))
	}
	it := igs.ListInstances(ctx, &computepb.ListInstancesInstanceGroupsRequest{Project: project, Zone: zone, InstanceGroup: name,
		InstanceGroupsListInstancesRequestResource: &computepb.InstanceGroupsListInstancesRequest{}})
	members := 0
	for {
		iw, err := it.Next()
		if err != nil {
			break
		}
		members++
		if strings.HasSuffix(iw.GetInstance(), "/"+gone) {
			t.Fatalf("instanceGroups.listInstances still has %s", gone)
		}
	}
	if members != 1 {
		t.Fatalf("instanceGroups.listInstances: %d members, want 1", members)
	}
	// No replacement: the group stays at 1.
	time.Sleep(5 * time.Second)
	if !settled(managed(), 1) {
		t.Fatalf("after the abandon: %v", managed())
	}
	many := make([]string, 1001)
	for i := range many {
		many[i] = "zones/" + zone + "/instances/" + gone
	}
	for what, insts := range map[string][]string{"a VM not in the group": {"zones/" + zone + "/instances/no-such-vm"},
		"the abandoned VM again": {"zones/" + zone + "/instances/" + gone}, "1001 instances": many} {
		if err := abandon(insts...); computeCode(err) != 400 {
			t.Errorf("abandonInstances of %s: %v, want 400", what, err)
		}
	}

	// Regional, by the partial URL.
	var rgone, rzone string
	for n, mi := range rmanaged() {
		rgone = n
		rzone = mi.GetInstance()[strings.Index(mi.GetInstance(), "/zones/")+len("/zones/"):]
		rzone = rzone[:strings.Index(rzone, "/")]
		break
	}
	abandoned[rgone] = rzone
	op, err = rigms.AbandonInstances(ctx, &computepb.AbandonInstancesRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: rname,
		RegionInstanceGroupManagersAbandonInstancesRequestResource: &computepb.RegionInstanceGroupManagersAbandonInstancesRequest{
			Instances: []string{"zones/" + rzone + "/instances/" + rgone}}})
	do("regional abandonInstances", op, err)
	if mi := rmanaged()[rgone]; mi != nil && mi.GetCurrentAction() != "ABANDONING" {
		t.Fatalf("%s being abandoned: currentAction %s", rgone, mi.GetCurrentAction())
	}
	rg, err := rigms.Get(ctx, &computepb.GetRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: rname})
	if err != nil || rg.GetTargetSize() != 1 {
		t.Fatalf("regional after abandonInstances: targetSize %d, %v; want 1", rg.GetTargetSize(), err)
	}
	waitFor(t, rgone+" out of the regional group", 3*time.Minute, func() bool { _, ok := rmanaged()[rgone]; return !ok })
	if vm, err := vms.Get(ctx, &computepb.GetInstanceRequest{Project: project, Zone: rzone, Instance: rgone}); err != nil || vm.GetStatus() != "RUNNING" || createdBy(vm) != "" {
		t.Fatalf("the regional group's abandoned VM: %v, status %s", err, vm.GetStatus())
	}

	// The groups' deletion leaves the VMs they abandoned.
	op, err = igms.Delete(ctx, &computepb.DeleteInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name})
	do("delete the zonal group", op, err)
	op, err = rigms.Delete(ctx, &computepb.DeleteRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: rname})
	do("delete the regional group", op, err)
	for n, z := range abandoned {
		if vm, err := vms.Get(ctx, &computepb.GetInstanceRequest{Project: project, Zone: z, Instance: n}); err != nil || vm.GetStatus() != "RUNNING" {
			t.Errorf("%s after its group's deletion: %v, %s", n, err, vm.GetStatus())
		}
	}
}

// TestGcloudComputeMIGAbandonInstances2319 (#2319): the pinned gcloud
// through gcloud-setup, egress to Google blocked, as add-remove-vms-in-
// mig gives it: instance-groups managed abandon-instances NAME
// --instances=VM --zone (and --region for a regional group); describe
// then reads targetSize 0, list-instances lists no VM, and instances
// describe reads the VM RUNNING; abandon-instances of a VM no longer in
// the group fails for the zonal group and, for the regional one, reads
// MEMBER_NOT_FOUND (gcloud cannot resolve its zone).
// covers: compute.instanceGroupManagers.abandonInstances, compute.regionInstanceGroupManagers.abandonInstances
func TestGcloudComputeMIGAbandonInstances2319(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	gdir, home := t.TempDir(), t.TempDir()
	cfg := gcloudSetup(t, cli, gdir)
	run := func(args ...string) (string, error) {
		cmd := exec.Command(gcloud, append(args, "--project", h.Project(), "--quiet")...)
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+cfg, "HOME="+home)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	gc := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	tpls, err := computeapi.NewInstanceTemplatesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	const zone, region = "us-central1-a", "us-central1"
	sfx := time.Now().UnixNano() % 1e6
	tpl, name, rname := fmt.Sprintf("gab-t-%d", sfx), fmt.Sprintf("gab-%d", sfx), fmt.Sprintf("grab-%d", sfx)
	groupTemplate(t, ctx, tpls, h.Project(), tpl, "")
	var vmsLeft [][2]string // name, zone
	t.Cleanup(func() {
		_, _ = run("compute", "instance-groups", "managed", "delete", name, "--zone", zone)
		_, _ = run("compute", "instance-groups", "managed", "delete", rname, "--region", region)
		for _, v := range vmsLeft {
			_, _ = run("compute", "instances", "delete", v[0], "--zone", v[1])
		}
	})
	gc("compute", "instance-groups", "managed", "create", name, "--zone", zone, "--template", tpl, "--size", "1")
	gc("compute", "instance-groups", "managed", "create", rname, "--region", region, "--template", tpl, "--size", "1",
		"--zones", "us-central1-a,us-central1-b", "--instance-redistribution-type", "NONE")
	// vmOf waits for the group's one VM to run and returns its name and
	// zone.
	vmOf := func(loc ...string) (string, string) {
		t.Helper()
		var line string
		waitFor(t, "the group's VM running", 10*time.Minute, func() bool {
			out, err := run(append([]string{"compute", "instance-groups", "managed", "list-instances"}, append(loc, "--format=json(instance,instanceStatus,currentAction)")...)...)
			var l []struct{ Instance, InstanceStatus, CurrentAction string }
			if err != nil || json.Unmarshal([]byte(out), &l) != nil || len(l) != 1 || l[0].InstanceStatus != "RUNNING" || l[0].CurrentAction != "NONE" {
				return false
			}
			line = l[0].Instance
			return strings.Contains(line, "/zones/")
		})
		// The instance URL: .../zones/ZONE/instances/NAME.
		p := strings.Split(line, "/")
		return p[len(p)-1], p[len(p)-3]
	}
	for _, g := range []struct {
		name string
		loc  []string
	}{{name, []string{name, "--zone", zone}}, {rname, []string{rname, "--region", region}}} {
		vm, vmZone := vmOf(g.loc...)
		vmsLeft = append(vmsLeft, [2]string{vm, vmZone})
		gc(append([]string{"compute", "instance-groups", "managed", "abandon-instances"}, append(g.loc, "--instances", vm)...)...)
		if got := strings.TrimSpace(gc(append([]string{"compute", "instance-groups", "managed", "describe"}, append(g.loc, "--format=value(targetSize)")...)...)); got != "0" {
			t.Fatalf("%s: describe targetSize after abandon-instances: %q", g.name, got)
		}
		waitFor(t, vm+" out of "+g.name, 3*time.Minute, func() bool {
			out, err := run(append([]string{"compute", "instance-groups", "managed", "list-instances"}, append(g.loc, "--format=value(instance)")...)...)
			return err == nil && strings.TrimSpace(out) == ""
		})
		if got := strings.TrimSpace(gc("compute", "instances", "describe", vm, "--zone", vmZone, "--format=value(status)")); got != "RUNNING" {
			t.Fatalf("%s after abandon-instances: status %q", vm, got)
		}
		// gcloud resolves a regional group's instance names to zones from
		// the group's managed instances: one it no longer has is reported
		// MEMBER_NOT_FOUND, as gcloud's reference documents, and nothing
		// is sent. A zonal group's request is refused.
		out, err := run(append([]string{"compute", "instance-groups", "managed", "abandon-instances"}, append(g.loc, "--instances", vm)...)...)
		if g.name == rname && !strings.Contains(out, "MEMBER_NOT_FOUND") {
			t.Fatalf("%s: abandon-instances of a VM no longer in the group: %v\n%s", g.name, err, out)
		}
		if g.name == name && err == nil {
			t.Fatalf("%s: abandon-instances of a VM no longer in the group was taken:\n%s", g.name, out)
		}
	}
}
