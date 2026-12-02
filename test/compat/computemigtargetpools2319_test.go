//go:build compat

package compat

import (
	"context"
	"encoding/base64"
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

// migPoolMembers are the VM names target pool name of region lists,
// sorted, nil when the pool cannot be read.
func migPoolMembers(ctx context.Context, pools *computeapi.TargetPoolsClient, project, region, name string) []string {
	p, err := pools.Get(ctx, &computepb.GetTargetPoolRequest{Project: project, Region: region, TargetPool: name})
	if err != nil {
		return nil
	}
	out := []string{}
	for _, i := range p.GetInstances() {
		out = append(out, i[strings.LastIndex(i, "/")+1:])
	}
	sort.Strings(out)
	return out
}

func migPoolsMake(t *testing.T, ctx context.Context, pools *computeapi.TargetPoolsClient, project, region string, names ...string) {
	t.Helper()
	for _, n := range names {
		op, err := pools.Insert(ctx, &computepb.InsertTargetPoolRequest{Project: project, Region: region, TargetPoolResource: &computepb.TargetPool{Name: proto.String(n)}})
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("targetPools.insert %s: %v", n, err)
		}
		n := n
		t.Cleanup(func() {
			c := context.Background()
			if op, err := pools.Delete(c, &computepb.DeleteTargetPoolRequest{Project: project, Region: region, TargetPool: n}); err == nil {
				_ = op.Wait(c)
			}
		})
	}
}

