//go:build compat

package compat

import (
	"context"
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

func repairZonePolicy(v string) *computepb.InstanceGroupManagerInstanceLifecyclePolicy {
	return &computepb.InstanceGroupManagerInstanceLifecyclePolicy{ForceUpdateOnRepair: proto.String("YES"),
		OnRepair: &computepb.InstanceGroupManagerInstanceLifecyclePolicyOnRepair{AllowChangingZone: proto.String(v)}}
}

// TestComputeMIGRepairZone2275 (#2275), the official compute/apiv1 REST
// clients, as compute/docs/instance-groups/repair-vm-in-alternate-zone
// documents it: a regional group (us-central1-a and -b, BALANCED,
// redistribution NONE) of two debian-12 VMs with forceUpdateOnRepair YES
// and onRepair.allowChangingZone YES is made and reads the policy back;
// YES is refused (400) for the EVEN shape, without forceUpdateOnRepair YES
// and for a zonal group. A VM stopped with instances.stop is repaired by
// its name and the group is stable (its zone has the capacity here, so it
// stays in it; the move to another zone when a zone cannot make it runs in
// the unit test TestMIGRepairsInAnotherZone). regionInstanceGroupManagers
// stopInstances moves the VM from targetSize to targetStoppedSize, the
// regional instance group still counting it, and startInstances moves it
// back; a running VM is refused for startInstances (400). Patched to NO,
// the policy reads NO.
// covers: compute.regionInstanceGroupManagers.insert, compute.regionInstanceGroupManagers.get, compute.regionInstanceGroupManagers.patch, compute.regionInstanceGroupManagers.listManagedInstances, compute.regionInstanceGroupManagers.stopInstances, compute.regionInstanceGroupManagers.startInstances, compute.regionInstanceGroupManagers.delete, compute.regionInstanceGroups.get, compute.instanceGroupManagers.insert, compute.instances.stop
func TestComputeMIGRepairZone2275(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	project, region := h.Project(), "us-central1"
	tpls, err := computeapi.NewInstanceTemplatesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	rigms, _ := computeapi.NewRegionInstanceGroupManagersRESTClient(ctx, opts...)
	rigs, _ := computeapi.NewRegionInstanceGroupsRESTClient(ctx, opts...)
	igms, _ := computeapi.NewInstanceGroupManagersRESTClient(ctx, opts...)
	vms, _ := computeapi.NewInstancesRESTClient(ctx, opts...)
	sfx := time.Now().UnixNano() % 1e6
	n := func(s string) string { return fmt.Sprintf("rz-%s-%d", s, sfx) }
	do := func(what string, op *computeapi.Operation, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if err := op.Wait(ctx); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	groupTemplate(t, ctx, tpls, project, n("t"), "")
	group := func(name, shape string, lc *computepb.InstanceGroupManagerInstanceLifecyclePolicy, size int32) *computepb.InstanceGroupManager {
		return &computepb.InstanceGroupManager{Name: proto.String(name), BaseInstanceName: proto.String(name),
			InstanceTemplate: proto.String("global/instanceTemplates/" + n("t")), TargetSize: proto.Int32(size),
			DistributionPolicy: &computepb.DistributionPolicy{TargetShape: proto.String(shape), Zones: []*computepb.DistributionPolicyZoneConfiguration{
				{Zone: proto.String("zones/us-central1-a")}, {Zone: proto.String("zones/us-central1-b")}}},
			UpdatePolicy:            &computepb.InstanceGroupManagerUpdatePolicy{InstanceRedistributionType: proto.String("NONE")},
			InstanceLifecyclePolicy: lc}
	}
	for what, g := range map[string]*computepb.InstanceGroupManager{
		"the EVEN shape": group(n("even"), "EVEN", repairZonePolicy("YES"), 0),
		"no forceUpdateOnRepair": group(n("nof"), "BALANCED", &computepb.InstanceGroupManagerInstanceLifecyclePolicy{
			OnRepair: &computepb.InstanceGroupManagerInstanceLifecyclePolicyOnRepair{AllowChangingZone: proto.String("YES")}}, 0),
	} {
		if _, err := rigms.Insert(ctx, &computepb.InsertRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManagerResource: g}); computeCode(err) != 400 {
			t.Fatalf("allowChangingZone YES with %s: %v, want 400", what, err)
		}
	}
	if _, err := igms.Insert(ctx, &computepb.InsertInstanceGroupManagerRequest{Project: project, Zone: "us-central1-a",
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String(n("zonal")), InstanceTemplate: proto.String("global/instanceTemplates/" + n("t")),
			TargetSize: proto.Int32(0), InstanceLifecyclePolicy: repairZonePolicy("YES")}}); computeCode(err) != 400 {
		t.Fatalf("allowChangingZone YES for a zonal group: %v, want 400", err)
	}

	op, err := rigms.Insert(ctx, &computepb.InsertRegionInstanceGroupManagerRequest{Project: project, Region: region,
		InstanceGroupManagerResource: group(n("web"), "BALANCED", repairZonePolicy("YES"), 2)})
	do("the group", op, err)
	t.Cleanup(func() {
		c := context.Background()
		if op, err := rigms.Delete(c, &computepb.DeleteRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: n("web")}); err == nil {
			_ = op.Wait(c)
		}
	})
	get := func() *computepb.InstanceGroupManager {
		g, err := rigms.Get(ctx, &computepb.GetRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: n("web")})
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	if lc := get().GetInstanceLifecyclePolicy(); lc.GetOnRepair().GetAllowChangingZone() != "YES" || lc.GetForceUpdateOnRepair() != "YES" {
		t.Fatalf("instanceLifecyclePolicy read back: %v", lc)
	}
	managed := func() map[string]*computepb.ManagedInstance {
		out := map[string]*computepb.ManagedInstance{}
		it := rigms.ListManagedInstances(ctx, &computepb.ListManagedInstancesRegionInstanceGroupManagersRequest{Project: project, Region: region, InstanceGroupManager: n("web")})
		for {
			mi, err := it.Next()
			if err != nil {
				return out
			}
			out[mi.GetName()] = mi
		}
	}
	waitFor(t, "two VMs running", 10*time.Minute, func() bool {
		ms := managed()
		for _, mi := range ms {
			if mi.GetInstanceStatus() != "RUNNING" || mi.GetCurrentAction() != "NONE" {
				return false
			}
		}
		return len(ms) == 2 && get().GetStatus().GetIsStable()
	})
	var name, zone string
	var id uint64
	for nm, mi := range managed() {
		p := strings.Split(mi.GetInstance(), "/")
		name, zone, id = nm, p[len(p)-3], mi.GetId()
	}

	// A VM stopped outside the group is repaired by its name.
	op, err = vms.Stop(ctx, &computepb.StopInstanceRequest{Project: project, Zone: zone, Instance: name})
	do("instances.stop", op, err)
	waitFor(t, name+" repaired", 10*time.Minute, func() bool {
		mi := managed()[name]
		return mi != nil && mi.GetId() != id && mi.GetInstanceStatus() == "RUNNING" && mi.GetCurrentAction() == "NONE"
	})
	waitFor(t, "the group stable after the repair", 5*time.Minute, func() bool { return get().GetStatus().GetIsStable() })
	mi := managed()[name]
	p := strings.Split(mi.GetInstance(), "/")
	zone = p[len(p)-3]
	if zone != "us-central1-a" && zone != "us-central1-b" {
		t.Fatalf("repaired VM %s outside the group's zones", mi.GetInstance())
	}

	// stopInstances: targetSize to targetStoppedSize; startInstances back.
	url := []string{"zones/" + zone + "/instances/" + name}
	if _, err := rigms.StartInstances(ctx, &computepb.StartInstancesRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: n("web"),
		RegionInstanceGroupManagersStartInstancesRequestResource: &computepb.RegionInstanceGroupManagersStartInstancesRequest{Instances: url}}); computeCode(err) != 400 {
		t.Fatalf("startInstances of a running VM: %v, want 400", err)
	}
	op, err = rigms.StopInstances(ctx, &computepb.StopInstancesRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: n("web"),
		RegionInstanceGroupManagersStopInstancesRequestResource: &computepb.RegionInstanceGroupManagersStopInstancesRequest{Instances: url}})
	do("stopInstances", op, err)
	waitFor(t, name+" stopped by its group", 5*time.Minute, func() bool {
		mi := managed()[name]
		return mi.GetInstanceStatus() == "TERMINATED" && mi.GetCurrentAction() == "NONE"
	})
	waitFor(t, "the group stable with a stopped VM", 5*time.Minute, func() bool { return get().GetStatus().GetIsStable() })
	if g := get(); g.GetTargetSize() != 1 || g.TargetStoppedSize == nil || g.GetTargetStoppedSize() != 1 || g.GetTargetSuspendedSize() != 0 {
		t.Fatalf("after stopInstances: targetSize %d, targetStoppedSize %v, targetSuspendedSize %d; want 1, 1, 0", g.GetTargetSize(), g.TargetStoppedSize, g.GetTargetSuspendedSize())
	}
	if ig, err := rigs.Get(ctx, &computepb.GetRegionInstanceGroupRequest{Project: project, Region: region, InstanceGroup: n("web")}); err != nil || ig.GetSize() != 2 {
		t.Fatalf("regionInstanceGroups.get with a stopped VM: %v, %v; want size 2", ig.GetSize(), err)
	}
	if len(managed()) != 2 {
		t.Fatalf("a VM made in place of the stopped one: %v", managed())
	}
	op, err = rigms.StartInstances(ctx, &computepb.StartInstancesRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: n("web"),
		RegionInstanceGroupManagersStartInstancesRequestResource: &computepb.RegionInstanceGroupManagersStartInstancesRequest{Instances: url}})
	do("startInstances", op, err)
	waitFor(t, name+" started", 5*time.Minute, func() bool { return managed()[name].GetInstanceStatus() == "RUNNING" })
	if g := get(); g.GetTargetSize() != 2 || g.GetTargetStoppedSize() != 0 {
		t.Fatalf("after startInstances: targetSize %d, targetStoppedSize %d; want 2, 0", g.GetTargetSize(), g.GetTargetStoppedSize())
	}

	op, err = rigms.Patch(ctx, &computepb.PatchRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: n("web"),
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{InstanceLifecyclePolicy: repairZonePolicy("NO")}})
	do("allowChangingZone NO", op, err)
	if lc := get().GetInstanceLifecyclePolicy(); lc.GetOnRepair().GetAllowChangingZone() != "NO" {
		t.Fatalf("after patch NO: %v", lc)
	}
}

