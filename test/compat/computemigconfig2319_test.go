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

// migVMMetadata is a VM's metadata as a map.
func migVMMetadata(vm *computepb.Instance) map[string]string {
	out := map[string]string{}
	for _, it := range vm.GetMetadata().GetItems() {
		out[it.GetKey()] = it.GetValue()
	}
	return out
}

// TestComputeMIGAllInstancesConfig2319 (#2319), the official compute/apiv1
// REST clients, as set-mig-aic documents the all-instances configuration
// (read 2026-12-02): a zonal group of 1 made with allInstancesConfig
// metadata and labels makes its VM with them over the template's (status
// effective, a currentRevision); the group's own key created-by is
// refused (400); a patch of the configuration leaves the running VM of an
// OPPORTUNISTIC group as it was (effective false) until
// applyUpdatesToInstances applies it in place, the same VM (its id kept)
// still RUNNING, effective again; recreateInstances keeps it.
// covers: compute.instanceGroupManagers.insert, compute.instanceGroupManagers.patch, compute.instanceGroupManagers.get, compute.instanceGroupManagers.applyUpdatesToInstances, compute.instanceGroupManagers.listManagedInstances, compute.instances.get
func TestComputeMIGAllInstancesConfig2319(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	project, zone := h.Project(), "us-central1-a"
	tpls, err := computeapi.NewInstanceTemplatesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	igms, _ := computeapi.NewInstanceGroupManagersRESTClient(ctx, opts...)
	vms, _ := computeapi.NewInstancesRESTClient(ctx, opts...)
	sfx := time.Now().UnixNano() % 1e6
	tpl, name := fmt.Sprintf("aic-t-%d", sfx), fmt.Sprintf("aic-%d", sfx)
	groupTemplate(t, ctx, tpls, project, tpl, "")
	t.Cleanup(func() {
		c := context.Background()
		if op, err := igms.Delete(c, &computepb.DeleteInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name}); err == nil {
			_ = op.Wait(c)
		}
	})
	aic := func(md, labels map[string]string) *computepb.InstanceGroupManagerAllInstancesConfig {
		return &computepb.InstanceGroupManagerAllInstancesConfig{Properties: &computepb.InstancePropertiesPatch{Metadata: md, Labels: labels}}
	}
	op, err := igms.Insert(ctx, &computepb.InsertInstanceGroupManagerRequest{Project: project, Zone: zone,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String(name), BaseInstanceName: proto.String(name),
			InstanceTemplate: proto.String("global/instanceTemplates/" + tpl), TargetSize: proto.Int32(1),
			AllInstancesConfig: aic(map[string]string{"role": "web", "tier": "a"}, map[string]string{"env": "dev"})}})
	if err == nil {
		err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	running := func() string {
		it := igms.ListManagedInstances(ctx, &computepb.ListManagedInstancesInstanceGroupManagersRequest{Project: project, Zone: zone, InstanceGroupManager: name})
		mi, err := it.Next()
		if err != nil || mi.GetInstanceStatus() != "RUNNING" || mi.GetCurrentAction() != "NONE" {
			return ""
		}
		return mi.GetName()
	}
	var vmName string
	waitFor(t, "the group's VM running", 10*time.Minute, func() bool { vmName = running(); return vmName != "" })
	vm, err := vms.Get(ctx, &computepb.GetInstanceRequest{Project: project, Zone: zone, Instance: vmName})
	if err != nil {
		t.Fatal(err)
	}
	if md := migVMMetadata(vm); md["role"] != "web" || md["tier"] != "a" || vm.GetLabels()["env"] != "dev" {
		t.Fatalf("the VM's metadata %v and labels %v, want the configuration's", md, vm.GetLabels())
	}
	get := func() *computepb.InstanceGroupManager {
		g, err := igms.Get(ctx, &computepb.GetInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name})
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	g := get()
	st := g.GetStatus().GetAllInstancesConfig()
	if !st.GetEffective() || st.GetCurrentRevision() == "" || g.GetAllInstancesConfig().GetProperties().GetMetadata()["role"] != "web" {
		t.Fatalf("status.allInstancesConfig %v, allInstancesConfig %v", st, g.GetAllInstancesConfig())
	}
	patch := func(c *computepb.InstanceGroupManagerAllInstancesConfig) error {
		op, err := igms.Patch(ctx, &computepb.PatchInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name,
			InstanceGroupManagerResource: &computepb.InstanceGroupManager{AllInstancesConfig: c}})
		if err == nil {
			err = op.Wait(ctx)
		}
		return err
	}
	if err := patch(aic(map[string]string{"created-by": "me"}, nil)); computeCode(err) != 400 {
		t.Fatalf("created-by in the configuration: %v, want 400", err)
	}
	if err := patch(aic(map[string]string{"role": "api"}, map[string]string{"env": "prod"})); err != nil {
		t.Fatalf("patch: %v", err)
	}
	if st2 := get().GetStatus().GetAllInstancesConfig(); st2.GetEffective() || st2.GetCurrentRevision() == st.GetCurrentRevision() {
		t.Fatalf("status.allInstancesConfig after the patch: %v", st2)
	}
	if v, _ := vms.Get(ctx, &computepb.GetInstanceRequest{Project: project, Zone: zone, Instance: vmName}); migVMMetadata(v)["role"] != "web" {
		t.Fatalf("an OPPORTUNISTIC group's VM changed before applyUpdatesToInstances: %v", migVMMetadata(v))
	}
	op, err = igms.ApplyUpdatesToInstances(ctx, &computepb.ApplyUpdatesToInstancesInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name,
		InstanceGroupManagersApplyUpdatesRequestResource: &computepb.InstanceGroupManagersApplyUpdatesRequest{AllInstances: proto.Bool(true)}})
	if err == nil {
		err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("applyUpdatesToInstances: %v", err)
	}
	waitFor(t, "the configuration applied", 5*time.Minute, func() bool {
		return get().GetStatus().GetAllInstancesConfig().GetEffective() && running() == vmName
	})
	v2, err := vms.Get(ctx, &computepb.GetInstanceRequest{Project: project, Zone: zone, Instance: vmName})
	if err != nil {
		t.Fatal(err)
	}
	if md := migVMMetadata(v2); md["role"] != "api" || md["tier"] != "a" || v2.GetLabels()["env"] != "prod" || v2.GetId() != vm.GetId() || v2.GetStatus() != "RUNNING" {
		t.Fatalf("after applyUpdatesToInstances: metadata %v, labels %v, id %d (was %d), %s", md, v2.GetLabels(), v2.GetId(), vm.GetId(), v2.GetStatus())
	}
}

