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

// TestComputeMIGStandbyPool2283 (#2283), the official compute/apiv1 REST
// client, as compute/docs/instance-groups/accelerate-mig-scale-out-with-
// standby-pools documents it: a zonal group of targetSize 0 made with
// targetStoppedSize 1, targetSuspendedSize 1 and standbyPolicy
// SCALE_OUT_POOL with initialDelaySec 20 reads them back; its two pool VMs
// run through the initial delay (targetStatus STOPPED and SUSPENDED,
// currentAction STOPPING and SUSPENDING, the group not stable) and are
// then stopped and suspended; a resize to 1 resumes the suspended VM (by
// its name) and the group replenishes its suspended pool with a new VM; a
// patch of targetStoppedSize 0 deletes the stopped VM; an initial delay of
// 3601 seconds and a canary in scale out pool mode are refused (400).
// Through the whole lifecycle (#2314; suspended-and-stopped-vms-in-mig: "a
// new VM is created with the intended target state of SUSPENDED or
// TERMINATED", and the v1 ManagedInstance enums), every listing is
// checked: a pool VM being made (PROVISIONING or STAGING, which the test
// must see at least once) has targetStatus STOPPED or SUSPENDED, never
// RUNNING, and currentAction CREATING; with targetSize 0 no VM has
// targetStatus RUNNING; a VM RESUMING has targetStatus RUNNING; the
// pool's replacement VM is SUSPENDED from its first listing; a VM
// DELETING has targetStatus DELETED.
// covers: compute.instanceGroupManagers.insert, compute.instanceGroupManagers.get, compute.instanceGroupManagers.patch, compute.instanceGroupManagers.resize, compute.instanceGroupManagers.listManagedInstances, compute.instanceGroupManagers.delete, compute.instanceGroups.get
func TestComputeMIGStandbyPool2283(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	project, zone := h.Project(), "us-central1-a"
	tpls, err := computeapi.NewInstanceTemplatesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	igms, _ := computeapi.NewInstanceGroupManagersRESTClient(ctx, opts...)
	igs, _ := computeapi.NewInstanceGroupsRESTClient(ctx, opts...)
	sfx := time.Now().UnixNano() % 1e6
	tpl, name := fmt.Sprintf("sb-t-%d", sfx), fmt.Sprintf("sb-%d", sfx)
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
	op, err := igms.Insert(ctx, &computepb.InsertInstanceGroupManagerRequest{Project: project, Zone: zone,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String(name), BaseInstanceName: proto.String(name),
			InstanceTemplate: proto.String("global/instanceTemplates/" + tpl), TargetSize: proto.Int32(0),
			TargetStoppedSize: proto.Int32(1), TargetSuspendedSize: proto.Int32(1),
			StandbyPolicy: &computepb.InstanceGroupManagerStandbyPolicy{Mode: proto.String("SCALE_OUT_POOL"), InitialDelaySec: proto.Int32(20)}}})
	do("the group", op, err)
	t.Cleanup(func() {
		c := context.Background()
		if op, err := igms.Delete(c, &computepb.DeleteInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name}); err == nil {
			_ = op.Wait(c)
		}
	})
	get := func() *computepb.InstanceGroupManager {
		g, err := igms.Get(ctx, &computepb.GetInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name})
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	if g := get(); g.GetStandbyPolicy().GetMode() != "SCALE_OUT_POOL" || g.GetStandbyPolicy().GetInitialDelaySec() != 20 ||
		g.GetTargetStoppedSize() != 1 || g.GetTargetSuspendedSize() != 1 {
		t.Fatalf("read back: standbyPolicy %v, targetStoppedSize %d, targetSuspendedSize %d", g.GetStandbyPolicy(), g.GetTargetStoppedSize(), g.GetTargetSuspendedSize())
	}
	// Every listing's VMs are checked against Google's lifecycle (#2314):
	// noRunning while targetSize is 0, fresh the names a new VM may not
	// have (any other is the pool's replacement, SUSPENDED from the start).
	noRunning, fresh, seenMaking := true, map[string]bool(nil), false
	lifecycle := func(mi *computepb.ManagedInstance) {
		t.Helper()
		st, ts, act := mi.GetInstanceStatus(), mi.GetTargetStatus(), mi.GetCurrentAction()
		making := st == "" || st == "PROVISIONING" || st == "STAGING"
		switch {
		case act == "DELETING" && ts != "DELETED":
			t.Fatalf("%s DELETING: targetStatus %s, want DELETED", mi.GetName(), ts)
		case act == "DELETING":
		case act == "RESUMING" && ts != "RUNNING":
			t.Fatalf("%s RESUMING: targetStatus %s, want RUNNING", mi.GetName(), ts)
		case noRunning && ts == "RUNNING":
			t.Fatalf("%s (%s, %s): targetStatus RUNNING in a group of targetSize 0", mi.GetName(), st, act)
		case making && ts != "RUNNING" && act != "CREATING":
			t.Fatalf("%s being made (%s): currentAction %s, want CREATING", mi.GetName(), st, act)
		case fresh != nil && !fresh[mi.GetName()] && ts != "SUSPENDED":
			t.Fatalf("the pool's new VM %s (%s, %s): targetStatus %s, want SUSPENDED", mi.GetName(), st, act, ts)
		}
		if making && (ts == "STOPPED" || ts == "SUSPENDED") {
			seenMaking = true
		}
	}
	managed := func() map[string]*computepb.ManagedInstance {
		out := map[string]*computepb.ManagedInstance{}
		it := igms.ListManagedInstances(ctx, &computepb.ListManagedInstancesInstanceGroupManagersRequest{Project: project, Zone: zone, InstanceGroupManager: name})
		for {
			mi, err := it.Next()
			if err != nil {
				return out
			}
			lifecycle(mi)
			out[mi.GetName()] = mi
		}
	}
	// Being made: PROVISIONING or STAGING, targetStatus STOPPED or
	// SUSPENDED, CREATING (it was listed targetStatus RUNNING, #2314).
	waitFor(t, "the pool VMs listed being made", 2*time.Minute, func() bool { managed(); return seenMaking })
	// Through the initial delay: running, to be stopped and suspended.
	waitFor(t, "the pool VMs running through their initial delay", 10*time.Minute, func() bool {
		ms := managed()
		n := 0
		for _, mi := range ms {
			want := map[string]string{"STOPPED": "STOPPING", "SUSPENDED": "SUSPENDING"}[mi.GetTargetStatus()]
			if mi.GetInstanceStatus() == "RUNNING" && want != "" && mi.GetCurrentAction() == want {
				n++
			}
		}
		return n >= 1
	})
	if get().GetStatus().GetIsStable() {
		t.Fatal("the group stable with VMs yet to reach their targetStatus")
	}
	atTarget := func() bool {
		for _, mi := range managed() {
			want := map[string]string{"RUNNING": "RUNNING", "STOPPED": "TERMINATED", "SUSPENDED": "SUSPENDED"}[mi.GetTargetStatus()]
			if mi.GetInstanceStatus() != want || mi.GetCurrentAction() != "NONE" {
				return false
			}
		}
		return get().GetStatus().GetIsStable()
	}
	byTarget := func() map[string][]string {
		out := map[string][]string{}
		for n, mi := range managed() {
			out[mi.GetTargetStatus()] = append(out[mi.GetTargetStatus()], n)
		}
		return out
	}
	waitFor(t, "the pool stopped and suspended", 10*time.Minute, atTarget)
	pool := byTarget()
	if len(pool["STOPPED"]) != 1 || len(pool["SUSPENDED"]) != 1 || len(pool["RUNNING"]) != 0 {
		t.Fatalf("the pool: %v", pool)
	}
	if ig, err := igs.Get(ctx, &computepb.GetInstanceGroupRequest{Project: project, Zone: zone, InstanceGroup: name}); err != nil || ig.GetSize() != 2 {
		t.Fatalf("instanceGroups.get: size %d, %v; want 2", ig.GetSize(), err)
	}
	suspended, stopped := pool["SUSPENDED"][0], pool["STOPPED"][0]

	// Scale out: the suspended VM resumed, the pool replenished.
	noRunning, fresh = false, map[string]bool{suspended: true, stopped: true}
	op, err = igms.Resize(ctx, &computepb.ResizeInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name, Size: 1})
	do("resize to 1", op, err)
	waitFor(t, "scaled out from the pool", 10*time.Minute, func() bool {
		p := byTarget()
		return len(p["RUNNING"]) == 1 && p["RUNNING"][0] == suspended && len(p["SUSPENDED"]) == 1 && p["SUSPENDED"][0] != suspended && atTarget()
	})
	if g := get(); g.GetTargetSize() != 1 || g.GetTargetStoppedSize() != 1 || g.GetTargetSuspendedSize() != 1 {
		t.Fatalf("after the scale out: %d, %d, %d; want 1, 1, 1", g.GetTargetSize(), g.GetTargetStoppedSize(), g.GetTargetSuspendedSize())
	}

	// The stopped pool emptied: its VM deleted.
	fresh = nil
	op, err = igms.Patch(ctx, &computepb.PatchInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{TargetStoppedSize: proto.Int32(0)}})
	do("targetStoppedSize 0", op, err)
	waitFor(t, "the stopped VM deleted", 10*time.Minute, func() bool { _, ok := managed()[stopped]; return !ok && atTarget() })
	if p := byTarget(); len(p["STOPPED"]) != 0 || len(p["RUNNING"]) != 1 || len(p["SUSPENDED"]) != 1 {
		t.Fatalf("after targetStoppedSize 0: %v", p)
	}

	for what, g := range map[string]*computepb.InstanceGroupManager{
		"initialDelaySec 3601": {StandbyPolicy: &computepb.InstanceGroupManagerStandbyPolicy{InitialDelaySec: proto.Int32(3601)}},
		"a canary": {Versions: []*computepb.InstanceGroupManagerVersion{{Name: proto.String("a"), InstanceTemplate: proto.String("global/instanceTemplates/" + tpl)},
			{Name: proto.String("b"), InstanceTemplate: proto.String("global/instanceTemplates/" + tpl), TargetSize: &computepb.FixedOrPercent{Fixed: proto.Int32(1)}}}},
	} {
		if _, err := igms.Patch(ctx, &computepb.PatchInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name, InstanceGroupManagerResource: g}); computeCode(err) != 400 {
			t.Errorf("patch %s: %v, want 400", what, err)
		}
	}
}