// TestComputeMIGTargetPools2319 (#2319), the official compute/apiv1 REST
// clients, as instanceGroupManagers (targetPools), setTargetPools and
// add-remove-vms-in-mig document them (read 2026-12-02): a zonal group of
// 2 made with targetPools [p1] puts both VMs in p1, and get reads the pool
// back; setTargetPools with a stale fingerprint is refused (412), and one
// of another region (400); setTargetPools [p2] moves both VMs to p2 (p1
// empty); abandonInstances takes the abandoned VM out of p2, which keeps
// running. A regional group of 1 made with targetPools [p1] puts its VM in
// p1; regional setTargetPools [p1, p2] puts it in both; deleting the group
// takes it out of both.
// covers: compute.instanceGroupManagers.setTargetPools, compute.regionInstanceGroupManagers.setTargetPools, compute.instanceGroupManagers.insert, compute.regionInstanceGroupManagers.insert, compute.instanceGroupManagers.get, compute.targetPools.get, compute.targetPools.insert
func TestComputeMIGTargetPools2319(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	project, zone, region := h.Project(), "us-central1-a", "us-central1"
	tpls, err := computeapi.NewInstanceTemplatesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	igms, _ := computeapi.NewInstanceGroupManagersRESTClient(ctx, opts...)
	rigms, _ := computeapi.NewRegionInstanceGroupManagersRESTClient(ctx, opts...)
	pools, _ := computeapi.NewTargetPoolsRESTClient(ctx, opts...)
	vms, _ := computeapi.NewInstancesRESTClient(ctx, opts...)
	sfx := time.Now().UnixNano() % 1e6
	tpl, name, rname := fmt.Sprintf("tp-t-%d", sfx), fmt.Sprintf("tpg-%d", sfx), fmt.Sprintf("rtpg-%d", sfx)
	p1, p2, far := fmt.Sprintf("tp1-%d", sfx), fmt.Sprintf("tp2-%d", sfx), fmt.Sprintf("tpf-%d", sfx)
	do := func(what string, op *computeapi.Operation, err error) {
		t.Helper()
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	groupTemplate(t, ctx, tpls, project, tpl, "")
	migPoolsMake(t, ctx, pools, project, region, p1, p2)
	migPoolsMake(t, ctx, pools, project, "europe-west1", far)
	abandoned := ""
	t.Cleanup(func() {
		c := context.Background()
		if op, err := igms.Delete(c, &computepb.DeleteInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name}); err == nil {
			_ = op.Wait(c)
		}
		if op, err := rigms.Delete(c, &computepb.DeleteRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: rname}); err == nil {
			_ = op.Wait(c)
		}
		if abandoned != "" {
			if op, err := vms.Delete(c, &computepb.DeleteInstanceRequest{Project: project, Zone: zone, Instance: abandoned}); err == nil {
				_ = op.Wait(c)
			}
		}
	})
	op, err := igms.Insert(ctx, &computepb.InsertInstanceGroupManagerRequest{Project: project, Zone: zone,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String(name), BaseInstanceName: proto.String(name),
			InstanceTemplate: proto.String("global/instanceTemplates/" + tpl), TargetSize: proto.Int32(2),
			TargetPools: []string{"regions/" + region + "/targetPools/" + p1}}})
	do("the zonal group", op, err)
	managed := func() []string {
		var out []string
		it := igms.ListManagedInstances(ctx, &computepb.ListManagedInstancesInstanceGroupManagersRequest{Project: project, Zone: zone, InstanceGroupManager: name})
		for {
			mi, err := it.Next()
			if err != nil {
				sort.Strings(out)
				return out
			}
			if mi.GetInstanceStatus() == "RUNNING" && mi.GetCurrentAction() == "NONE" {
				out = append(out, mi.GetName())
			}
		}
	}
	var both []string
	waitFor(t, "the zonal group's 2 VMs running", 10*time.Minute, func() bool { both = managed(); return len(both) == 2 })
	if got := migPoolMembers(ctx, pools, project, region, p1); strings.Join(got, ",") != strings.Join(both, ",") {
		t.Fatalf("%s after insert: %v, want %v", p1, got, both)
	}
	g, err := igms.Get(ctx, &computepb.GetInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name})
	if err != nil || len(g.GetTargetPools()) != 1 || !strings.HasSuffix(g.GetTargetPools()[0], "/projects/"+project+"/regions/"+region+"/targetPools/"+p1) {
		t.Fatalf("the group's targetPools: %v, %v", g.GetTargetPools(), err)
	}
	set := func(fp string, refs ...string) error {
		op, err := igms.SetTargetPools(ctx, &computepb.SetTargetPoolsInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name,
			InstanceGroupManagersSetTargetPoolsRequestResource: &computepb.InstanceGroupManagersSetTargetPoolsRequest{TargetPools: refs, Fingerprint: proto.String(fp)}})
		if err == nil {
			err = op.Wait(ctx)
		}
		return err
	}
	if err := set(base64.StdEncoding.EncodeToString([]byte("stale")), "regions/"+region+"/targetPools/"+p2); computeCode(err) != 412 {
		t.Fatalf("setTargetPools with a stale fingerprint: %v, want 412", err)
	}
	if err := set(g.GetFingerprint(), "regions/europe-west1/targetPools/"+far); computeCode(err) != 400 {
		t.Fatalf("setTargetPools with a pool of another region: %v, want 400", err)
	}
	if err := set(g.GetFingerprint(), g.GetTargetPools()[0][:strings.LastIndex(g.GetTargetPools()[0], "/")+1]+p2); err != nil {
		t.Fatalf("setTargetPools: %v", err)
	}
	if got := migPoolMembers(ctx, pools, project, region, p2); strings.Join(got, ",") != strings.Join(both, ",") {
		t.Fatalf("%s after setTargetPools: %v, want %v", p2, got, both)
	}
	if got := migPoolMembers(ctx, pools, project, region, p1); len(got) != 0 {
		t.Fatalf("%s after setTargetPools: %v, want none", p1, got)
	}

	// Abandoned: out of the group's pool, still running.
	abandoned = both[0]
	op, err = igms.AbandonInstances(ctx, &computepb.AbandonInstancesInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name,
		InstanceGroupManagersAbandonInstancesRequestResource: &computepb.InstanceGroupManagersAbandonInstancesRequest{Instances: []string{"zones/" + zone + "/instances/" + abandoned}}})
	do("abandonInstances", op, err)
	waitFor(t, abandoned+" out of "+p2, 3*time.Minute, func() bool {
		return strings.Join(migPoolMembers(ctx, pools, project, region, p2), ",") == both[1]
	})
	if vm, err := vms.Get(ctx, &computepb.GetInstanceRequest{Project: project, Zone: zone, Instance: abandoned}); err != nil || vm.GetStatus() != "RUNNING" {
		t.Fatalf("the abandoned VM: %v, %v", vm.GetStatus(), err)
	}

	// Regional.
	op, err = rigms.Insert(ctx, &computepb.InsertRegionInstanceGroupManagerRequest{Project: project, Region: region,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String(rname), BaseInstanceName: proto.String(rname),
			InstanceTemplate: proto.String("global/instanceTemplates/" + tpl), TargetSize: proto.Int32(1),
			TargetPools: []string{"regions/" + region + "/targetPools/" + p1},
			DistributionPolicy: &computepb.DistributionPolicy{Zones: []*computepb.DistributionPolicyZoneConfiguration{
				{Zone: proto.String("zones/us-central1-a")}, {Zone: proto.String("zones/us-central1-b")}}},
			UpdatePolicy: &computepb.InstanceGroupManagerUpdatePolicy{InstanceRedistributionType: proto.String("NONE")}}})
	do("the regional group", op, err)
	var rvm string
	waitFor(t, "the regional group's VM in "+p1, 10*time.Minute, func() bool {
		got := migPoolMembers(ctx, pools, project, region, p1)
		if len(got) == 1 {
			rvm = got[0]
		}
		return len(got) == 1
	})
	op, err = rigms.SetTargetPools(ctx, &computepb.SetTargetPoolsRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: rname,
		RegionInstanceGroupManagersSetTargetPoolsRequestResource: &computepb.RegionInstanceGroupManagersSetTargetPoolsRequest{
			TargetPools: []string{"regions/" + region + "/targetPools/" + p1, "regions/" + region + "/targetPools/" + p2}}})
	do("regional setTargetPools", op, err)
	if got := migPoolMembers(ctx, pools, project, region, p1); strings.Join(got, ",") != rvm {
		t.Fatalf("%s after the regional setTargetPools: %v, want %s", p1, got, rvm)
	}
	if got := migPoolMembers(ctx, pools, project, region, p2); !strings.Contains(strings.Join(got, ","), rvm) || len(got) != 2 {
		t.Fatalf("%s after the regional setTargetPools: %v, want %s and %s", p2, got, both[1], rvm)
	}
	rg, err := rigms.Get(ctx, &computepb.GetRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: rname})
	if err != nil || len(rg.GetTargetPools()) != 2 {
		t.Fatalf("the regional group's targetPools: %v, %v", rg.GetTargetPools(), err)
	}
	op, err = rigms.Delete(ctx, &computepb.DeleteRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: rname})
	do("the regional group's deletion", op, err)
	if got := migPoolMembers(ctx, pools, project, region, p1); len(got) != 0 {
		t.Fatalf("%s after the regional group's deletion: %v", p1, got)
	}
	if got := migPoolMembers(ctx, pools, project, region, p2); strings.Join(got, ",") != both[1] {
		t.Fatalf("%s after the regional group's deletion: %v, want %s", p2, got, both[1])
	}
}

