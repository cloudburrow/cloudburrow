//go:build compat

package compat

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

// TestComputeMIGRepairs2220 (#2220, #2225), the official compute/apiv1 REST
// clients, as compute/docs/instance-groups/about-repair and
// turn-off-vm-repairs-in-mig describe repairs: a zonal group of two
// debian-12 VMs reports instanceLifecyclePolicy's defaults (REPAIR, NO,
// DEFAULT_ACTION). A VM stopped with instances.stop is repaired: made again
// by its name (a new id) from its own template, though the group's
// template has changed since; a VM deleted with instances.delete is made
// again by its name. A VM stopped by the group's stopInstances is not
// repaired, and repairs cannot then be turned off (400). With
// defaultActionOnFailure DO_NOTHING (and forceUpdateOnRepair YES) a stopped
// VM stays TERMINATED, and an autoscaler for the group is refused (400);
// turned back to REPAIR, the VM is repaired from the group's latest
// template. An unknown value is refused (400).
// covers: compute.instanceGroupManagers.insert, compute.instanceGroupManagers.get, compute.instanceGroupManagers.patch, compute.instanceGroupManagers.listManagedInstances, compute.instanceGroupManagers.setInstanceTemplate, compute.instanceGroupManagers.stopInstances, compute.instanceGroupManagers.startInstances, compute.instances.stop, compute.instances.delete
func TestComputeMIGRepairs2220(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	t.Cleanup(cancel)
	project, zone := h.Project(), "us-central1-a"
	tpls, err := computeapi.NewInstanceTemplatesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	igms, _ := computeapi.NewInstanceGroupManagersRESTClient(ctx, opts...)
	vms, _ := computeapi.NewInstancesRESTClient(ctx, opts...)
	scalers, _ := computeapi.NewAutoscalersRESTClient(ctx, opts...)
	sfx := time.Now().UnixNano() % 1e6
	n := func(s string) string { return fmt.Sprintf("rp-%s-%d", s, sfx) }
	do := func(what string, op *computeapi.Operation, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if err := op.Wait(ctx); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	groupTemplate(t, ctx, tpls, project, n("t1"), "")
	groupTemplate(t, ctx, tpls, project, n("t2"), "")

	if _, err := igms.Insert(ctx, &computepb.InsertInstanceGroupManagerRequest{Project: project, Zone: zone,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String(n("bad")), InstanceTemplate: proto.String("global/instanceTemplates/" + n("t1")),
			TargetSize: proto.Int32(0), InstanceLifecyclePolicy: &computepb.InstanceGroupManagerInstanceLifecyclePolicy{DefaultActionOnFailure: proto.String("RESTART")}}}); computeCode(err) != 400 {
		t.Fatalf("defaultActionOnFailure RESTART: %v, want 400", err)
	}
	op, err := igms.Insert(ctx, &computepb.InsertInstanceGroupManagerRequest{Project: project, Zone: zone,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String(n("web")), BaseInstanceName: proto.String(n("web")),
			InstanceTemplate: proto.String("global/instanceTemplates/" + n("t1")), TargetSize: proto.Int32(2)}})
	do("the group", op, err)
	t.Cleanup(func() {
		c := context.Background()
		if op, err := igms.Delete(c, &computepb.DeleteInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: n("web")}); err == nil {
			_ = op.Wait(c)
		}
	})
	get := func() *computepb.InstanceGroupManager {
		g, err := igms.Get(ctx, &computepb.GetInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: n("web")})
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	lc := get().GetInstanceLifecyclePolicy()
	if lc.GetDefaultActionOnFailure() != "REPAIR" || lc.GetForceUpdateOnRepair() != "NO" || lc.GetOnFailedHealthCheck() != "DEFAULT_ACTION" {
		t.Fatalf("instanceLifecyclePolicy defaults: %v", lc)
	}
	byName := func() map[string]*computepb.ManagedInstance {
		out := map[string]*computepb.ManagedInstance{}
		it := igms.ListManagedInstances(ctx, &computepb.ListManagedInstancesInstanceGroupManagersRequest{Project: project, Zone: zone, InstanceGroupManager: n("web")})
		for {
			mi, err := it.Next()
			if err != nil {
				return out
			}
			out[mi.GetName()] = mi
		}
	}
	running := func(mi *computepb.ManagedInstance) bool {
		return mi != nil && mi.GetId() != 0 && mi.GetInstanceStatus() == "RUNNING" && mi.GetCurrentAction() == "NONE"
	}
	ids := map[string]uint64{}
	waitFor(t, "both VMs RUNNING", 10*time.Minute, func() bool {
		mis := byName()
		if len(mis) != 2 {
			return false
		}
		for name, mi := range mis {
			if !running(mi) {
				return false
			}
			ids[name] = mi.GetId()
		}
		return true
	})
	var names []string
	for name := range ids {
		names = append(names, name)
	}
	sort.Strings(names)
	a, b := names[0], names[1]
	tplOf := func(mi *computepb.ManagedInstance) string { return mi.GetVersion().GetInstanceTemplate() }
	repaired := func(what, name string, old uint64, tpl string) {
		t.Helper()
		waitFor(t, what, 10*time.Minute, func() bool {
			mi := byName()[name]
			return running(mi) && mi.GetId() != old && strings.HasSuffix(tplOf(mi), "/instanceTemplates/"+tpl)
		})
	}
	// The group's template changes for new VMs only (OPPORTUNISTIC).
	op, err = igms.SetInstanceTemplate(ctx, &computepb.SetInstanceTemplateInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: n("web"),
		InstanceGroupManagersSetInstanceTemplateRequestResource: &computepb.InstanceGroupManagersSetInstanceTemplateRequest{InstanceTemplate: proto.String("global/instanceTemplates/" + n("t2"))}})
	do("setInstanceTemplate", op, err)

	// Stopped outside the group: repaired from its own template.
	op, err = vms.Stop(ctx, &computepb.StopInstanceRequest{Project: project, Zone: zone, Instance: a})
	do("instances.stop", op, err)
	repaired(a+" repaired after instances.stop", a, ids[a], n("t1"))
	if mi := byName()[b]; mi.GetId() != ids[b] {
		t.Fatalf("%s was recreated too: %v", b, mi)
	}
	// Deleted outside the group: made again by its name.
	op, err = vms.Delete(ctx, &computepb.DeleteInstanceRequest{Project: project, Zone: zone, Instance: b})
	do("instances.delete", op, err)
	repaired(b+" made again after instances.delete", b, ids[b], n("t1"))
	if g := get(); g.GetTargetSize() != 2 {
		t.Fatalf("targetSize after the repairs: %d", g.GetTargetSize())
	}
	for name, mi := range byName() {
		ids[name] = mi.GetId()
	}

	// Stopped by the group: not repaired, and repairs stay on.
	op, err = igms.StopInstances(ctx, &computepb.StopInstancesInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: n("web"),
		InstanceGroupManagersStopInstancesRequestResource: &computepb.InstanceGroupManagersStopInstancesRequest{Instances: []string{"zones/" + zone + "/instances/" + b}}})
	do("stopInstances", op, err)
	waitFor(t, b+" stopped by its group", 5*time.Minute, func() bool {
		mi := byName()[b]
		return mi.GetInstanceStatus() == "TERMINATED" && mi.GetCurrentAction() == "NONE"
	})
	off := &computepb.InstanceGroupManager{InstanceLifecyclePolicy: &computepb.InstanceGroupManagerInstanceLifecyclePolicy{
		DefaultActionOnFailure: proto.String("DO_NOTHING"), ForceUpdateOnRepair: proto.String("YES")}}
	if _, err := igms.Patch(ctx, &computepb.PatchInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: n("web"),
		InstanceGroupManagerResource: off}); computeCode(err) != 400 {
		t.Fatalf("repairs off with a VM the group stopped: %v, want 400", err)
	}
	time.Sleep(15 * time.Second)
	if mi := byName()[b]; mi.GetId() != ids[b] || mi.GetInstanceStatus() != "TERMINATED" {
		t.Fatalf("a VM its group stopped was repaired: %v", mi)
	}
	op, err = igms.StartInstances(ctx, &computepb.StartInstancesInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: n("web"),
		InstanceGroupManagersStartInstancesRequestResource: &computepb.InstanceGroupManagersStartInstancesRequest{Instances: []string{"zones/" + zone + "/instances/" + b}}})
	do("startInstances", op, err)
	waitFor(t, b+" started", 5*time.Minute, func() bool { return running(byName()[b]) })

	// Repairs off: a stopped VM stays stopped; no autoscaler.
	op, err = igms.Patch(ctx, &computepb.PatchInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: n("web"), InstanceGroupManagerResource: off})
	do("repairs off", op, err)
	lc = get().GetInstanceLifecyclePolicy()
	if lc.GetDefaultActionOnFailure() != "DO_NOTHING" || lc.GetForceUpdateOnRepair() != "YES" || lc.GetOnFailedHealthCheck() != "DEFAULT_ACTION" {
		t.Fatalf("instanceLifecyclePolicy after patch: %v", lc)
	}
	if _, err := scalers.Insert(ctx, &computepb.InsertAutoscalerRequest{Project: project, Zone: zone, AutoscalerResource: &computepb.Autoscaler{
		Name: proto.String(n("as")), Target: proto.String("zones/" + zone + "/instanceGroupManagers/" + n("web")),
		AutoscalingPolicy: &computepb.AutoscalingPolicy{MaxNumReplicas: proto.Int32(3)}}}); computeCode(err) != 400 {
		t.Fatalf("an autoscaler for a group with repairs off: %v, want 400", err)
	}
	op, err = vms.Stop(ctx, &computepb.StopInstanceRequest{Project: project, Zone: zone, Instance: a})
	do("instances.stop with repairs off", op, err)
	time.Sleep(20 * time.Second)
	if mi := byName()[a]; mi.GetId() != ids[a] || mi.GetInstanceStatus() != "TERMINATED" {
		t.Fatalf("with repairs off the stopped VM is %v", mi)
	}
	// Back on: repaired, from the group's template (forceUpdateOnRepair).
	op, err = igms.Patch(ctx, &computepb.PatchInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: n("web"),
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{InstanceLifecyclePolicy: &computepb.InstanceGroupManagerInstanceLifecyclePolicy{
			DefaultActionOnFailure: proto.String("REPAIR")}}})
	do("repairs on", op, err)
	repaired(a+" repaired from the group's template", a, ids[a], n("t2"))
	waitFor(t, "the group stable", 5*time.Minute, func() bool { return get().GetStatus().GetIsStable() })
}

