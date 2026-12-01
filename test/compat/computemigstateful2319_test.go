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

// metadataOf is a VM's metadata as a map.
func metadataOf(vm *computepb.Instance) map[string]string {
	out := map[string]string{}
	for _, it := range vm.GetMetadata().GetItems() {
		out[it.GetKey()] = it.GetValue()
	}
	return out
}

// diskByDevice is a VM's attached disk of a device name, nil for none.
func diskByDevice(vm *computepb.Instance, dev string) *computepb.AttachedDisk {
	for _, d := range vm.GetDisks() {
		if d.GetDeviceName() == dev {
			return d
		}
	}
	return nil
}

// TestComputeMIGStateful2319 (#2319), the official compute/apiv1 REST
// clients, as configuring-stateful-disks-in-migs, configuring-stateful-
// ip-addresses-in-migs, configuring-stateful-metadata-in-migs and
// applying-viewing-removing-stateful-config-in-migs document them (read
// 2026-12-01). A zonal group of 2 whose template has a data disk, with a
// stateful policy (the data disk, deleted on permanent instance deletion;
// nic0's internal IP, never deleted): each VM's preservedStateFromPolicy
// names its data disk and its internal IP's promoted static address
// (IN_USE); status.stateful.hasStatefulConfig. recreateInstances keeps the
// VM's data disk and IP. A per-instance config (stateful metadata) is
// UNAPPLIED until applyUpdatesToInstances applies it: EFFECTIVE, the
// metadata on the VM; patchPerInstanceConfigs adds a key, a stale
// fingerprint is refused (412). createInstances makes a VM by name with its
// config, targetSize up by one. deletePerInstanceConfigs: UNAPPLIED_DELETION,
// then gone once applied. abandonInstances deletes the abandoned VM's
// config, the VM keeping its data disk; deleteInstances deletes the
// other's data disk (ON_PERMANENT_INSTANCE_DELETION) and keeps its
// address reserved (NEVER). Refused: an autoscaler of the group (400). A
// regional group (redistribution NONE): createInstances, and its configs
// listed, updated, patched and deleted through the regional client.
// covers: compute.instanceGroupManagers.listPerInstanceConfigs, compute.instanceGroupManagers.updatePerInstanceConfigs, compute.instanceGroupManagers.patchPerInstanceConfigs, compute.instanceGroupManagers.deletePerInstanceConfigs, compute.instanceGroupManagers.createInstances, compute.regionInstanceGroupManagers.listPerInstanceConfigs, compute.regionInstanceGroupManagers.updatePerInstanceConfigs, compute.regionInstanceGroupManagers.patchPerInstanceConfigs, compute.regionInstanceGroupManagers.deletePerInstanceConfigs, compute.regionInstanceGroupManagers.createInstances, compute.instanceGroupManagers.insert, compute.instanceGroupManagers.listManagedInstances, compute.instanceGroupManagers.recreateInstances, compute.instanceGroupManagers.applyUpdatesToInstances, compute.instanceGroupManagers.abandonInstances, compute.instanceGroupManagers.deleteInstances, compute.addresses.get, compute.disks.get
func TestComputeMIGStateful2319(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	t.Cleanup(cancel)
	project, zone, region := h.Project(), "us-central1-a", "us-central1"
	tpls, err := computeapi.NewInstanceTemplatesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	igms, _ := computeapi.NewInstanceGroupManagersRESTClient(ctx, opts...)
	rigms, _ := computeapi.NewRegionInstanceGroupManagersRESTClient(ctx, opts...)
	vms, _ := computeapi.NewInstancesRESTClient(ctx, opts...)
	disks, _ := computeapi.NewDisksRESTClient(ctx, opts...)
	addrs, _ := computeapi.NewAddressesRESTClient(ctx, opts...)
	autoscalers, _ := computeapi.NewAutoscalersRESTClient(ctx, opts...)
	sfx := time.Now().UnixNano() % 1e6
	tpl, name, rname := fmt.Sprintf("sf-t-%d", sfx), fmt.Sprintf("sf-%d", sfx), fmt.Sprintf("rsf-%d", sfx)
	do := func(what string, op *computeapi.Operation, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if err := op.Wait(ctx); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	must := func(what string) func(*computeapi.Operation, error) {
		return func(op *computeapi.Operation, err error) {
			t.Helper()
			do(what, op, err)
		}
	}
	try := func(op *computeapi.Operation, err error) error {
		if err == nil {
			err = op.Wait(ctx)
		}
		return err
	}
	// The template: a boot disk and a 10 GB data disk of device name data.
	op, err := tpls.Insert(ctx, &computepb.InsertInstanceTemplateRequest{Project: project, InstanceTemplateResource: &computepb.InstanceTemplate{
		Name: proto.String(tpl), Properties: &computepb.InstanceProperties{MachineType: proto.String("e2-small"),
			Disks: []*computepb.AttachedDisk{
				{Boot: proto.Bool(true), AutoDelete: proto.Bool(true), InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}},
				{DeviceName: proto.String("data"), AutoDelete: proto.Bool(true), InitializeParams: &computepb.AttachedDiskInitializeParams{DiskSizeGb: proto.Int64(10)}}},
			NetworkInterfaces: []*computepb.NetworkInterface{{Network: proto.String("global/networks/default")}}}}})
	do("the template", op, err)
	abandoned, kept := "", map[string]bool{} // an abandoned VM; addresses and disks left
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
		for k := range kept {
			if strings.Contains(k, "/addresses/") {
				if op, err := addrs.Delete(c, &computepb.DeleteAddressRequest{Project: project, Region: region, Address: k[strings.LastIndex(k, "/")+1:]}); err == nil {
					_ = op.Wait(c)
				}
			} else if op, err := disks.Delete(c, &computepb.DeleteDiskRequest{Project: project, Zone: zone, Disk: k[strings.LastIndex(k, "/")+1:]}); err == nil {
				_ = op.Wait(c)
			}
		}
		if op, err := tpls.Delete(c, &computepb.DeleteInstanceTemplateRequest{Project: project, InstanceTemplate: tpl}); err == nil {
			_ = op.Wait(c)
		}
	})
	op, err = igms.Insert(ctx, &computepb.InsertInstanceGroupManagerRequest{Project: project, Zone: zone,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String(name), BaseInstanceName: proto.String(name),
			InstanceTemplate: proto.String("global/instanceTemplates/" + tpl), TargetSize: proto.Int32(2),
			StatefulPolicy: &computepb.StatefulPolicy{PreservedState: &computepb.StatefulPolicyPreservedState{
				Disks:       map[string]*computepb.StatefulPolicyPreservedStateDiskDevice{"data": {AutoDelete: proto.String("ON_PERMANENT_INSTANCE_DELETION")}},
				InternalIPs: map[string]*computepb.StatefulPolicyPreservedStateNetworkIp{"nic0": {AutoDelete: proto.String("NEVER")}}}}}})
	do("the stateful group", op, err)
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
	settled := func(n int) bool {
		l := managed()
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
	pics := func() map[string]*computepb.PerInstanceConfig {
		out := map[string]*computepb.PerInstanceConfig{}
		it := igms.ListPerInstanceConfigs(ctx, &computepb.ListPerInstanceConfigsInstanceGroupManagersRequest{Project: project, Zone: zone, InstanceGroupManager: name})
		for {
			p, err := it.Next()
			if err != nil {
				return out
			}
			out[p.GetName()] = p
		}
	}
	vmOf := func(n string) *computepb.Instance {
		t.Helper()
		vm, err := vms.Get(ctx, &computepb.GetInstanceRequest{Project: project, Zone: zone, Instance: n})
		if err != nil {
			t.Fatalf("%s: %v", n, err)
		}
		return vm
	}
	waitFor(t, "the group's 2 VMs running", 10*time.Minute, func() bool { return settled(2) })
	var vm1, vm2 string
	for n, mi := range managed() {
		ps := mi.GetPreservedStateFromPolicy()
		d := ps.GetDisks()["data"]
		ip := ps.GetInternalIPs()["nic0"]
		if !strings.HasSuffix(d.GetSource(), "/zones/"+zone+"/disks/"+n+"-1") || d.GetAutoDelete() != "ON_PERMANENT_INSTANCE_DELETION" ||
			!strings.Contains(ip.GetIpAddress().GetAddress(), "/regions/"+region+"/addresses/") || ip.GetAutoDelete() != "NEVER" {
			t.Fatalf("%s's preservedStateFromPolicy: %v", n, ps)
		}
		a, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: project, Region: region, Address: ip.GetIpAddress().GetAddress()[strings.LastIndex(ip.GetIpAddress().GetAddress(), "/")+1:]})
		if err != nil || a.GetStatus() != "IN_USE" || a.GetAddress() != vmOf(n).GetNetworkInterfaces()[0].GetNetworkIP() {
			t.Fatalf("%s's promoted address: %v, %v", n, a, err)
		}
		kept[a.GetSelfLink()] = true
		if vm1 == "" {
			vm1 = n
		} else {
			vm2 = n
		}
	}
	g, err := igms.Get(ctx, &computepb.GetInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name})
	if err != nil || !g.GetStatus().GetStateful().GetHasStatefulConfig() {
		t.Fatalf("status.stateful: %v, %v", g.GetStatus().GetStateful(), err)
	}
	if err := try(autoscalers.Insert(ctx, &computepb.InsertAutoscalerRequest{Project: project, Zone: zone, AutoscalerResource: &computepb.Autoscaler{
		Name: proto.String(name), Target: proto.String("zones/" + zone + "/instanceGroupManagers/" + name),
		AutoscalingPolicy: &computepb.AutoscalingPolicy{MaxNumReplicas: proto.Int32(3)}}})); computeCode(err) != 400 {
		t.Errorf("an autoscaler of a stateful group: %v, want 400", err)
	}

	// recreateInstances keeps the data disk and the IP.
	before := vmOf(vm1)
	src, ip := diskByDevice(before, "data").GetSource(), before.GetNetworkInterfaces()[0].GetNetworkIP()
	must("recreateInstances")(igms.RecreateInstances(ctx, &computepb.RecreateInstancesInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name,
		InstanceGroupManagersRecreateInstancesRequestResource: &computepb.InstanceGroupManagersRecreateInstancesRequest{Instances: []string{"zones/" + zone + "/instances/" + vm1}}}))
	waitFor(t, vm1+" recreated", 10*time.Minute, func() bool {
		vm, err := vms.Get(ctx, &computepb.GetInstanceRequest{Project: project, Zone: zone, Instance: vm1})
		return err == nil && vm.GetId() != before.GetId() && settled(2)
	})
	after := vmOf(vm1)
	if diskByDevice(after, "data").GetSource() != src || after.GetNetworkInterfaces()[0].GetNetworkIP() != ip {
		t.Fatalf("after recreate: data %s (was %s), IP %s (was %s)", diskByDevice(after, "data").GetSource(), src, after.GetNetworkInterfaces()[0].GetNetworkIP(), ip)
	}

	// A per-instance config: stateful metadata.
	must("updatePerInstanceConfigs")(igms.UpdatePerInstanceConfigs(ctx, &computepb.UpdatePerInstanceConfigsInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name,
		InstanceGroupManagersUpdatePerInstanceConfigsReqResource: &computepb.InstanceGroupManagersUpdatePerInstanceConfigsReq{PerInstanceConfigs: []*computepb.PerInstanceConfig{
			{Name: proto.String(vm1), PreservedState: &computepb.PreservedState{Metadata: map[string]string{"role": "primary"}}}}}}))
	if p := pics()[vm1]; p.GetStatus() != "UNAPPLIED" || p.GetPreservedState().GetMetadata()["role"] != "primary" || p.GetFingerprint() == "" {
		t.Fatalf("the config before it is applied: %v", p)
	}
	apply := func(n string) {
		t.Helper()
		must("applyUpdatesToInstances")(igms.ApplyUpdatesToInstances(ctx, &computepb.ApplyUpdatesToInstancesInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name,
			InstanceGroupManagersApplyUpdatesRequestResource: &computepb.InstanceGroupManagersApplyUpdatesRequest{Instances: []string{"zones/" + zone + "/instances/" + n},
				MinimalAction: proto.String("NONE")}}))
	}
	apply(vm1)
	waitFor(t, "the config applied", 3*time.Minute, func() bool { return pics()[vm1].GetStatus() == "EFFECTIVE" })
	if md := metadataOf(vmOf(vm1)); md["role"] != "primary" {
		t.Fatalf("%s's metadata once its config is applied: %v", vm1, md)
	}
	if mi := managed()[vm1]; mi.GetPreservedStateFromConfig().GetMetadata()["role"] != "primary" {
		t.Fatalf("preservedStateFromConfig: %v", mi.GetPreservedStateFromConfig())
	}
	cur := pics()[vm1]
	stale := &computepb.PerInstanceConfig{Name: proto.String(vm1), Fingerprint: proto.String("AAAAAAAAAAA="), PreservedState: &computepb.PreservedState{Metadata: map[string]string{"x": "y"}}}
	if err := try(igms.PatchPerInstanceConfigs(ctx, &computepb.PatchPerInstanceConfigsInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name,
		InstanceGroupManagersPatchPerInstanceConfigsReqResource: &computepb.InstanceGroupManagersPatchPerInstanceConfigsReq{PerInstanceConfigs: []*computepb.PerInstanceConfig{stale}}})); computeCode(err) != 412 {
		t.Errorf("patchPerInstanceConfigs with a stale fingerprint: %v, want 412", err)
	}
	must("patchPerInstanceConfigs")(igms.PatchPerInstanceConfigs(ctx, &computepb.PatchPerInstanceConfigsInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name,
		InstanceGroupManagersPatchPerInstanceConfigsReqResource: &computepb.InstanceGroupManagersPatchPerInstanceConfigsReq{PerInstanceConfigs: []*computepb.PerInstanceConfig{
			{Name: proto.String(vm1), Fingerprint: cur.Fingerprint, PreservedState: &computepb.PreservedState{Metadata: map[string]string{"tier": "gold"}}}}}}))
	if p := pics()[vm1]; p.GetPreservedState().GetMetadata()["role"] != "primary" || p.GetPreservedState().GetMetadata()["tier"] != "gold" {
		t.Fatalf("after the patch: %v", p)
	}

	// createInstances: a VM by name with its config.
	made := name + "-db"
	must("createInstances")(igms.CreateInstances(ctx, &computepb.CreateInstancesInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name,
		InstanceGroupManagersCreateInstancesRequestResource: &computepb.InstanceGroupManagersCreateInstancesRequest{Instances: []*computepb.PerInstanceConfig{
			{Name: proto.String(made), PreservedState: &computepb.PreservedState{Metadata: map[string]string{"shard": "7"}}}}}}))
	if g, _ := igms.Get(ctx, &computepb.GetInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name}); g.GetTargetSize() != 3 {
		t.Fatalf("targetSize after createInstances: %d", g.GetTargetSize())
	}
	waitFor(t, made+" running", 10*time.Minute, func() bool { return settled(3) })
	if md := metadataOf(vmOf(made)); md["shard"] != "7" {
		t.Fatalf("%s's metadata: %v", made, md)
	}
	if p := pics()[made]; p.GetStatus() != "EFFECTIVE" {
		t.Fatalf("%s's config: %v", made, p)
	}

	// deletePerInstanceConfigs: UNAPPLIED_DELETION, then gone.
	must("deletePerInstanceConfigs")(igms.DeletePerInstanceConfigs(ctx, &computepb.DeletePerInstanceConfigsInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name,
		InstanceGroupManagersDeletePerInstanceConfigsReqResource: &computepb.InstanceGroupManagersDeletePerInstanceConfigsReq{Names: []string{made}}}))
	if p, ok := pics()[made]; ok && p.GetStatus() != "UNAPPLIED_DELETION" {
		t.Fatalf("a deleted config before it is applied: %v", p)
	}
	apply(made)
	waitFor(t, made+"'s config gone", 3*time.Minute, func() bool { _, ok := pics()[made]; return !ok })
	if md := metadataOf(vmOf(made)); md["shard"] != "" {
		t.Fatalf("%s's metadata after its config's deletion: %v", made, md)
	}

	// abandonInstances deletes vm1's config; the VM keeps its data disk.
	must("abandonInstances")(igms.AbandonInstances(ctx, &computepb.AbandonInstancesInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name,
		InstanceGroupManagersAbandonInstancesRequestResource: &computepb.InstanceGroupManagersAbandonInstancesRequest{Instances: []string{"zones/" + zone + "/instances/" + vm1}}}))
	abandoned = vm1
	if _, ok := pics()[vm1]; ok {
		t.Fatalf("%s's config after abandonInstances", vm1)
	}
	waitFor(t, vm1+" out of the group", 3*time.Minute, func() bool { _, ok := managed()[vm1]; return !ok })
	if d := diskByDevice(vmOf(vm1), "data"); d == nil || d.GetSource() != src || d.GetAutoDelete() {
		t.Fatalf("the abandoned VM's data disk: %v", d)
	}
	kept[src] = true

	// deleteInstances: vm2's data disk deleted, its address kept reserved.
	v2 := vmOf(vm2)
	src2, ip2 := diskByDevice(v2, "data").GetSource(), managed()[vm2].GetPreservedStateFromPolicy().GetInternalIPs()["nic0"].GetIpAddress().GetAddress()
	must("deleteInstances")(igms.DeleteInstances(ctx, &computepb.DeleteInstancesInstanceGroupManagerRequest{Project: project, Zone: zone, InstanceGroupManager: name,
		InstanceGroupManagersDeleteInstancesRequestResource: &computepb.InstanceGroupManagersDeleteInstancesRequest{Instances: []string{"zones/" + zone + "/instances/" + vm2}}}))
	waitFor(t, vm2+" deleted", 5*time.Minute, func() bool {
		_, err := vms.Get(ctx, &computepb.GetInstanceRequest{Project: project, Zone: zone, Instance: vm2})
		return computeCode(err) == 404
	})
	waitFor(t, vm2+"'s data disk deleted", 2*time.Minute, func() bool {
		_, err := disks.Get(ctx, &computepb.GetDiskRequest{Project: project, Zone: zone, Disk: src2[strings.LastIndex(src2, "/")+1:]})
		return computeCode(err) == 404
	})
	if a, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: project, Region: region, Address: ip2[strings.LastIndex(ip2, "/")+1:]}); err != nil || a.GetStatus() != "RESERVED" {
		t.Fatalf("%s's address (NEVER) after deleteInstances: %v, %v", vm2, a, err)
	}

	// Regional: createInstances and the configs through the regional client.
	op, err = rigms.Insert(ctx, &computepb.InsertRegionInstanceGroupManagerRequest{Project: project, Region: region,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String(rname), BaseInstanceName: proto.String(rname),
			InstanceTemplate: proto.String("global/instanceTemplates/" + tpl), TargetSize: proto.Int32(0),
			DistributionPolicy: &computepb.DistributionPolicy{Zones: []*computepb.DistributionPolicyZoneConfiguration{
				{Zone: proto.String("zones/us-central1-a")}, {Zone: proto.String("zones/us-central1-b")}}},
			UpdatePolicy: &computepb.InstanceGroupManagerUpdatePolicy{InstanceRedistributionType: proto.String("NONE")}}})
	do("the regional group", op, err)
	rmade := rname + "-0"
	must("regional createInstances")(rigms.CreateInstances(ctx, &computepb.CreateInstancesRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: rname,
		RegionInstanceGroupManagersCreateInstancesRequestResource: &computepb.RegionInstanceGroupManagersCreateInstancesRequest{Instances: []*computepb.PerInstanceConfig{
			{Name: proto.String(rmade), PreservedState: &computepb.PreservedState{Metadata: map[string]string{"k": "1"}}}}}}))
	rpics := func() map[string]*computepb.PerInstanceConfig {
		out := map[string]*computepb.PerInstanceConfig{}
		it := rigms.ListPerInstanceConfigs(ctx, &computepb.ListPerInstanceConfigsRegionInstanceGroupManagersRequest{Project: project, Region: region, InstanceGroupManager: rname})
		for {
			p, err := it.Next()
			if err != nil {
				return out
			}
			out[p.GetName()] = p
		}
	}
	waitFor(t, rmade+"'s config effective", 10*time.Minute, func() bool { return rpics()[rmade].GetStatus() == "EFFECTIVE" })
	must("regional updatePerInstanceConfigs")(rigms.UpdatePerInstanceConfigs(ctx, &computepb.UpdatePerInstanceConfigsRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: rname,
		RegionInstanceGroupManagerUpdateInstanceConfigReqResource: &computepb.RegionInstanceGroupManagerUpdateInstanceConfigReq{PerInstanceConfigs: []*computepb.PerInstanceConfig{
			{Name: proto.String(rmade), PreservedState: &computepb.PreservedState{Metadata: map[string]string{"k": "2"}}}}}}))
	must("regional patchPerInstanceConfigs")(rigms.PatchPerInstanceConfigs(ctx, &computepb.PatchPerInstanceConfigsRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: rname,
		RegionInstanceGroupManagerPatchInstanceConfigReqResource: &computepb.RegionInstanceGroupManagerPatchInstanceConfigReq{PerInstanceConfigs: []*computepb.PerInstanceConfig{
			{Name: proto.String(rmade), PreservedState: &computepb.PreservedState{Metadata: map[string]string{"j": "3"}}}}}}))
	if p := rpics()[rmade]; p.GetStatus() != "UNAPPLIED" || p.GetPreservedState().GetMetadata()["k"] != "2" || p.GetPreservedState().GetMetadata()["j"] != "3" {
		t.Fatalf("the regional config after update and patch: %v", p)
	}
	must("regional deletePerInstanceConfigs")(rigms.DeletePerInstanceConfigs(ctx, &computepb.DeletePerInstanceConfigsRegionInstanceGroupManagerRequest{Project: project, Region: region, InstanceGroupManager: rname,
		RegionInstanceGroupManagerDeleteInstanceConfigReqResource: &computepb.RegionInstanceGroupManagerDeleteInstanceConfigReq{Names: []string{rmade}}}))
	if p, ok := rpics()[rmade]; ok && p.GetStatus() != "UNAPPLIED_DELETION" {
		t.Fatalf("the deleted regional config: %v", p)
	}
}