// TestGcloudComputeMIGRepairZone2275 (#2275): the pinned gcloud through
// gcloud-setup, egress to Google blocked, as repair-vm-in-alternate-zone
// gives it: instance-groups managed create --zones
// --target-distribution-shape balanced --instance-redistribution-type none
// --on-repair-allow-changing-zone YES --force-update-on-repair, describe
// (onRepair.allowChangingZone, targetStoppedSize, targetSuspendedSize),
// update --on-repair-allow-changing-zone NO, describe; a zonal group with
// YES refused; delete. Groups of no VMs, so none boots.
func TestGcloudComputeMIGRepairZone2275(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	gdir, home := t.TempDir(), t.TempDir()
	cfg := gcloudSetup(t, cli, gdir)
	run := func(args ...string) (string, error) {
		cmd := exec.Command(gcloud, append(args, "--project", h.Project(), "--quiet")...)
		cmd.Env = append(gcloudTargetEnv(noGoogleEgress()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+cfg, "HOME="+home)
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
	const region = "us-central1"
	sfx := time.Now().UnixNano() % 1e6
	tpl, name := fmt.Sprintf("grz-t-%d", sfx), fmt.Sprintf("grz-%d", sfx)
	groupTemplate(t, ctx, tpls, h.Project(), tpl, "")
	t.Cleanup(func() { _, _ = run("compute", "instance-groups", "managed", "delete", name, "--region", region) })
	const format = "--format=value(instanceLifecyclePolicy.onRepair.allowChangingZone,instanceLifecyclePolicy.forceUpdateOnRepair,distributionPolicy.targetShape,targetStoppedSize,targetSuspendedSize)"
	describe := func() string {
		return strings.Join(strings.Fields(gc("compute", "instance-groups", "managed", "describe", name, "--region", region, format)), " ")
	}
	gc("compute", "instance-groups", "managed", "create", name, "--region", region, "--template", tpl, "--size", "0",
		"--zones", "us-central1-a,us-central1-b", "--target-distribution-shape", "balanced", "--instance-redistribution-type", "none",
		"--on-repair-allow-changing-zone", "YES", "--force-update-on-repair")
	if got := describe(); got != "YES YES BALANCED 0 0" {
		t.Fatalf("describe after create: %q", got)
	}
	gc("compute", "instance-groups", "managed", "update", name, "--region", region, "--on-repair-allow-changing-zone", "NO")
	if got := describe(); got != "NO YES BALANCED 0 0" {
		t.Fatalf("describe after update --on-repair-allow-changing-zone NO: %q", got)
	}
	if out, err := run("compute", "instance-groups", "managed", "create", name+"-z", "--zone", "us-central1-a", "--template", tpl, "--size", "0",
		"--on-repair-allow-changing-zone", "YES", "--force-update-on-repair"); err == nil {
		_, _ = run("compute", "instance-groups", "managed", "delete", name+"-z", "--zone", "us-central1-a")
		t.Fatalf("a zonal group with --on-repair-allow-changing-zone YES was made:\n%s", out)
	}
	gc("compute", "instance-groups", "managed", "delete", name, "--region", region)
}

// TestTerraformComputeMIGRepairZone2275 (#2275): Terraform's
// google_compute_region_instance_group_manager as repair-vm-in-alternate-
// zone gives it (distribution_policy_target_shape BALANCED,
// update_policy instance_redistribution_type NONE,
// instance_lifecycle_policy with default_action_on_failure REPAIR,
// force_update_on_repair YES and on_repair { allow_changing_zone = "YES" })
// applies through `cloudburrow terraform` with egress to Google blocked;
// the official client reads it back; the plan is clean; allow_changing_zone
// NO applies in place, read back, plan clean; destroy removes it.
// covers: compute.regionInstanceGroupManagers.insert, compute.regionInstanceGroupManagers.get, compute.regionInstanceGroupManagers.patch, compute.regionInstanceGroupManagers.delete
func TestTerraformComputeMIGRepairZone2275(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	rigms, err := computeapi.NewRegionInstanceGroupManagersRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	m := newTFModule(t)
	const region = "us-central1"
	name := fmt.Sprintf("tfrz-%d", time.Now().UnixNano()%1e6)
	module := func(allow string) string {
		return fmt.Sprintf(`
resource "google_compute_instance_template" "tpl" {
  project      = %[1]q
  name         = "%[2]s-tpl"
  machine_type = "e2-small"
  disk {
    source_image = "debian-cloud/debian-12"
    boot         = true
    auto_delete  = true
  }
  network_interface {
    network = "default"
  }
}
resource "google_compute_region_instance_group_manager" "mig" {
  project                          = %[1]q
  name                             = %[2]q
  region                           = %[3]q
  base_instance_name               = %[2]q
  target_size                      = 0
  distribution_policy_zones        = ["us-central1-a", "us-central1-b"]
  distribution_policy_target_shape = "BALANCED"
  version {
    instance_template = google_compute_instance_template.tpl.id
  }
  update_policy {
    type                         = "OPPORTUNISTIC"
    minimal_action               = "REPLACE"
    instance_redistribution_type = "NONE"
    max_surge_fixed              = 2
    max_unavailable_fixed        = 2
  }
  instance_lifecycle_policy {
    default_action_on_failure = "REPAIR"
    force_update_on_repair    = "YES"
    on_repair {
      allow_changing_zone = %[4]q
    }
  }
}
`, m.project, name, region, allow)
	}
	check := func(allow string) {
		t.Helper()
		g, err := rigms.Get(ctx, &computepb.GetRegionInstanceGroupManagerRequest{Project: m.project, Region: region, InstanceGroupManager: name})
		if err != nil {
			t.Fatalf("the group: %v", err)
		}
		lc := g.GetInstanceLifecyclePolicy()
		if lc.GetOnRepair().GetAllowChangingZone() != allow || lc.GetForceUpdateOnRepair() != "YES" || lc.GetDefaultActionOnFailure() != "REPAIR" ||
			g.GetDistributionPolicy().GetTargetShape() != "BALANCED" {
			t.Fatalf("instanceLifecyclePolicy %v, shape %s; want allowChangingZone %s", lc, g.GetDistributionPolicy().GetTargetShape(), allow)
		}
	}
	m.write(module("YES"))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	check("YES")
	m.planClean()
	m.write(module("NO"))
	m.apply()
	check("NO")
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := rigms.Get(ctx, &computepb.GetRegionInstanceGroupManagerRequest{Project: m.project, Region: region, InstanceGroupManager: name}); computeCode(err) != 404 {
		t.Errorf("the group after destroy: %v", err)
	}
}