// TestGcloudComputeMIGStandbyPool2283 (#2283): the pinned gcloud through
// gcloud-setup, egress to Google blocked, as accelerate-mig-scale-out-
// with-standby-pools gives it: instance-groups managed create --size 0,
// update --standby-policy-mode=scale-out-pool
// --standby-policy-initial-delay=50, describe (standbyPolicy.mode,
// standbyPolicy.initialDelaySec), update --standby-policy-mode=manual,
// describe, an invalid --standby-policy-initial-delay=4000 refused, delete.
// A group of no VMs, so none boots (the pool sizes' flags run in
// TestComputeMIGStandbyPool2283's API calls and Terraform's).
func TestGcloudComputeMIGStandbyPool2283(t *testing.T) {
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
	const zone = "us-central1-a"
	sfx := time.Now().UnixNano() % 1e6
	tpl, name := fmt.Sprintf("gsb-t-%d", sfx), fmt.Sprintf("gsb-%d", sfx)
	groupTemplate(t, ctx, tpls, h.Project(), tpl, "")
	t.Cleanup(func() { _, _ = run("compute", "instance-groups", "managed", "delete", name, "--zone", zone) })
	const format = "--format=value(standbyPolicy.mode,standbyPolicy.initialDelaySec,targetSize,targetStoppedSize,targetSuspendedSize)"
	describe := func() string {
		return strings.Join(strings.Fields(gc("compute", "instance-groups", "managed", "describe", name, "--zone", zone, format)), " ")
	}
	gc("compute", "instance-groups", "managed", "create", name, "--zone", zone, "--template", tpl, "--size", "0")
	if got := describe(); got != "MANUAL 0 0 0" {
		t.Fatalf("describe after create: %q", got)
	}
	gc("compute", "instance-groups", "managed", "update", name, "--zone", zone, "--standby-policy-mode=scale-out-pool", "--standby-policy-initial-delay=50")
	if got := describe(); got != "SCALE_OUT_POOL 50 0 0 0" {
		t.Fatalf("describe after update --standby-policy-mode=scale-out-pool: %q", got)
	}
	gc("compute", "instance-groups", "managed", "update", name, "--zone", zone, "--standby-policy-mode=manual")
	if got := describe(); got != "MANUAL 50 0 0 0" {
		t.Fatalf("describe after update --standby-policy-mode=manual: %q", got)
	}
	if out, err := run("compute", "instance-groups", "managed", "update", name, "--zone", zone, "--standby-policy-initial-delay=4000"); err == nil {
		t.Fatalf("--standby-policy-initial-delay=4000 was taken:\n%s", out)
	}
	gc("compute", "instance-groups", "managed", "delete", name, "--zone", zone)
}

