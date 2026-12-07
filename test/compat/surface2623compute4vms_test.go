//go:build compat

package compat

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"
)

// The #2623 surface audit, part 4: the Compute Engine methods on VMs,
// disks, images, templates, groups and the load-balancing targets that
// name VMs (computevms shard: these boot VMs).

// vmRunning waits until a VM is RUNNING.
func (c cs4) vmRunning(vms *computeapi.InstancesClient, zone, name string) {
	c.t.Helper()
	waitFor(c.t, name+" RUNNING", 4*time.Minute, func() bool {
		i, err := vms.Get(c.ctx, &computepb.GetInstanceRequest{Project: c.p, Zone: zone, Instance: name})
		return err == nil && i.GetStatus() == "RUNNING"
	})
}

// covers: compute.instanceTemplates.insert, compute.instanceTemplates.get, compute.instanceTemplates.list, compute.instanceTemplates.aggregatedList, compute.instanceTemplates.delete, compute.disks.setLabels, compute.disks.testIamPermissions, compute.disks.aggregatedList, compute.snapshots.insert, compute.snapshots.testIamPermissions, compute.images.deprecate, compute.machineImages.list, compute.instances.setDeletionProtection, compute.instances.testIamPermissions, compute.targetInstances.list, compute.targetInstances.aggregatedList, compute.targetInstances.setSecurityPolicy, compute.targetInstances.testIamPermissions, compute.targetPools.list, compute.targetPools.aggregatedList, compute.targetPools.addInstance, compute.targetPools.removeInstance, compute.targetPools.getHealth, compute.targetPools.setBackup, compute.targetPools.setSecurityPolicy, compute.targetPools.testIamPermissions, compute.instanceGroups.removeInstances, compute.instanceGroups.aggregatedList
//
// TestComputeVMResourcesSurface2623 (#2623): instance templates, disks,
// snapshots, custom images, a VM and the load-balancing targets that name
// it, as their v1 references describe them. An instance template is made,
// read, listed, aggregated (under "global") and deleted; a blank disk is
// relabelled (a stale fingerprint is 412), aggregated by zone, and
// snapshotted with snapshots.insert; a custom image of it is deprecated
// with a replacement (getFromFamily then skips it; an unknown state is
// 400) and made ACTIVE again. A debian-12 VM is protected against deletion
// (its delete is 400 until setDeletionProtection lifts it). A target
// instance of the VM is listed, aggregated and given a CLOUD_ARMOR_NETWORK
// policy (a CLOUD_ARMOR one is 400). A target pool takes the VM by
// addInstance (one of another region is 400), reports it HEALTHY by
// getHealth while it runs (no health check), takes a backup pool and
// failover ratio by setBackup (a ratio past 1 and itself are 400) and a
// network edge policy, and lets it go by removeInstance. An unmanaged
// instance group lets the VM go by removeInstances and is aggregated.
// testIamPermissions on the disk, snapshot, VM, target instance and pool
// answers what was asked.
func TestComputeVMResourcesSurface2623(t *testing.T) {
	h := New(t)
	c := newCS4(t, h, 12*time.Minute)
	const region, zone = "us-central1", "us-central1-a"
	tpls, err := computeapi.NewInstanceTemplatesRESTClient(c.ctx, c.opts...)
	if err != nil {
		t.Fatal(err)
	}
	disks, _ := computeapi.NewDisksRESTClient(c.ctx, c.opts...)
	snaps, _ := computeapi.NewSnapshotsRESTClient(c.ctx, c.opts...)
	imgs, _ := computeapi.NewImagesRESTClient(c.ctx, c.opts...)
	mis, _ := computeapi.NewMachineImagesRESTClient(c.ctx, c.opts...)
	vms, _ := computeapi.NewInstancesRESTClient(c.ctx, c.opts...)
	tis, _ := computeapi.NewTargetInstancesRESTClient(c.ctx, c.opts...)
	tps, _ := computeapi.NewTargetPoolsRESTClient(c.ctx, c.opts...)
	igs, _ := computeapi.NewInstanceGroupsRESTClient(c.ctx, c.opts...)
	rsps, _ := computeapi.NewRegionSecurityPoliciesRESTClient(c.ctx, c.opts...)
	for _, cl := range []interface{ Close() error }{tpls, disks, snaps, imgs, mis, vms, tis, tps, igs, rsps} {
		t.Cleanup(func() { _ = cl.Close() })
	}

	// The VM first: it boots while the rest runs.
	vm := c.n("vm")
	c.ok("instances.insert")(vms.Insert(c.ctx, &computepb.InsertInstanceRequest{Project: c.p, Zone: zone, InstanceResource: &computepb.Instance{
		Name: proto.String(vm), MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"),
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
			InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
		NetworkInterfaces: []*computepb.NetworkInterface{{Network: proto.String("global/networks/default")}}}}))
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = vms.SetDeletionProtection(ctx, &computepb.SetDeletionProtectionInstanceRequest{Project: c.p, Zone: zone, Resource: vm, DeletionProtection: proto.Bool(false)})
		if op, err := vms.Delete(ctx, &computepb.DeleteInstanceRequest{Project: c.p, Zone: zone, Instance: vm}); err == nil {
			_ = op.Wait(ctx)
		}
	})
	vmRel := "projects/" + c.p + "/zones/" + zone + "/instances/" + vm

	// Instance templates.
	tpl := c.n("tpl")
	c.ok("instanceTemplates.insert")(tpls.Insert(c.ctx, &computepb.InsertInstanceTemplateRequest{Project: c.p, InstanceTemplateResource: &computepb.InstanceTemplate{
		Name: proto.String(tpl), Properties: &computepb.InstanceProperties{MachineType: proto.String("e2-small"),
			Labels: map[string]string{"app": "web"},
			Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
				InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
			NetworkInterfaces: []*computepb.NetworkInterface{{Network: proto.String("global/networks/default")}}}}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return tpls.Delete(ctx, &computepb.DeleteInstanceTemplateRequest{Project: c.p, InstanceTemplate: tpl})
	})
	if _, err := tpls.Insert(c.ctx, &computepb.InsertInstanceTemplateRequest{Project: c.p, InstanceTemplateResource: &computepb.InstanceTemplate{
		Name: proto.String(tpl), Properties: &computepb.InstanceProperties{MachineType: proto.String("e2-small")}}}); c.code(err) != http.StatusConflict {
		t.Errorf("a second template of the name: %v; want 409", err)
	}
	gt, err := tpls.Get(c.ctx, &computepb.GetInstanceTemplateRequest{Project: c.p, InstanceTemplate: tpl})
	if err != nil || gt.GetProperties().GetMachineType() != "e2-small" || gt.GetProperties().GetLabels()["app"] != "web" || len(gt.GetProperties().GetDisks()) != 1 {
		t.Fatalf("instanceTemplates.get: %v %v", gt, err)
	}
	if l := names(collect[*computepb.InstanceTemplate](t, "instanceTemplates.list", tpls.List(c.ctx, &computepb.ListInstanceTemplatesRequest{Project: c.p}))); !l[tpl] {
		t.Errorf("instanceTemplates.list = %v", l)
	}
	tscopes := map[string]map[string]bool{}
	for _, pr := range collect[computeapi.InstanceTemplatesScopedListPair](t, "instanceTemplates.aggregatedList",
		tpls.AggregatedList(c.ctx, &computepb.AggregatedListInstanceTemplatesRequest{Project: c.p})) {
		tscopes[pr.Key] = names(pr.Value.GetInstanceTemplates())
	}
	if !tscopes["global"][tpl] {
		t.Errorf("instanceTemplates.aggregatedList = %v", tscopes)
	}
	tpl2 := c.n("tpl2")
	c.ok("instanceTemplates.insert (to delete)")(tpls.Insert(c.ctx, &computepb.InsertInstanceTemplateRequest{Project: c.p, InstanceTemplateResource: &computepb.InstanceTemplate{
		Name: proto.String(tpl2), SourceInstance: proto.String(vmRel)}}))
	c.ok("instanceTemplates.delete")(tpls.Delete(c.ctx, &computepb.DeleteInstanceTemplateRequest{Project: c.p, InstanceTemplate: tpl2}))
	if _, err := tpls.Get(c.ctx, &computepb.GetInstanceTemplateRequest{Project: c.p, InstanceTemplate: tpl2}); c.code(err) != http.StatusNotFound {
		t.Errorf("a deleted template: %v; want 404", err)
	}

	// A blank disk, its snapshot and image.
	disk := c.n("disk")
	c.ok("disks.insert")(disks.Insert(c.ctx, &computepb.InsertDiskRequest{Project: c.p, Zone: zone, DiskResource: &computepb.Disk{
		Name: proto.String(disk), SizeGb: proto.Int64(10), Type: proto.String("zones/" + zone + "/diskTypes/pd-balanced")}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return disks.Delete(ctx, &computepb.DeleteDiskRequest{Project: c.p, Zone: zone, Disk: disk})
	})
	d, err := disks.Get(c.ctx, &computepb.GetDiskRequest{Project: c.p, Zone: zone, Disk: disk})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := disks.SetLabels(c.ctx, &computepb.SetLabelsDiskRequest{Project: c.p, Zone: zone, Resource: disk,
		ZoneSetLabelsRequestResource: &computepb.ZoneSetLabelsRequest{Labels: map[string]string{"env": "dev"}, LabelFingerprint: proto.String("c3RhbGU=")}}); c.code(err) != http.StatusPreconditionFailed {
		t.Errorf("disks.setLabels with a stale fingerprint: %v; want 412", err)
	}
	c.ok("disks.setLabels")(disks.SetLabels(c.ctx, &computepb.SetLabelsDiskRequest{Project: c.p, Zone: zone, Resource: disk,
		ZoneSetLabelsRequestResource: &computepb.ZoneSetLabelsRequest{Labels: map[string]string{"env": "dev"}, LabelFingerprint: d.LabelFingerprint}}))
	if d2, err := disks.Get(c.ctx, &computepb.GetDiskRequest{Project: c.p, Zone: zone, Disk: disk}); err != nil || d2.GetLabels()["env"] != "dev" {
		t.Errorf("after disks.setLabels: %v %v", d2, err)
	}
	dscopes := map[string]map[string]bool{}
	for _, pr := range collect[computeapi.DisksScopedListPair](t, "disks.aggregatedList", disks.AggregatedList(c.ctx, &computepb.AggregatedListDisksRequest{Project: c.p})) {
		dscopes[pr.Key] = names(pr.Value.GetDisks())
	}
	if !dscopes["zones/"+zone][disk] {
		t.Errorf("disks.aggregatedList = %v", sortedKeys4(dscopes))
	}
	tp, err := disks.TestIamPermissions(c.ctx, &computepb.TestIamPermissionsDiskRequest{Project: c.p, Zone: zone, Resource: disk,
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.disks.use", "compute.disks.get"}}})
	testIam(t, "disks", tp, err, "compute.disks.use", "compute.disks.get")
	snap := c.n("snap")
	c.ok("snapshots.insert")(snaps.Insert(c.ctx, &computepb.InsertSnapshotRequest{Project: c.p, SnapshotResource: &computepb.Snapshot{
		Name: proto.String(snap), SourceDisk: proto.String("projects/" + c.p + "/zones/" + zone + "/disks/" + disk)}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return snaps.Delete(ctx, &computepb.DeleteSnapshotRequest{Project: c.p, Snapshot: snap})
	})
	if s, err := snaps.Get(c.ctx, &computepb.GetSnapshotRequest{Project: c.p, Snapshot: snap}); err != nil || s.GetDiskSizeGb() != 10 ||
		!strings.HasSuffix(s.GetSourceDisk(), "/disks/"+disk) || s.GetStatus() != "READY" {
		t.Errorf("the inserted snapshot: %v %v", s, err)
	}
	if _, err := snaps.Insert(c.ctx, &computepb.InsertSnapshotRequest{Project: c.p, SnapshotResource: &computepb.Snapshot{
		Name: proto.String(snap + "-x"), SourceDisk: proto.String("projects/" + c.p + "/zones/" + zone + "/disks/" + c.n("none"))}}); c.code(err) != http.StatusNotFound {
		t.Errorf("a snapshot of a missing disk: %v; want 404", err)
	}
	tp, err = snaps.TestIamPermissions(c.ctx, &computepb.TestIamPermissionsSnapshotRequest{Project: c.p, Resource: snap,
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.snapshots.useReadOnly"}}})
	testIam(t, "snapshots", tp, err, "compute.snapshots.useReadOnly")

	fam := c.n("fam")
	img1, img2 := c.n("img1"), c.n("img2")
	for _, im := range []string{img1, img2} {
		c.ok("images.insert " + im)(imgs.Insert(c.ctx, &computepb.InsertImageRequest{Project: c.p, ImageResource: &computepb.Image{
			Name: proto.String(im), Family: proto.String(fam), SourceSnapshot: proto.String("global/snapshots/" + snap)}}))
		later(t, func(ctx context.Context) (*computeapi.Operation, error) {
			return imgs.Delete(ctx, &computepb.DeleteImageRequest{Project: c.p, Image: im})
		})
	}
	if f, err := imgs.GetFromFamily(c.ctx, &computepb.GetFromFamilyImageRequest{Project: c.p, Family: fam}); err != nil || f.GetName() != img2 {
		t.Fatalf("getFromFamily before deprecation: %v %v", f, err)
	}
	c.ok("images.deprecate")(imgs.Deprecate(c.ctx, &computepb.DeprecateImageRequest{Project: c.p, Image: img2,
		DeprecationStatusResource: &computepb.DeprecationStatus{State: proto.String("DEPRECATED"), Replacement: proto.String("global/images/" + img1)}}))
	if g, err := imgs.Get(c.ctx, &computepb.GetImageRequest{Project: c.p, Image: img2}); err != nil || g.GetDeprecated().GetState() != "DEPRECATED" ||
		!strings.HasSuffix(g.GetDeprecated().GetReplacement(), "/images/"+img1) {
		t.Errorf("after images.deprecate: %v %v", g, err)
	}
	if f, err := imgs.GetFromFamily(c.ctx, &computepb.GetFromFamilyImageRequest{Project: c.p, Family: fam}); err != nil || f.GetName() != img1 {
		t.Errorf("getFromFamily skips the deprecated image: %v %v", f, err)
	}
	if _, err := imgs.Deprecate(c.ctx, &computepb.DeprecateImageRequest{Project: c.p, Image: img2,
		DeprecationStatusResource: &computepb.DeprecationStatus{State: proto.String("RETIRED")}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("an unknown deprecation state: %v; want 400", err)
	}
	if _, err := imgs.Deprecate(c.ctx, &computepb.DeprecateImageRequest{Project: c.p, Image: c.n("none"),
		DeprecationStatusResource: &computepb.DeprecationStatus{State: proto.String("DEPRECATED")}}); c.code(err) != http.StatusNotFound {
		t.Errorf("deprecating a missing image: %v; want 404", err)
	}
	c.ok("images.deprecate (ACTIVE)")(imgs.Deprecate(c.ctx, &computepb.DeprecateImageRequest{Project: c.p, Image: img2,
		DeprecationStatusResource: &computepb.DeprecationStatus{State: proto.String("ACTIVE")}}))
	if g, err := imgs.Get(c.ctx, &computepb.GetImageRequest{Project: c.p, Image: img2}); err != nil || g.Deprecated != nil {
		t.Errorf("after deprecate ACTIVE: %v %v", g, err)
	}
	if l := collect[*computepb.MachineImage](t, "machineImages.list", mis.List(c.ctx, &computepb.ListMachineImagesRequest{Project: c.p,
		Filter: proto.String("name = " + c.n("none"))})); len(l) != 0 {
		t.Errorf("machineImages.list filtered to no name = %v", names(l))
	}

	// Deletion protection.
	c.vmRunning(vms, zone, vm)
	c.ok("instances.setDeletionProtection")(vms.SetDeletionProtection(c.ctx, &computepb.SetDeletionProtectionInstanceRequest{Project: c.p, Zone: zone,
		Resource: vm, DeletionProtection: proto.Bool(true)}))
	if i, err := vms.Get(c.ctx, &computepb.GetInstanceRequest{Project: c.p, Zone: zone, Instance: vm}); err != nil || !i.GetDeletionProtection() {
		t.Errorf("after setDeletionProtection: %v %v", i.GetDeletionProtection(), err)
	}
	if _, err := vms.Delete(c.ctx, &computepb.DeleteInstanceRequest{Project: c.p, Zone: zone, Instance: vm}); c.code(err) != http.StatusBadRequest {
		t.Errorf("deleting a protected VM: %v; want 400", err)
	}
	c.ok("instances.setDeletionProtection (off)")(vms.SetDeletionProtection(c.ctx, &computepb.SetDeletionProtectionInstanceRequest{Project: c.p, Zone: zone,
		Resource: vm, DeletionProtection: proto.Bool(false)}))
	if i, err := vms.Get(c.ctx, &computepb.GetInstanceRequest{Project: c.p, Zone: zone, Instance: vm}); err != nil || i.GetDeletionProtection() {
		t.Errorf("after lifting deletion protection: %v %v", i.GetDeletionProtection(), err)
	}
	tp, err = vms.TestIamPermissions(c.ctx, &computepb.TestIamPermissionsInstanceRequest{Project: c.p, Zone: zone, Resource: vm,
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.instances.setMetadata"}}})
	testIam(t, "instances", tp, err, "compute.instances.setMetadata")

	// Network edge and backend security policies for the targets.
	rnet, rarmor := c.n("rnet"), c.n("rarmor")
	for _, p := range []struct{ name, typ string }{{rnet, "CLOUD_ARMOR_NETWORK"}, {rarmor, "CLOUD_ARMOR"}} {
		c.ok("regionSecurityPolicies.insert " + p.name)(rsps.Insert(c.ctx, &computepb.InsertRegionSecurityPolicyRequest{Project: c.p, Region: region,
			SecurityPolicyResource: &computepb.SecurityPolicy{Name: proto.String(p.name), Type: proto.String(p.typ)}}))
		later(t, func(ctx context.Context) (*computeapi.Operation, error) {
			return rsps.Delete(ctx, &computepb.DeleteRegionSecurityPolicyRequest{Project: c.p, Region: region, SecurityPolicy: p.name})
		})
	}
	polRel := func(n string) string { return "projects/" + c.p + "/regions/" + region + "/securityPolicies/" + n }

	// A target instance.
	ti := c.n("ti")
	c.ok("targetInstances.insert")(tis.Insert(c.ctx, &computepb.InsertTargetInstanceRequest{Project: c.p, Zone: zone, TargetInstanceResource: &computepb.TargetInstance{
		Name: proto.String(ti), Instance: proto.String(vmRel)}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return tis.Delete(ctx, &computepb.DeleteTargetInstanceRequest{Project: c.p, Zone: zone, TargetInstance: ti})
	})
	if l := names(collect[*computepb.TargetInstance](t, "targetInstances.list", tis.List(c.ctx, &computepb.ListTargetInstancesRequest{Project: c.p, Zone: zone}))); !l[ti] {
		t.Errorf("targetInstances.list = %v", l)
	}
	tiScopes := map[string]map[string]bool{}
	for _, pr := range collect[computeapi.TargetInstancesScopedListPair](t, "targetInstances.aggregatedList",
		tis.AggregatedList(c.ctx, &computepb.AggregatedListTargetInstancesRequest{Project: c.p})) {
		tiScopes[pr.Key] = names(pr.Value.GetTargetInstances())
	}
	if !tiScopes["zones/"+zone][ti] {
		t.Errorf("targetInstances.aggregatedList = %v", tiScopes)
	}
	c.ok("targetInstances.setSecurityPolicy")(tis.SetSecurityPolicy(c.ctx, &computepb.SetSecurityPolicyTargetInstanceRequest{Project: c.p, Zone: zone, TargetInstance: ti,
		SecurityPolicyReferenceResource: &computepb.SecurityPolicyReference{SecurityPolicy: proto.String(polRel(rnet))}}))
	if g, err := tis.Get(c.ctx, &computepb.GetTargetInstanceRequest{Project: c.p, Zone: zone, TargetInstance: ti}); err != nil || !strings.HasSuffix(g.GetSecurityPolicy(), "/securityPolicies/"+rnet) {
		t.Errorf("after targetInstances.setSecurityPolicy: %v %v", g, err)
	}
	if _, err := tis.SetSecurityPolicy(c.ctx, &computepb.SetSecurityPolicyTargetInstanceRequest{Project: c.p, Zone: zone, TargetInstance: ti,
		SecurityPolicyReferenceResource: &computepb.SecurityPolicyReference{SecurityPolicy: proto.String(polRel(rarmor))}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a target instance's CLOUD_ARMOR policy: %v; want 400", err)
	}
	tp, err = tis.TestIamPermissions(c.ctx, &computepb.TestIamPermissionsTargetInstanceRequest{Project: c.p, Zone: zone, Resource: ti,
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.targetInstances.use"}}})
	testIam(t, "targetInstances", tp, err, "compute.targetInstances.use")

	// Target pools.
	pool, backup := c.n("pool"), c.n("backup")
	for _, p := range []string{backup, pool} {
		c.ok("targetPools.insert " + p)(tps.Insert(c.ctx, &computepb.InsertTargetPoolRequest{Project: c.p, Region: region, TargetPoolResource: &computepb.TargetPool{
			Name: proto.String(p)}}))
		later(t, func(ctx context.Context) (*computeapi.Operation, error) {
			return tps.Delete(ctx, &computepb.DeleteTargetPoolRequest{Project: c.p, Region: region, TargetPool: p})
		})
	}
	if l := names(collect[*computepb.TargetPool](t, "targetPools.list", tps.List(c.ctx, &computepb.ListTargetPoolsRequest{Project: c.p, Region: region}))); !l[pool] || !l[backup] {
		t.Errorf("targetPools.list = %v", l)
	}
	c.ok("targetPools.addInstance")(tps.AddInstance(c.ctx, &computepb.AddInstanceTargetPoolRequest{Project: c.p, Region: region, TargetPool: pool,
		TargetPoolsAddInstanceRequestResource: &computepb.TargetPoolsAddInstanceRequest{Instances: []*computepb.InstanceReference{{Instance: proto.String(vmRel)}}}}))
	if _, err := tps.AddInstance(c.ctx, &computepb.AddInstanceTargetPoolRequest{Project: c.p, Region: "us-east1", TargetPool: pool,
		TargetPoolsAddInstanceRequestResource: &computepb.TargetPoolsAddInstanceRequest{Instances: []*computepb.InstanceReference{{Instance: proto.String(vmRel)}}}}); c.code(err) != http.StatusNotFound {
		t.Errorf("the pool in another region: %v; want 404", err)
	}
	if _, err := tps.AddInstance(c.ctx, &computepb.AddInstanceTargetPoolRequest{Project: c.p, Region: region, TargetPool: pool,
		TargetPoolsAddInstanceRequestResource: &computepb.TargetPoolsAddInstanceRequest{Instances: []*computepb.InstanceReference{{
			Instance: proto.String("projects/" + c.p + "/zones/us-east1-b/instances/" + vm)}}}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a VM of another region: %v; want 400", err)
	}
	hs, err := tps.GetHealth(c.ctx, &computepb.GetHealthTargetPoolRequest{Project: c.p, Region: region, TargetPool: pool,
		InstanceReferenceResource: &computepb.InstanceReference{Instance: proto.String(vmRel)}})
	if err != nil || len(hs.GetHealthStatus()) != 1 || hs.GetHealthStatus()[0].GetHealthState() != "HEALTHY" || !strings.HasSuffix(hs.GetHealthStatus()[0].GetInstance(), "/instances/"+vm) {
		t.Errorf("targetPools.getHealth: %v %v", hs, err)
	}
	if _, err := tps.GetHealth(c.ctx, &computepb.GetHealthTargetPoolRequest{Project: c.p, Region: region, TargetPool: backup,
		InstanceReferenceResource: &computepb.InstanceReference{Instance: proto.String(vmRel)}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("getHealth of a VM not in the pool: %v; want 400", err)
	}
	c.ok("targetPools.setBackup")(tps.SetBackup(c.ctx, &computepb.SetBackupTargetPoolRequest{Project: c.p, Region: region, TargetPool: pool,
		FailoverRatio: proto.Float32(0.5), TargetReferenceResource: &computepb.TargetReference{Target: proto.String("regions/" + region + "/targetPools/" + backup)}}))
	if _, err := tps.SetBackup(c.ctx, &computepb.SetBackupTargetPoolRequest{Project: c.p, Region: region, TargetPool: pool,
		FailoverRatio: proto.Float32(1.5), TargetReferenceResource: &computepb.TargetReference{Target: proto.String("regions/" + region + "/targetPools/" + backup)}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a failover ratio of 1.5: %v; want 400", err)
	}
	if _, err := tps.SetBackup(c.ctx, &computepb.SetBackupTargetPoolRequest{Project: c.p, Region: region, TargetPool: pool,
		TargetReferenceResource: &computepb.TargetReference{Target: proto.String("regions/" + region + "/targetPools/" + pool)}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a pool as its own backup: %v; want 400", err)
	}
	c.ok("targetPools.setSecurityPolicy")(tps.SetSecurityPolicy(c.ctx, &computepb.SetSecurityPolicyTargetPoolRequest{Project: c.p, Region: region, TargetPool: pool,
		SecurityPolicyReferenceResource: &computepb.SecurityPolicyReference{SecurityPolicy: proto.String(polRel(rnet))}}))
	if _, err := tps.SetSecurityPolicy(c.ctx, &computepb.SetSecurityPolicyTargetPoolRequest{Project: c.p, Region: region, TargetPool: pool,
		SecurityPolicyReferenceResource: &computepb.SecurityPolicyReference{SecurityPolicy: proto.String(polRel(rarmor))}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a target pool's CLOUD_ARMOR policy: %v; want 400", err)
	}
	g, err := tps.Get(c.ctx, &computepb.GetTargetPoolRequest{Project: c.p, Region: region, TargetPool: pool})
	if err != nil || len(g.GetInstances()) != 1 || !strings.HasSuffix(g.GetBackupPool(), "/targetPools/"+backup) || g.GetFailoverRatio() != 0.5 ||
		!strings.HasSuffix(g.GetSecurityPolicy(), "/securityPolicies/"+rnet) {
		t.Errorf("the pool after its setters: %v %v", g, err)
	}
	pscopes := map[string]map[string]bool{}
	for _, pr := range collect[computeapi.TargetPoolsScopedListPair](t, "targetPools.aggregatedList",
		tps.AggregatedList(c.ctx, &computepb.AggregatedListTargetPoolsRequest{Project: c.p})) {
		pscopes[pr.Key] = names(pr.Value.GetTargetPools())
	}
	if !pscopes["regions/"+region][pool] {
		t.Errorf("targetPools.aggregatedList = %v", pscopes)
	}
	tp, err = tps.TestIamPermissions(c.ctx, &computepb.TestIamPermissionsTargetPoolRequest{Project: c.p, Region: region, Resource: pool,
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.targetPools.use"}}})
	testIam(t, "targetPools", tp, err, "compute.targetPools.use")
	c.ok("targetPools.removeInstance")(tps.RemoveInstance(c.ctx, &computepb.RemoveInstanceTargetPoolRequest{Project: c.p, Region: region, TargetPool: pool,
		TargetPoolsRemoveInstanceRequestResource: &computepb.TargetPoolsRemoveInstanceRequest{Instances: []*computepb.InstanceReference{{Instance: proto.String(vmRel)}}}}))
	if g, err := tps.Get(c.ctx, &computepb.GetTargetPoolRequest{Project: c.p, Region: region, TargetPool: pool}); err != nil || len(g.GetInstances()) != 0 {
		t.Errorf("after removeInstance: %v %v", g, err)
	}
	// Detach the backup so the pools delete in any order.
	c.ok("targetPools.setBackup (cleared)")(tps.SetBackup(c.ctx, &computepb.SetBackupTargetPoolRequest{Project: c.p, Region: region, TargetPool: pool,
		TargetReferenceResource: &computepb.TargetReference{}}))

	// An unmanaged instance group.
	ig := c.n("ig")
	c.ok("instanceGroups.insert")(igs.Insert(c.ctx, &computepb.InsertInstanceGroupRequest{Project: c.p, Zone: zone, InstanceGroupResource: &computepb.InstanceGroup{
		Name: proto.String(ig), Network: proto.String("global/networks/default")}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return igs.Delete(ctx, &computepb.DeleteInstanceGroupRequest{Project: c.p, Zone: zone, InstanceGroup: ig})
	})
	c.ok("instanceGroups.addInstances")(igs.AddInstances(c.ctx, &computepb.AddInstancesInstanceGroupRequest{Project: c.p, Zone: zone, InstanceGroup: ig,
		InstanceGroupsAddInstancesRequestResource: &computepb.InstanceGroupsAddInstancesRequest{Instances: []*computepb.InstanceReference{{Instance: proto.String(vmRel)}}}}))
	igScopes := map[string]map[string]int32{}
	for _, pr := range collect[computeapi.InstanceGroupsScopedListPair](t, "instanceGroups.aggregatedList",
		igs.AggregatedList(c.ctx, &computepb.AggregatedListInstanceGroupsRequest{Project: c.p})) {
		igScopes[pr.Key] = map[string]int32{}
		for _, g := range pr.Value.GetInstanceGroups() {
			igScopes[pr.Key][g.GetName()] = g.GetSize()
		}
	}
	if n, ok := igScopes["zones/"+zone][ig]; !ok || n != 1 {
		t.Errorf("instanceGroups.aggregatedList = %v; want %s of size 1 under zones/%s", igScopes["zones/"+zone], ig, zone)
	}
	c.ok("instanceGroups.removeInstances")(igs.RemoveInstances(c.ctx, &computepb.RemoveInstancesInstanceGroupRequest{Project: c.p, Zone: zone, InstanceGroup: ig,
		InstanceGroupsRemoveInstancesRequestResource: &computepb.InstanceGroupsRemoveInstancesRequest{Instances: []*computepb.InstanceReference{{Instance: proto.String(vmRel)}}}}))
	if g, err := igs.Get(c.ctx, &computepb.GetInstanceGroupRequest{Project: c.p, Zone: zone, InstanceGroup: ig}); err != nil || g.GetSize() != 0 {
		t.Errorf("after removeInstances: %v %v", g, err)
	}
	if _, err := igs.RemoveInstances(c.ctx, &computepb.RemoveInstancesInstanceGroupRequest{Project: c.p, Zone: zone, InstanceGroup: c.n("none"),
		InstanceGroupsRemoveInstancesRequestResource: &computepb.InstanceGroupsRemoveInstancesRequest{Instances: []*computepb.InstanceReference{{Instance: proto.String(vmRel)}}}}); c.code(err) != http.StatusNotFound {
		t.Errorf("removeInstances of a missing group: %v; want 404", err)
	}
}

// covers: compute.instanceGroupManagers.list, compute.instanceGroupManagers.aggregatedList, compute.instanceGroupManagers.suspendInstances, compute.instanceGroupManagers.resumeInstances, compute.autoscalers.aggregatedList, compute.regionInstanceGroupManagers.applyUpdatesToInstances
//
// TestComputeManagedGroupsSurface2623 (#2623): managed instance groups as
// the instanceGroupManagers, regionInstanceGroupManagers and autoscalers v1
// references and compute/docs/instance-groups/suspending-and-resuming
// describe them. A zonal group of one VM is listed and aggregated with a
// regional one; its VM is suspended (SUSPENDED, the group's
// targetSuspendedSize 1) and resumed (RUNNING again); a VM that is not the
// group's is 400. An autoscaler of the zonal group is aggregated under its
// zone. The regional group moves to a second template whose metadata
// differs and applyUpdatesToInstances brings its VM to it in place
// (REFRESH, the VM kept); a minimal action more disruptive than the most
// disruptive allowed one is 400.
func TestComputeManagedGroupsSurface2623(t *testing.T) {
	h := New(t)
	c := newCS4(t, h, 14*time.Minute)
	const region, zone = "us-central1", "us-central1-a"
	tpls, err := computeapi.NewInstanceTemplatesRESTClient(c.ctx, c.opts...)
	if err != nil {
		t.Fatal(err)
	}
	igms, _ := computeapi.NewInstanceGroupManagersRESTClient(c.ctx, c.opts...)
	rigms, _ := computeapi.NewRegionInstanceGroupManagersRESTClient(c.ctx, c.opts...)
	ass, _ := computeapi.NewAutoscalersRESTClient(c.ctx, c.opts...)
	vms, _ := computeapi.NewInstancesRESTClient(c.ctx, c.opts...)
	for _, cl := range []interface{ Close() error }{tpls, igms, rigms, ass, vms} {
		t.Cleanup(func() { _ = cl.Close() })
	}
	tpl, tpl2 := c.n("tpl"), c.n("tpl2")
	groupTemplate(t, c.ctx, tpls, c.p, tpl, "")
	groupTemplate(t, c.ctx, tpls, c.p, tpl2, "#!/bin/sh\ntrue\n")
	zg, rg := c.n("zg"), c.n("rg")
	c.ok("instanceGroupManagers.insert")(igms.Insert(c.ctx, &computepb.InsertInstanceGroupManagerRequest{Project: c.p, Zone: zone,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String(zg), BaseInstanceName: proto.String(zg),
			InstanceTemplate: proto.String("global/instanceTemplates/" + tpl), TargetSize: proto.Int32(1)}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return igms.Delete(ctx, &computepb.DeleteInstanceGroupManagerRequest{Project: c.p, Zone: zone, InstanceGroupManager: zg})
	})
	c.ok("regionInstanceGroupManagers.insert")(rigms.Insert(c.ctx, &computepb.InsertRegionInstanceGroupManagerRequest{Project: c.p, Region: region,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{Name: proto.String(rg), BaseInstanceName: proto.String(rg),
			InstanceTemplate: proto.String("global/instanceTemplates/" + tpl), TargetSize: proto.Int32(1)}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return rigms.Delete(ctx, &computepb.DeleteRegionInstanceGroupManagerRequest{Project: c.p, Region: region, InstanceGroupManager: rg})
	})

	if l := names(collect[*computepb.InstanceGroupManager](t, "instanceGroupManagers.list", igms.List(c.ctx, &computepb.ListInstanceGroupManagersRequest{Project: c.p, Zone: zone}))); !l[zg] || l[rg] {
		t.Errorf("instanceGroupManagers.list = %v", l)
	}
	scopes := map[string]map[string]bool{}
	for _, pr := range collect[computeapi.InstanceGroupManagersScopedListPair](t, "instanceGroupManagers.aggregatedList",
		igms.AggregatedList(c.ctx, &computepb.AggregatedListInstanceGroupManagersRequest{Project: c.p})) {
		scopes[pr.Key] = names(pr.Value.GetInstanceGroupManagers())
	}
	if !scopes["zones/"+zone][zg] || !scopes["regions/"+region][rg] {
		t.Errorf("instanceGroupManagers.aggregatedList = %v", scopes)
	}
	as := c.n("as")
	c.ok("autoscalers.insert")(ass.Insert(c.ctx, &computepb.InsertAutoscalerRequest{Project: c.p, Zone: zone, AutoscalerResource: &computepb.Autoscaler{
		Name: proto.String(as), Target: proto.String("zones/" + zone + "/instanceGroupManagers/" + zg),
		AutoscalingPolicy: &computepb.AutoscalingPolicy{MinNumReplicas: proto.Int32(1), MaxNumReplicas: proto.Int32(1), Mode: proto.String("OFF")}}}))
	later(t, func(ctx context.Context) (*computeapi.Operation, error) {
		return ass.Delete(ctx, &computepb.DeleteAutoscalerRequest{Project: c.p, Zone: zone, Autoscaler: as})
	})
	ascopes := map[string]map[string]bool{}
	for _, pr := range collect[computeapi.AutoscalersScopedListPair](t, "autoscalers.aggregatedList",
		ass.AggregatedList(c.ctx, &computepb.AggregatedListAutoscalersRequest{Project: c.p})) {
		ascopes[pr.Key] = names(pr.Value.GetAutoscalers())
	}
	if !ascopes["zones/"+zone][as] {
		t.Errorf("autoscalers.aggregatedList = %v", ascopes)
	}

	member := func(list func() []*computepb.ManagedInstance) *computepb.ManagedInstance {
		var mi *computepb.ManagedInstance
		waitFor(t, "a running managed VM", 6*time.Minute, func() bool {
			l := list()
			if len(l) == 1 && l[0].GetInstanceStatus() == "RUNNING" {
				mi = l[0]
				return true
			}
			return false
		})
		return mi
	}
	zlist := func() []*computepb.ManagedInstance {
		l, _ := collectQuiet[*computepb.ManagedInstance](igms.ListManagedInstances(c.ctx, &computepb.ListManagedInstancesInstanceGroupManagersRequest{Project: c.p, Zone: zone, InstanceGroupManager: zg}))
		return l
	}
	rlist := func() []*computepb.ManagedInstance {
		l, _ := collectQuiet[*computepb.ManagedInstance](rigms.ListManagedInstances(c.ctx, &computepb.ListManagedInstancesRegionInstanceGroupManagersRequest{Project: c.p, Region: region, InstanceGroupManager: rg}))
		return l
	}
	zm, rm := member(zlist), member(rlist)
	zvm := zm.GetInstance()

	// suspend and resume.
	if _, err := igms.SuspendInstances(c.ctx, &computepb.SuspendInstancesInstanceGroupManagerRequest{Project: c.p, Zone: zone, InstanceGroupManager: zg,
		InstanceGroupManagersSuspendInstancesRequestResource: &computepb.InstanceGroupManagersSuspendInstancesRequest{Instances: []string{rm.GetInstance()}}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("suspending a VM not of the group: %v; want 400", err)
	}
	c.ok("instanceGroupManagers.suspendInstances")(igms.SuspendInstances(c.ctx, &computepb.SuspendInstancesInstanceGroupManagerRequest{Project: c.p, Zone: zone, InstanceGroupManager: zg,
		InstanceGroupManagersSuspendInstancesRequestResource: &computepb.InstanceGroupManagersSuspendInstancesRequest{Instances: []string{zvm}}}))
	vmName := zvm[strings.LastIndex(zvm, "/")+1:]
	waitFor(t, vmName+" SUSPENDED", 3*time.Minute, func() bool {
		i, err := vms.Get(c.ctx, &computepb.GetInstanceRequest{Project: c.p, Zone: zone, Instance: vmName})
		return err == nil && i.GetStatus() == "SUSPENDED"
	})
	if m, err := igms.Get(c.ctx, &computepb.GetInstanceGroupManagerRequest{Project: c.p, Zone: zone, InstanceGroupManager: zg}); err != nil || m.GetTargetSuspendedSize() != 1 {
		t.Errorf("the group after suspendInstances: targetSuspendedSize %d, %v", m.GetTargetSuspendedSize(), err)
	}
	c.ok("instanceGroupManagers.resumeInstances")(igms.ResumeInstances(c.ctx, &computepb.ResumeInstancesInstanceGroupManagerRequest{Project: c.p, Zone: zone, InstanceGroupManager: zg,
		InstanceGroupManagersResumeInstancesRequestResource: &computepb.InstanceGroupManagersResumeInstancesRequest{Instances: []string{zvm}}}))
	waitFor(t, vmName+" RUNNING again", 3*time.Minute, func() bool {
		i, err := vms.Get(c.ctx, &computepb.GetInstanceRequest{Project: c.p, Zone: zone, Instance: vmName})
		return err == nil && i.GetStatus() == "RUNNING"
	})
	if m, err := igms.Get(c.ctx, &computepb.GetInstanceGroupManagerRequest{Project: c.p, Zone: zone, InstanceGroupManager: zg}); err != nil || m.GetTargetSuspendedSize() != 0 {
		t.Errorf("the group after resumeInstances: targetSuspendedSize %d, %v", m.GetTargetSuspendedSize(), err)
	}

	// applyUpdatesToInstances on the regional group.
	c.ok("regionInstanceGroupManagers.patch")(rigms.Patch(c.ctx, &computepb.PatchRegionInstanceGroupManagerRequest{Project: c.p, Region: region, InstanceGroupManager: rg,
		InstanceGroupManagerResource: &computepb.InstanceGroupManager{
			Versions:     []*computepb.InstanceGroupManagerVersion{{InstanceTemplate: proto.String("global/instanceTemplates/" + tpl2)}},
			UpdatePolicy: &computepb.InstanceGroupManagerUpdatePolicy{Type: proto.String("OPPORTUNISTIC")}}}))
	if _, err := rigms.ApplyUpdatesToInstances(c.ctx, &computepb.ApplyUpdatesToInstancesRegionInstanceGroupManagerRequest{Project: c.p, Region: region, InstanceGroupManager: rg,
		RegionInstanceGroupManagersApplyUpdatesRequestResource: &computepb.RegionInstanceGroupManagersApplyUpdatesRequest{AllInstances: proto.Bool(true),
			MinimalAction: proto.String("REPLACE"), MostDisruptiveAllowedAction: proto.String("REFRESH")}}); c.code(err) != http.StatusBadRequest {
		t.Errorf("a minimal action past the most disruptive allowed: %v; want 400", err)
	}
	c.ok("regionInstanceGroupManagers.applyUpdatesToInstances")(rigms.ApplyUpdatesToInstances(c.ctx, &computepb.ApplyUpdatesToInstancesRegionInstanceGroupManagerRequest{Project: c.p, Region: region, InstanceGroupManager: rg,
		RegionInstanceGroupManagersApplyUpdatesRequestResource: &computepb.RegionInstanceGroupManagersApplyUpdatesRequest{Instances: []string{rm.GetInstance()},
			MinimalAction: proto.String("NONE"), MostDisruptiveAllowedAction: proto.String("REFRESH")}}))
	waitFor(t, "the regional VM on the second template", 3*time.Minute, func() bool {
		l := rlist()
		return len(l) == 1 && strings.HasSuffix(l[0].GetVersion().GetInstanceTemplate(), "/instanceTemplates/"+tpl2) && l[0].GetInstance() == rm.GetInstance()
	})
}

// collectQuiet drains an iterator, returning its error rather than
// failing the test (for polls).
func collectQuiet[T any](it interface{ Next() (T, error) }) ([]T, error) {
	var out []T
	for {
		v, err := it.Next()
		if err != nil {
			if err == iterator.Done {
				return out, nil
			}
			return out, err
		}
		out = append(out, v)
	}
}