// TestGcloudComputeMIGRepairs2220 (#2220, #2225): the pinned gcloud through
// gcloud-setup, egress to Google blocked: instance-groups managed create
// --default-action-on-vm-failure do-nothing --force-update-on-repair,
// describe (instanceLifecyclePolicy), update
// --action-on-vm-failed-health-check repair, update
// --default-action-on-vm-failure repair --no-force-update-on-repair,
// describe, delete; a group of no VMs, so none boots.
func TestGcloudComputeMIGRepairs2220(t *testing.T) {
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
	const zone = "us-central1-a"
	sfx := time.Now().UnixNano() % 1e6
	tpl, name := fmt.Sprintf("grp-t-%d", sfx), fmt.Sprintf("grp-%d", sfx)
	groupTemplate(t, ctx, tpls, h.Project(), tpl, "")
	t.Cleanup(func() { _, _ = run("compute", "instance-groups", "managed", "delete", name, "--zone", zone) })
	const format = "--format=value(instanceLifecyclePolicy.defaultActionOnFailure,instanceLifecyclePolicy.forceUpdateOnRepair,instanceLifecyclePolicy.onFailedHealthCheck)"
	describe := func() string {
		return strings.Join(strings.Fields(gc("compute", "instance-groups", "managed", "describe", name, "--zone", zone, format)), " ")
	}
	gc("compute", "instance-groups", "managed", "create", name, "--zone", zone, "--template", tpl, "--size", "0",
		"--default-action-on-vm-failure", "do-nothing", "--force-update-on-repair")
	if got := describe(); got != "DO_NOTHING YES DEFAULT_ACTION" {
		t.Fatalf("describe after create: %q", got)
	}
	gc("compute", "instance-groups", "managed", "update", name, "--zone", zone, "--action-on-vm-failed-health-check", "repair")
	if got := describe(); got != "DO_NOTHING YES REPAIR" {
		t.Fatalf("describe after update --action-on-vm-failed-health-check: %q", got)
	}
	gc("compute", "instance-groups", "managed", "update", name, "--zone", zone, "--default-action-on-vm-failure", "repair", "--no-force-update-on-repair")
	if got := describe(); got != "REPAIR NO REPAIR" {
		t.Fatalf("describe after update --default-action-on-vm-failure repair: %q", got)
	}
	if out, err := run("compute", "instance-groups", "managed", "update", name, "--zone", zone, "--default-action-on-vm-failure", "restart"); err == nil {
		t.Fatalf("--default-action-on-vm-failure restart was taken:\n%s", out)
	}
	gc("compute", "instance-groups", "managed", "delete", name, "--zone", zone)
}