// TestGcloudComputeMIGTargetPools2319 (#2319): gcloud compute
// instance-groups managed create --target-pool puts the group's VM in the
// pool; set-target-pools --target-pools moves it (describe reads the new
// pool, target-pools describe lists the VM); set-target-pools
// --target-pools "" clears them ("To clear the set of Target Pools pass in
// an empty list"); a regional group's set-target-pools --region is
// taken, describe reading the pool.
// covers: compute.instanceGroupManagers.setTargetPools, compute.regionInstanceGroupManagers.setTargetPools
func TestGcloudComputeMIGTargetPools2319(t *testing.T) {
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
	tpl, name, rname := fmt.Sprintf("gtp-t-%d", sfx), fmt.Sprintf("gtp-%d", sfx), fmt.Sprintf("grtp-%d", sfx)
	p1, p2 := fmt.Sprintf("gtp1-%d", sfx), fmt.Sprintf("gtp2-%d", sfx)
	groupTemplate(t, ctx, tpls, h.Project(), tpl, "")
	t.Cleanup(func() {
		_, _ = run("compute", "instance-groups", "managed", "delete", name, "--zone", zone)
		_, _ = run("compute", "instance-groups", "managed", "delete", rname, "--region", region)
		_, _ = run("compute", "target-pools", "delete", p1, p2, "--region", region)
	})
	gc("compute", "target-pools", "create", p1, "--region", region)
	gc("compute", "target-pools", "create", p2, "--region", region)
	gc("compute", "instance-groups", "managed", "create", name, "--zone", zone, "--template", tpl, "--size", "1", "--target-pool", p1)
	members := func(pool string) string {
		return gc("compute", "target-pools", "describe", pool, "--region", region, "--format=value(instances.basename())")
	}
	var vm string
	waitFor(t, "the group's VM in "+p1, 10*time.Minute, func() bool {
		vm = members(p1)
		return vm != ""
	})
	if !strings.HasPrefix(vm, name+"-") {
		t.Fatalf("%s lists %q, want the group's VM", p1, vm)
	}
	gc("compute", "instance-groups", "managed", "set-target-pools", name, "--zone", zone, "--target-pools", p2)
	if got := gc("compute", "instance-groups", "managed", "describe", name, "--zone", zone, "--format=value(targetPools.basename())"); got != p2 {
		t.Fatalf("describe targetPools after set-target-pools: %q, want %s", got, p2)
	}
	if got, old := members(p2), members(p1); got != vm || old != "" {
		t.Fatalf("after set-target-pools: %s lists %q, %s lists %q; want %s and none", p2, got, p1, old, vm)
	}
	gc("compute", "instance-groups", "managed", "set-target-pools", name, "--zone", zone, "--target-pools", "")
	if got, pool := gc("compute", "instance-groups", "managed", "describe", name, "--zone", zone, "--format=value(targetPools)"), members(p2); got != "" || pool != "" {
		t.Fatalf("after clearing: describe targetPools %q, %s lists %q", got, p2, pool)
	}

	gc("compute", "instance-groups", "managed", "create", rname, "--region", region, "--template", tpl, "--size", "0",
		"--zones", "us-central1-a,us-central1-b", "--instance-redistribution-type", "NONE")
	gc("compute", "instance-groups", "managed", "set-target-pools", rname, "--region", region, "--target-pools", p1)
	if got := gc("compute", "instance-groups", "managed", "describe", rname, "--region", region, "--format=value(targetPools.basename())"); got != p1 {
		t.Fatalf("regional describe targetPools: %q, want %s", got, p1)
	}
}