// TestTerraformComputeMIGStandbyPool2283 (#2283): Terraform's
// google_compute_instance_group_manager as accelerate-mig-scale-out-with-
// standby-pools gives it (target_size 0, standby_policy { initial_delay_sec
// = 0, mode = "SCALE_OUT_POOL" }, target_stopped_size 1) applies through
// `cloudburrow terraform` with egress to Google blocked; the official
// client reads it back, the group stopping its one pool VM; the plan is
// clean; target_stopped_size 0 and mode MANUAL apply in place (the VM
// deleted), read back, plan clean; destroy removes it.
// covers: compute.instanceGroupManagers.insert, compute.instanceGroupManagers.get, compute.instanceGroupManagers.patch, compute.instanceGroupManagers.listManagedInstances, compute.instanceGroupManagers.delete
func TestTerraformComputeMIGStandbyPool2283(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	igms, err := computeapi.NewInstanceGroupManagersRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	m := newTFModule(t)
	const zone = "us-central1-a"
	name := fmt.Sprintf("tfsb-%d", time.Now().UnixNano()%1e6)
	module := func(mode string, stopped int) string {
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
resource "google_compute_instance_group_manager" "mig" {
  project             = %[1]q
  name                = %[2]q
  zone                = %[3]q
  base_instance_name  = %[2]q
  target_size         = 0
  target_stopped_size = %[5]d
  wait_for_instances  = false
  version {
    instance_template = google_compute_instance_template.tpl.id
    name              = "primary"
  }
  standby_policy {
    initial_delay_sec = 0
    mode              = %[4]q
  }
}
`, m.project, name, zone, mode, stopped)
	}
	managed := func() map[string]*computepb.ManagedInstance {
		out := map[string]*computepb.ManagedInstance{}
		it := igms.ListManagedInstances(ctx, &computepb.ListManagedInstancesInstanceGroupManagersRequest{Project: m.project, Zone: zone, InstanceGroupManager: name})
		for {
			mi, err := it.Next()
			if err != nil {
				return out
			}
			out[mi.GetName()] = mi
		}
	}
	check := func(mode string, stopped int32) {
		t.Helper()
		g, err := igms.Get(ctx, &computepb.GetInstanceGroupManagerRequest{Project: m.project, Zone: zone, InstanceGroupManager: name})
		if err != nil {
			t.Fatalf("the group: %v", err)
		}
		if g.GetStandbyPolicy().GetMode() != mode || g.GetTargetStoppedSize() != stopped || g.GetTargetSize() != 0 {
			t.Fatalf("standbyPolicy %v, targetStoppedSize %d, targetSize %d; want %s, %d, 0", g.GetStandbyPolicy(), g.GetTargetStoppedSize(), g.GetTargetSize(), mode, stopped)
		}
		waitFor(t, fmt.Sprintf("%d stopped VMs", stopped), 10*time.Minute, func() bool {
			ms := managed()
			for _, mi := range ms {
				if mi.GetTargetStatus() != "STOPPED" || mi.GetInstanceStatus() != "TERMINATED" || mi.GetCurrentAction() != "NONE" {
					return false
				}
			}
			return len(ms) == int(stopped)
		})
	}
	m.write(module("SCALE_OUT_POOL", 1))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	check("SCALE_OUT_POOL", 1)
	m.planClean()
	m.write(module("MANUAL", 0))
	m.apply()
	check("MANUAL", 0)
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := igms.Get(ctx, &computepb.GetInstanceGroupManagerRequest{Project: m.project, Zone: zone, InstanceGroupManager: name}); computeCode(err) != 404 {
		t.Errorf("the group after destroy: %v", err)
	}
}