// TestGcloudComputeMIGStateful2319 (#2319): the pinned gcloud through
// gcloud-setup, egress to Google blocked, as configuring-stateful-disks-
// in-migs and the instance-configs reference give it: instance-groups
// managed create --stateful-disk device-name=persistent-disk-0,auto-
// delete=on-permanent-instance-deletion --stateful-internal-ip
// enabled; describe reads the stateful policy; update --stateful-
// external-ip enabled adds to it; create-instance --instance NAME
// --stateful-metadata makes a VM by name; instance-configs create, list,
// update (--stateful-metadata, --remove-stateful-metadata) and delete;
// describe-instance reads preservedStateFromConfig.
// covers: compute.instanceGroupManagers.createInstances, compute.instanceGroupManagers.listPerInstanceConfigs, compute.instanceGroupManagers.updatePerInstanceConfigs, compute.instanceGroupManagers.patchPerInstanceConfigs, compute.instanceGroupManagers.deletePerInstanceConfigs
func TestGcloudComputeMIGStateful2319(t *testing.T) {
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
	tpl, name := fmt.Sprintf("gsf-t-%d", sfx), fmt.Sprintf("gsf-%d", sfx)
	groupTemplate(t, ctx, tpls, h.Project(), tpl, "")
	t.Cleanup(func() {
		_, _ = run("compute", "instance-groups", "managed", "delete", name, "--zone", zone)
		// The stateful IPs' addresses (NEVER deleted) are left reserved.
		out, _ := run("compute", "addresses", "list", "--filter", "name~^"+name, "--format=value(name)")
		for _, a := range strings.Fields(out) {
			_, _ = run("compute", "addresses", "delete", a, "--region", region)
		}
	})
	loc := []string{name, "--zone", zone}
	g := func(args ...string) string {
		t.Helper()
		return gc(append(append([]string{"compute", "instance-groups", "managed"}, args[0]), append(loc, args[1:]...)...)...)
	}
	g("create", "--template", tpl, "--size", "1",
		"--stateful-disk", "device-name=persistent-disk-0,auto-delete=on-permanent-instance-deletion", "--stateful-internal-ip", "enabled")
	var desc struct {
		StatefulPolicy struct {
			PreservedState struct {
				Disks       map[string]struct{ AutoDelete string }
				InternalIPs map[string]struct{ AutoDelete string }
				ExternalIPs map[string]struct{ AutoDelete string }
			}
		}
	}
	describe := func() {
		t.Helper()
		desc.StatefulPolicy.PreservedState.Disks, desc.StatefulPolicy.PreservedState.InternalIPs, desc.StatefulPolicy.PreservedState.ExternalIPs = nil, nil, nil
		if err := json.Unmarshal([]byte(g("describe", "--format=json")), &desc); err != nil {
			t.Fatal(err)
		}
	}
	describe()
	ps := desc.StatefulPolicy.PreservedState
	if ps.Disks["persistent-disk-0"].AutoDelete != "ON_PERMANENT_INSTANCE_DELETION" || ps.InternalIPs["nic0"].AutoDelete != "NEVER" {
		t.Fatalf("describe's statefulPolicy after create: %+v", ps)
	}
	g("update", "--stateful-external-ip", "enabled,auto-delete=on-permanent-instance-deletion")
	describe()
	if ps := desc.StatefulPolicy.PreservedState; ps.ExternalIPs["nic0"].AutoDelete != "ON_PERMANENT_INSTANCE_DELETION" || ps.InternalIPs["nic0"].AutoDelete != "NEVER" {
		t.Fatalf("describe's statefulPolicy after update: %+v", ps)
	}
	made := name + "-db"
	g("create-instance", "--instance", made, "--stateful-metadata", "role=primary")
	waitFor(t, made+" running", 10*time.Minute, func() bool {
		out, err := run(append([]string{"compute", "instance-groups", "managed", "list-instances"}, append(loc, "--format=json(instance,instanceStatus,currentAction)")...)...)
		var l []struct{ Instance, InstanceStatus, CurrentAction string }
		if err != nil || json.Unmarshal([]byte(out), &l) != nil || len(l) != 2 {
			return false
		}
		for _, i := range l {
			if i.InstanceStatus != "RUNNING" || i.CurrentAction != "NONE" {
				return false
			}
		}
		return true
	})
	if got := gc("compute", "instances", "describe", made, "--zone", zone, "--format=json(metadata)"); !strings.Contains(got, `"role"`) || !strings.Contains(got, `"primary"`) {
		t.Fatalf("%s's metadata: %s", made, got)
	}
	icfg := func(args ...string) string {
		t.Helper()
		return gc(append(append([]string{"compute", "instance-groups", "managed", "instance-configs"}, args[0]), append(loc, args[1:]...)...)...)
	}
	if out := icfg("list", "--format=value(name,preservedState.metadata)"); !strings.Contains(out, made) || !strings.Contains(out, "primary") {
		t.Fatalf("instance-configs list: %s", out)
	}
	icfg("update", "--instance", made, "--stateful-metadata", "tier=gold", "--remove-stateful-metadata", "role")
	var mi struct {
		PreservedStateFromConfig struct{ Metadata map[string]string }
	}
	waitFor(t, "the updated config applied", 3*time.Minute, func() bool {
		out, err := run(append([]string{"compute", "instance-groups", "managed", "describe-instance"}, append(loc, "--instance", made, "--format=json")...)...)
		mi.PreservedStateFromConfig.Metadata = nil
		return err == nil && json.Unmarshal([]byte(out), &mi) == nil && mi.PreservedStateFromConfig.Metadata["tier"] == "gold" && mi.PreservedStateFromConfig.Metadata["role"] == ""
	})
	// The other VM, made from the target size: a config of its own.
	var other string
	for _, l := range strings.Fields(g("list-instances", "--format=value(name)")) {
		if l != made {
			other = l
		}
	}
	icfg("create", "--instance", other, "--stateful-metadata", "k=v")
	if out := icfg("list", "--format=value(name)"); !strings.Contains(out, other) {
		t.Fatalf("instance-configs list after create: %s", out)
	}
	icfg("delete", "--instances", other+","+made)
	waitFor(t, "the configs deleted", 3*time.Minute, func() bool {
		out, err := run(append([]string{"compute", "instance-groups", "managed", "instance-configs", "list"}, append(loc, "--format=value(name)")...)...)
		return err == nil && strings.TrimSpace(out) == ""
	})
}