// TestTerraformComputeMIGTargetPools2319 (#2319): Terraform's
// google_compute_target_pool (two) and google_compute_instance_group_manager
// with target_pools = [the first] apply through `cloudburrow terraform`
// with egress to Google blocked; the official client reads the group's VM
// in the first pool; the plan is clean; target_pools = [the second] applies
// in place, the VM moving, plan clean; a google_compute_region_instance_
// group_manager of 0 with target_pools takes them too; destroy removes it
// all.
// covers: compute.instanceGroupManagers.insert, compute.instanceGroupManagers.get, compute.regionInstanceGroupManagers.insert, compute.regionInstanceGroupManagers.get, compute.targetPools.insert, compute.targetPools.get, compute.targetPools.delete
func TestTerraformComputeMIGTargetPools2319(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	igms, err := computeapi.NewInstanceGroupManagersRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	rigms, _ := computeapi.NewRegionInstanceGroupManagersRESTClient(ctx, opts...)
	pools, _ := computeapi.NewTargetPoolsRESTClient(ctx, opts...)
	m := newTFModule(t)
	const zone, region = "us-central1-a", "us-central1"
	name := fmt.Sprintf("tftp-%d", time.Now().UnixNano()%1e6)
	module := func(pool string) string {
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
resource "google_compute_target_pool" "a" {
  project = %[1]q
  name    = "%[2]s-a"
  region  = %[4]q
}
resource "google_compute_target_pool" "b" {
  project = %[1]q
  name    = "%[2]s-b"
  region  = %[4]q
}
resource "google_compute_instance_group_manager" "mig" {
  project            = %[1]q
  name               = %[2]q
  zone               = %[3]q
  base_instance_name = %[2]q
  target_size        = 1
  target_pools       = [google_compute_target_pool.%[5]s.self_link]
  wait_for_instances = false
  version {
    instance_template = google_compute_instance_template.tpl.id
    name              = "primary"
  }
}
resource "google_compute_region_instance_group_manager" "rmig" {
  project                   = %[1]q
  name                      = "%[2]s-r"
  region                    = %[4]q
  base_instance_name        = "%[2]s-r"
  target_size               = 0
  target_pools              = [google_compute_target_pool.%[5]s.self_link]
  distribution_policy_zones = ["us-central1-a", "us-central1-b"]
  wait_for_instances        = false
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
}
`, m.project, name, zone, region, pool)
	}
	check := func(pool, other string) {
		t.Helper()
		g, err := igms.Get(ctx, &computepb.GetInstanceGroupManagerRequest{Project: m.project, Zone: zone, InstanceGroupManager: name})
		if err != nil || len(g.GetTargetPools()) != 1 || !strings.HasSuffix(g.GetTargetPools()[0], "/targetPools/"+pool) {
			t.Fatalf("the group's targetPools: %v, %v; want %s", g.GetTargetPools(), err, pool)
		}
		rg, err := rigms.Get(ctx, &computepb.GetRegionInstanceGroupManagerRequest{Project: m.project, Region: region, InstanceGroupManager: name + "-r"})
		if err != nil || len(rg.GetTargetPools()) != 1 || !strings.HasSuffix(rg.GetTargetPools()[0], "/targetPools/"+pool) {
			t.Fatalf("the regional group's targetPools: %v, %v; want %s", rg.GetTargetPools(), err, pool)
		}
		waitFor(t, "the group's VM in "+pool, 10*time.Minute, func() bool {
			got := migPoolMembers(ctx, pools, m.project, region, pool)
			return len(got) == 1 && strings.HasPrefix(got[0], name+"-") && len(migPoolMembers(ctx, pools, m.project, region, other)) == 0
		})
	}
	m.write(module("a"))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	check(name+"-a", name+"-b")
	m.planClean()
	m.write(module("b"))
	m.apply()
	check(name+"-b", name+"-a")
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := igms.Get(ctx, &computepb.GetInstanceGroupManagerRequest{Project: m.project, Zone: zone, InstanceGroupManager: name}); computeCode(err) != 404 {
		t.Errorf("the group after destroy: %v", err)
	}
	if _, err := pools.Get(ctx, &computepb.GetTargetPoolRequest{Project: m.project, Region: region, TargetPool: name + "-b"}); computeCode(err) != 404 {
		t.Errorf("the pool after destroy: %v", err)
	}
}