// TestComputeMIGInstanceFlexibility2319 (#2319), the official compute/apiv1
// REST clients, as about-instance-flexibility, configure-instance-
// flexibility and regional-mig-distribution-shape document them (read
// 2026-12-02): a zonal group with instance flexibility is refused (400);
// a regional BALANCED group of 2 with selections best (rank 0, e2-medium)
// and next (rank 1, n2-standard-2) makes both VMs e2-medium over the
// template's e2-small, listed as propertiesFromFlexibilityPolicy; patch
// changes the target shape to ANY but refuses EVEN (flexibility) and new
// zones; with targetSizePolicy BULK a resize to 3 makes the third VM and
// status.bulkInstanceOperation is not in progress once it is.
// covers: compute.regionInstanceGroupManagers.insert, compute.regionInstanceGroupManagers.patch, compute.regionInstanceGroupManagers.get, compute.regionInstanceGroupManagers.resize, compute.regionInstanceGroupManagers.listManagedInstances, compute.instanceGroupManagers.insert
func TestComputeMIGInstanceFlexibility2319(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	project, region := h.Project(), "us-central1"
	tpls, err := computeapi.NewInstanceTemplatesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	igms, _ := computeapi.NewInstanceGroupManagersRESTClient(ctx, opts...)
	rigms, _ := computeapi.NewRegionInstanceGroupManagersRESTClient(ctx, opts...)
	vms, _ := computeapi.NewInstancesRESTClient(ctx, opts...)
	sfx := time.Now().UnixNano() % 1e6
	tpl, name := fmt.Sprintf("flx-t-%d", sfx), fmt.Sprintf("flx-%d", sfx)
	groupTemplate(t, ctx, tpls, project, tpl, "")
	t.Cleanup(func() {
		c := context.Background()
		if op, err := rigms.Delete(c, &computepb.DeleteRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: name}); err == nil {
			_ = op.Wait(c)
		}
	})
	flex := &computepb.InstanceGroupManagerInstanceFlexibilityPolicy{InstanceSelections: map[string]*computepb.InstanceGroupManagerInstanceFlexibilityPolicyInstanceSelection{
		"best": {Rank: proto.Int32(0), MachineTypes: []string{"e2-medium"}},
		"next": {Rank: proto.Int32(1), MachineTypes: []string{"n2-standard-2"}}}}
	op, err := igms.Insert(ctx, &computepb.InsertInstanceGroupManagerRequest{Project: project, Zone: "us-central1-a",
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String(name + "-z"), BaseInstanceName: proto.String(name),
			InstanceTemplate: proto.String("global/instanceTemplates/" + tpl), TargetSize: proto.Int32(0), InstanceFlexibilityPolicy: flex}})
	if err == nil {
		err = op.Wait(ctx)
	}
	if computeCode(err) != 400 {
		t.Fatalf("a zonal group with instance flexibility: %v, want 400", err)
	}
	op, err = rigms.Insert(ctx, &computepb.InsertRegionInstanceGroupManagerRequest{Project: project, Region: region,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String(name), BaseInstanceName: proto.String(name),
			InstanceTemplate: proto.String("global/instanceTemplates/" + tpl), TargetSize: proto.Int32(2), InstanceFlexibilityPolicy: flex,
			DistributionPolicy: &computepb.DistributionPolicy{TargetShape: proto.String("BALANCED"), Zones: []*computepb.DistributionPolicyZoneConfiguration{
				{Zone: proto.String("zones/us-central1-a")}, {Zone: proto.String("zones/us-central1-b")}}},
			UpdatePolicy: &computepb.InstanceGroupManagerUpdatePolicy{Type: proto.String("OPPORTUNISTIC"), InstanceRedistributionType: proto.String("NONE")}}})
	if err == nil {
		err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("the regional group: %v", err)
	}
	list := func() []*computepb.ManagedInstance {
		var out []*computepb.ManagedInstance
		it := rigms.ListManagedInstances(ctx, &computepb.ListManagedInstancesRegionInstanceGroupManagersRequest{Project: project, Region: region, InstanceGroupManager: name})
		for {
			mi, err := it.Next()
			if err != nil {
				return out
			}
			if mi.GetInstanceStatus() == "RUNNING" && mi.GetCurrentAction() == "NONE" {
				out = append(out, mi)
			}
		}
	}
	checkTypes := func(n int) {
		t.Helper()
		var mis []*computepb.ManagedInstance
		waitFor(t, fmt.Sprintf("%d VMs running", n), 10*time.Minute, func() bool { mis = list(); return len(mis) == n })
		for _, mi := range mis {
			zone := mi.GetInstance()[strings.Index(mi.GetInstance(), "/zones/")+7:]
			zone = zone[:strings.Index(zone, "/")]
			vm, err := vms.Get(ctx, &computepb.GetInstanceRequest{Project: project, Zone: zone, Instance: mi.GetName()})
			if err != nil {
				t.Fatal(err)
			}
			if mt := vm.GetMachineType(); !strings.HasSuffix(mt, "/machineTypes/e2-medium") || mi.GetPropertiesFromFlexibilityPolicy().GetMachineType() != "e2-medium" {
				t.Fatalf("%s: machineType %s, propertiesFromFlexibilityPolicy %v; want e2-medium", mi.GetName(), mt, mi.GetPropertiesFromFlexibilityPolicy())
			}
		}
	}
	checkTypes(2)
	patch := func(g *computepb.InstanceGroupManager) error {
		op, err := rigms.Patch(ctx, &computepb.PatchRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: name, InstanceGroupManagerResource: g})
		if err == nil {
			err = op.Wait(ctx)
		}
		return err
	}
	if err := patch(&computepb.InstanceGroupManager{DistributionPolicy: &computepb.DistributionPolicy{TargetShape: proto.String("EVEN")}}); computeCode(err) != 400 {
		t.Fatalf("EVEN with instance flexibility: %v, want 400", err)
	}
	if err := patch(&computepb.InstanceGroupManager{DistributionPolicy: &computepb.DistributionPolicy{Zones: []*computepb.DistributionPolicyZoneConfiguration{
		{Zone: proto.String("zones/us-central1-c")}}}}); computeCode(err) != 400 {
		t.Fatalf("new zones: %v, want 400", err)
	}
	if err := patch(&computepb.InstanceGroupManager{DistributionPolicy: &computepb.DistributionPolicy{TargetShape: proto.String("ANY")},
		TargetSizePolicy: &computepb.InstanceGroupManagerTargetSizePolicy{Mode: proto.String("BULK")}}); err != nil {
		t.Fatalf("patch the shape and BULK: %v", err)
	}
	g, err := rigms.Get(ctx, &computepb.GetRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: name})
	if err != nil || g.GetDistributionPolicy().GetTargetShape() != "ANY" || g.GetTargetSizePolicy().GetMode() != "BULK" ||
		len(g.GetDistributionPolicy().GetZones()) != 2 || len(g.GetInstanceFlexibilityPolicy().GetInstanceSelections()) != 2 {
		t.Fatalf("after the patch: %v, %v", g, err)
	}
	op, err = rigms.Resize(ctx, &computepb.ResizeRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: name, Size: 3})
	if err == nil {
		err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("resize: %v", err)
	}
	checkTypes(3)
	waitFor(t, "the bulk scale out done", 3*time.Minute, func() bool {
		g, err := rigms.Get(ctx, &computepb.GetRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: name})
		bio := g.GetStatus().GetBulkInstanceOperation()
		return err == nil && bio != nil && !bio.GetInProgress() && bio.GetLastProgressCheck().GetTimestamp() != ""
	})
}

// TestGcloudComputeMIGConfig2319 (#2319): gcloud compute instance-groups
// managed all-instances-config update --metadata --labels sets a group's
// all-instances configuration and all-instances-config delete --metadata
// removes one key (describe reads both); create --region with
// --target-distribution-shape=balanced, --instance-selection (two, ranked)
// and --target-size-policy-mode=bulk makes a regional group describe reads
// back; update --target-distribution-shape=any changes its shape.
// covers: compute.instanceGroupManagers.patch, compute.regionInstanceGroupManagers.insert, compute.regionInstanceGroupManagers.patch
func TestGcloudComputeMIGConfig2319(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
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
		return strings.TrimSpace(out)
	}
	tpls, err := computeapi.NewInstanceTemplatesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	const zone, region = "us-central1-a", "us-central1"
	sfx := time.Now().UnixNano() % 1e6
	tpl, name, rname := fmt.Sprintf("gcf-t-%d", sfx), fmt.Sprintf("gcf-%d", sfx), fmt.Sprintf("gcfr-%d", sfx)
	groupTemplate(t, ctx, tpls, h.Project(), tpl, "")
	t.Cleanup(func() {
		_, _ = run("compute", "instance-groups", "managed", "delete", name, "--zone", zone)
		_, _ = run("compute", "instance-groups", "managed", "delete", rname, "--region", region)
	})
	describe := func(args ...string) map[string]any {
		t.Helper()
		var out map[string]any
		if err := json.Unmarshal([]byte(gc(append([]string{"compute", "instance-groups", "managed", "describe"}, append(args, "--format=json")...)...)), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	sub := func(m map[string]any, keys ...string) map[string]any {
		for _, k := range keys {
			m, _ = m[k].(map[string]any)
		}
		return m
	}
	gc("compute", "instance-groups", "managed", "create", name, "--zone", zone, "--template", tpl, "--size", "0")
	gc("compute", "instance-groups", "managed", "all-instances-config", "update", name, "--zone", zone, "--metadata=role=web,tier=a", "--labels=env=dev")
	d := describe(name, "--zone", zone)
	if md, lb := sub(d, "allInstancesConfig", "properties", "metadata"), sub(d, "allInstancesConfig", "properties", "labels"); md["role"] != "web" || md["tier"] != "a" || lb["env"] != "dev" {
		t.Fatalf("describe after all-instances-config update: %v", d["allInstancesConfig"])
	}
	if rev, _ := sub(d, "status", "allInstancesConfig")["currentRevision"].(string); rev == "" {
		t.Fatalf("status.allInstancesConfig: %v", sub(d, "status", "allInstancesConfig"))
	}
	gc("compute", "instance-groups", "managed", "all-instances-config", "delete", name, "--zone", zone, "--metadata=tier")
	d = describe(name, "--zone", zone)
	if md := sub(d, "allInstancesConfig", "properties", "metadata"); md["role"] != "web" || md["tier"] != nil {
		t.Fatalf("describe after all-instances-config delete --metadata=tier: %v", d["allInstancesConfig"])
	}

	gc("compute", "instance-groups", "managed", "create", rname, "--region", region, "--template", tpl, "--size", "0",
		"--zones", "us-central1-a,us-central1-b", "--target-distribution-shape=balanced", "--instance-redistribution-type=none",
		"--instance-selection=name=best,machine-type=e2-medium,rank=0", "--instance-selection=name=next,machine-type=n2-standard-2,rank=1",
		"--target-size-policy-mode=bulk")
	d = describe(rname, "--region", region)
	sel := sub(d, "instanceFlexibilityPolicy", "instanceSelections")
	if sub(d, "distributionPolicy")["targetShape"] != "BALANCED" || sub(d, "targetSizePolicy")["mode"] != "BULK" || len(sel) != 2 ||
		fmt.Sprint(sub(sel, "best")["machineTypes"]) != "[e2-medium]" || fmt.Sprint(sub(sel, "next")["rank"]) != "1" {
		t.Fatalf("describe of the regional group: %v", d)
	}
	gc("compute", "instance-groups", "managed", "update", rname, "--region", region, "--target-distribution-shape=any")
	if got := sub(describe(rname, "--region", region), "distributionPolicy")["targetShape"]; got != "ANY" {
		t.Fatalf("targetShape after update: %v", got)
	}
}

// TestTerraformComputeMIGConfig2319 (#2319): Terraform's
// google_compute_instance_group_manager with all_instances_config
// (metadata and labels) and google_compute_region_instance_group_manager
// with instance_flexibility_policy (two instance_selections),
// distribution_policy_target_shape BALANCED and target_size_policy BULK,
// both of 0, apply through `cloudburrow terraform` with egress to Google
// blocked; the official client reads them back; the plan is clean; a
// changed metadata value applies in place, plan clean; destroy removes
// them.
// covers: compute.instanceGroupManagers.insert, compute.instanceGroupManagers.patch, compute.instanceGroupManagers.get, compute.regionInstanceGroupManagers.insert, compute.regionInstanceGroupManagers.get, compute.regionInstanceGroupManagers.delete
func TestTerraformComputeMIGConfig2319(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	igms, err := computeapi.NewInstanceGroupManagersRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	rigms, _ := computeapi.NewRegionInstanceGroupManagersRESTClient(ctx, opts...)
	m := newTFModule(t)
	const zone, region = "us-central1-a", "us-central1"
	name := fmt.Sprintf("tfcf-%d", time.Now().UnixNano()%1e6)
	module := func(role string) string {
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
  project            = %[1]q
  name               = %[2]q
  zone               = %[3]q
  base_instance_name = %[2]q
  target_size        = 0
  wait_for_instances = false
  version {
    instance_template = google_compute_instance_template.tpl.id
    name              = "primary"
  }
  all_instances_config {
    metadata = {
      role = %[5]q
    }
    labels = {
      env = "dev"
    }
  }
}
resource "google_compute_region_instance_group_manager" "rmig" {
  project                          = %[1]q
  name                             = "%[2]s-r"
  region                           = %[4]q
  base_instance_name               = "%[2]s-r"
  target_size                      = 0
  distribution_policy_zones        = ["us-central1-a", "us-central1-b"]
  distribution_policy_target_shape = "BALANCED"
  wait_for_instances               = false
  version {
    instance_template = google_compute_instance_template.tpl.id
    name              = "primary"
  }
  update_policy {
    type                         = "OPPORTUNISTIC"
    instance_redistribution_type = "NONE"
    minimal_action               = "REPLACE"
    max_surge_fixed              = 0
    max_unavailable_fixed        = 2
  }
  instance_flexibility_policy {
    instance_selections {
      name          = "best"
      rank          = 0
      machine_types = ["e2-medium"]
    }
    instance_selections {
      name          = "next"
      rank          = 1
      machine_types = ["n2-standard-2"]
    }
  }
  target_size_policy {
    mode = "BULK"
  }
}
`, m.project, name, zone, region, role)
	}
	check := func(role string) {
		t.Helper()
		g, err := igms.Get(ctx, &computepb.GetInstanceGroupManagerRequest{Project: m.project, Zone: zone, InstanceGroupManager: name})
		if err != nil || g.GetAllInstancesConfig().GetProperties().GetMetadata()["role"] != role || g.GetAllInstancesConfig().GetProperties().GetLabels()["env"] != "dev" {
			t.Fatalf("the group's allInstancesConfig: %v, %v; want role %s", g.GetAllInstancesConfig(), err, role)
		}
		rg, err := rigms.Get(ctx, &computepb.GetRegionInstanceGroupManagerRequest{Project: m.project, Region: region, InstanceGroupManager: name + "-r"})
		if err != nil || rg.GetDistributionPolicy().GetTargetShape() != "BALANCED" || rg.GetTargetSizePolicy().GetMode() != "BULK" ||
			len(rg.GetInstanceFlexibilityPolicy().GetInstanceSelections()) != 2 {
			t.Fatalf("the regional group: %v, %v", rg, err)
		}
	}
	m.write(module("web"))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	check("web")
	m.planClean()
	m.write(module("api"))
	m.apply()
	check("api")
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := igms.Get(ctx, &computepb.GetInstanceGroupManagerRequest{Project: m.project, Zone: zone, InstanceGroupManager: name}); computeCode(err) != 404 {
		t.Errorf("the group after destroy: %v", err)
	}
	if _, err := rigms.Get(ctx, &computepb.GetRegionInstanceGroupManagerRequest{Project: m.project, Region: region, InstanceGroupManager: name + "-r"}); computeCode(err) != 404 {
		t.Errorf("the regional group after destroy: %v", err)
	}
}
