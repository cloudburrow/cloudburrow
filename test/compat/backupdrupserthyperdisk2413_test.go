//go:build compat

package compat

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	backupdr "cloud.google.com/go/backupdr/apiv1"
	"cloud.google.com/go/backupdr/apiv1/backupdrpb"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// TestBackupDRDataSourceUpsert2413 (#2413), the official
// cloud.google.com/go/backupdr REST client: dataSources.patch with
// allowMissing ("Enable upsert") makes the missing data source in its
// vault, PASSIVE ("no longer protected") and naming no resource, which a
// second patch updates; without allowMissing it is NOT_FOUND, and an
// upsert into a missing vault NOT_FOUND too.
// covers: backupdr.projects.locations.backupVaults.dataSources.patch, backupdr.projects.locations.backupVaults.dataSources.get, backupdr.projects.locations.backupVaults.dataSources.list
func TestBackupDRDataSourceUpsert2413(t *testing.T) {
	h := New(t)
	bdrAddr := h.Endpoint(EnvBackupDR)
	if bdrAddr == "" {
		t.Fatal("no Backup and DR endpoint")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	bdr, err := backupdr.NewRESTClient(ctx, option.WithEndpoint("http://"+bdrAddr), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bdr.Close() })
	loc := "projects/" + h.Project() + "/locations/us-central1"
	sfx := strconv.FormatInt(time.Now().UnixNano()%1e9, 36)
	vault := loc + "/backupVaults/bup-v-" + sfx
	t.Cleanup(func() {
		c := context.Background()
		if op, err := bdr.DeleteBackupVault(c, &backupdrpb.DeleteBackupVaultRequest{Name: vault, Force: true}); err == nil {
			_ = op.Wait(c)
		}
	})
	vop, err := bdr.CreateBackupVault(ctx, &backupdrpb.CreateBackupVaultRequest{Parent: loc, BackupVaultId: "bup-v-" + sfx,
		BackupVault: &backupdrpb.BackupVault{BackupMinimumEnforcedRetentionDuration: durationpb.New(24 * time.Hour)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	ds := vault + "/dataSources/up-" + sfx
	patch := func(name string, allow bool, team string) (*backupdrpb.DataSource, error) {
		op, err := bdr.UpdateDataSource(ctx, &backupdrpb.UpdateDataSourceRequest{AllowMissing: allow,
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"labels"}},
			DataSource: &backupdrpb.DataSource{Name: name, Labels: map[string]string{"team": team}}})
		if err != nil {
			return nil, err
		}
		return op.Wait(ctx)
	}
	if _, err := patch(ds, false, "a"); status.Code(err) != codes.NotFound && httpCodeOf(err) != http.StatusNotFound {
		t.Errorf("patch of a missing data source without allowMissing: %v, want NOT_FOUND", err)
	}
	if _, err := patch(loc+"/backupVaults/nope-"+sfx+"/dataSources/up", true, "a"); status.Code(err) != codes.NotFound && httpCodeOf(err) != http.StatusNotFound {
		t.Errorf("upsert into a missing vault: %v, want NOT_FOUND", err)
	}
	got, err := patch(ds, true, "a")
	if err != nil {
		t.Fatalf("upsert: %v", err)
	}
	if got.GetName() != ds || got.GetConfigState() != backupdrpb.BackupConfigState_PASSIVE || got.GetState() != backupdrpb.DataSource_ACTIVE ||
		got.GetBackupCount() != 0 || got.GetDataSourceGcpResource() != nil || got.GetLabels()["team"] != "a" {
		t.Fatalf("the upserted data source: %v", got)
	}
	again, err := patch(ds, false, "b")
	if err != nil || again.GetLabels()["team"] != "b" || !again.GetCreateTime().AsTime().Equal(got.GetCreateTime().AsTime()) {
		t.Errorf("a second patch of the upserted data source: %v %v", again, err)
	}
	if g, err := bdr.GetDataSource(ctx, &backupdrpb.GetDataSourceRequest{Name: ds}); err != nil || g.GetLabels()["team"] != "b" {
		t.Errorf("get the upserted data source: %v %v", g, err)
	}
	it := bdr.ListDataSources(ctx, &backupdrpb.ListDataSourcesRequest{Parent: vault})
	if d, err := it.Next(); err != nil || d.GetName() != ds {
		t.Errorf("list: %v %v", d, err)
	}
}

// TestBackupDRRestoreHyperdiskPerf2424 (#2424), the official
// cloud.google.com/go/backupdr and compute/apiv1 REST clients, the
// discovery backupdr/v1 client and gcloud: a Hyperdisk Balanced High
// Availability regional disk of 50 GiB with 8,000 IOPS and 500 MiB/s, backed up
// (diskBackupProperties.provisionedIops and provisionedThroughput, which
// only the discovery client carries), and restored:
//   - as it is: the restored disk has the source's IOPS and throughput;
//   - with diskRestoreProperties.provisionedIops and provisionedThroughput:
//     the restored disk has those;
//   - beyond Google's documented limits (above 500 IOPS a GiB, below
//     3,000, throughput above IOPS/4): INVALID_ARGUMENT;
//   - through gcloud backup-dr backups restore disk --provisioned-iops
//     --provisioned-throughput.
//
// covers: backupdr.projects.locations.backupVaults.dataSources.backups.restore, backupdr.projects.locations.backupVaults.dataSources.backups.get, compute.regionDisks.insert, compute.regionDisks.get
func TestBackupDRRestoreHyperdiskPerf2424(t *testing.T) {
	h := New(t)
	bdrAddr, computeAddr := backupDRComputeFixture(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	bdr, err := backupdr.NewRESTClient(ctx, option.WithEndpoint("http://"+bdrAddr), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bdr.Close() })
	rdisks, err := computeapi.NewRegionDisksRESTClient(ctx, option.WithEndpoint("http://"+computeAddr), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rdisks.Close() })
	p := h.Project()
	const region = "us-central1"
	zones := []string{"projects/" + p + "/zones/us-central1-a", "projects/" + p + "/zones/us-central1-f"}
	loc := "projects/" + p + "/locations/" + region
	sfx := strconv.FormatInt(time.Now().UnixNano()%1e9, 36)
	src, rSame, rMore, rGcloud := "bhp-src-"+sfx, "bhp-same-"+sfx, "bhp-more-"+sfx, "bhp-g-"+sfx
	vault, plan := "bhp-v-"+sfx, "bhp-p-"+sfx
	t.Cleanup(func() {
		c, done := context.WithTimeout(context.Background(), 3*time.Minute)
		defer done()
		if op, err := bdr.DeleteBackupPlan(c, &backupdrpb.DeleteBackupPlanRequest{Name: loc + "/backupPlans/" + plan}); err == nil {
			_ = op.Wait(c)
		}
		if op, err := bdr.DeleteBackupVault(c, &backupdrpb.DeleteBackupVaultRequest{Name: loc + "/backupVaults/" + vault, Force: true}); err == nil {
			_ = op.Wait(c)
		}
		for _, d := range []string{src, rSame, rMore, rGcloud} {
			if op, err := rdisks.Delete(c, &computepb.DeleteRegionDiskRequest{Project: p, Region: region, Disk: d}); err == nil {
				_ = op.Wait(c)
			}
		}
	})
	op, err := rdisks.Insert(ctx, &computepb.InsertRegionDiskRequest{Project: p, Region: region, DiskResource: &computepb.Disk{
		Name: proto.String(src), SizeGb: proto.Int64(50), Type: proto.String("projects/" + p + "/regions/" + region + "/diskTypes/hyperdisk-balanced-high-availability"),
		ProvisionedIops: proto.Int64(8000), ProvisionedThroughput: proto.Int64(500), ReplicaZones: zones}})
	if err != nil {
		t.Fatal(err)
	}
	if err := op.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	vop, err := bdr.CreateBackupVault(ctx, &backupdrpb.CreateBackupVaultRequest{Parent: loc, BackupVaultId: vault,
		BackupVault: &backupdrpb.BackupVault{BackupMinimumEnforcedRetentionDuration: durationpb.New(24 * time.Hour)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	ws, we := idleBackupWindow()
	pop, err := bdr.CreateBackupPlan(ctx, &backupdrpb.CreateBackupPlanRequest{Parent: loc, BackupPlanId: plan, BackupPlan: &backupdrpb.BackupPlan{
		BackupVault: loc + "/backupVaults/" + vault, ResourceType: "compute.googleapis.com/RegionDisk",
		BackupRules: []*backupdrpb.BackupRule{{RuleId: "daily", BackupRetentionDays: 7, BackupScheduleOneof: &backupdrpb.BackupRule_StandardSchedule{
			StandardSchedule: &backupdrpb.StandardSchedule{RecurrenceType: backupdrpb.StandardSchedule_DAILY, TimeZone: "UTC",
				BackupWindow: &backupdrpb.BackupWindow{StartHourOfDay: int32(ws), EndHourOfDay: int32(we)}}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	_, b := bdrAssociateAndBackUp(ctx, t, bdr, loc, "bhp-a-"+sfx, loc+"/backupPlans/"+plan, "compute.googleapis.com/RegionDisk",
		"projects/"+p+"/regions/"+region+"/disks/"+src)
	dsvc := backupDRService(t, h)
	db, err := dsvc.Projects.Locations.BackupVaults.DataSources.Backups.Get(b.GetName()).Do()
	if err != nil || db.DiskBackupProperties == nil || db.DiskBackupProperties.ProvisionedIops != 8000 || db.DiskBackupProperties.ProvisionedThroughput != 500 {
		t.Fatalf("diskBackupProperties' provisioned performance: %+v %v", db.DiskBackupProperties, err)
	}
	env := &backupdrpb.RestoreBackupRequest_RegionDiskTargetEnvironment{RegionDiskTargetEnvironment: &backupdrpb.RegionDiskTargetEnvironment{
		Project: p, Region: region, ReplicaZones: zones}}
	restore := func(name string, iops, tput int64) error {
		t.Helper()
		props := &backupdrpb.DiskRestoreProperties{Name: proto.String(name)}
		if iops != 0 {
			props.ProvisionedIops = proto.Int64(iops)
		}
		if tput != 0 {
			props.ProvisionedThroughput = proto.Int64(tput)
		}
		op, err := bdr.RestoreBackup(ctx, &backupdrpb.RestoreBackupRequest{Name: b.GetName(), TargetEnvironment: env,
			InstanceProperties: &backupdrpb.RestoreBackupRequest_DiskRestoreProperties{DiskRestoreProperties: props}})
		if err != nil {
			return err
		}
		_, err = op.Wait(ctx)
		return err
	}
	perf := func(name string) (int64, int64) {
		t.Helper()
		d, err := rdisks.Get(ctx, &computepb.GetRegionDiskRequest{Project: p, Region: region, Disk: name})
		if err != nil {
			t.Fatalf("the restored disk %s: %v", name, err)
		}
		return d.GetProvisionedIops(), d.GetProvisionedThroughput()
	}
	if err := restore(rSame, 0, 0); err != nil {
		t.Fatalf("restore as it is: %v", err)
	}
	if i, tp := perf(rSame); i != 8000 || tp != 500 {
		t.Errorf("the restored disk: %d IOPS, %d MiB/s, want the source's 8000 and 500", i, tp)
	}
	if err := restore(rMore, 20000, 1000); err != nil {
		t.Fatalf("restore with provisionedIops and provisionedThroughput: %v", err)
	}
	if i, tp := perf(rMore); i != 20000 || tp != 1000 {
		t.Errorf("the restored disk: %d IOPS, %d MiB/s, want 20000 and 1000", i, tp)
	}
	for _, c := range []struct{ iops, tput int64 }{{30000, 0}, {8000, 2001}, {2000, 0}} {
		if err := restore("bhp-bad-"+sfx, c.iops, c.tput); httpCodeOf(err) != http.StatusBadRequest {
			t.Errorf("restore with %d IOPS, %d MiB/s: %v, want 400", c.iops, c.tput, err)
		}
	}
	// gcloud's backups restore disk is --async by default ("Enabled by
	// default, use --no-async to disable"), so it returns with the
	// operation running, as against Google (#2494); --no-async polls
	// operations.get until the restore is done, and the disk is READY.
	g := newGcloudSession(t, h)
	if out, err := g.run(nil, "backup-dr", "backups", "restore", "disk", b.GetName(), "--name", rGcloud,
		"--target-region", region, "--replica-zones", "us-central1-a,us-central1-f", "--target-project", p,
		"--provisioned-iops", "12000", "--provisioned-throughput", "800", "--no-async", "--quiet"); err != nil {
		t.Errorf("gcloud backup-dr backups restore disk --provisioned-iops --provisioned-throughput --no-async: %v\n%s", err, out)
	} else if d, err := rdisks.Get(ctx, &computepb.GetRegionDiskRequest{Project: p, Region: region, Disk: rGcloud}); err != nil || d.GetStatus() != "READY" {
		t.Errorf("gcloud --no-async returned before its restore ended: the disk is %s, %v\n%s", d.GetStatus(), err, out)
	} else if i, tp := perf(rGcloud); i != 12000 || tp != 800 {
		t.Errorf("gcloud's restored disk: %d IOPS, %d MiB/s, want 12000 and 800", i, tp)
	}

	// A vault force-deleted while a restore copies from its backup
	// (#2494): the restore ends promptly, done or failed, never left to a
	// 10-minute copy timeout; a failed one leaves no disk.
	rLate := "bhp-late-" + sfx
	lop, err := bdr.RestoreBackup(ctx, &backupdrpb.RestoreBackupRequest{Name: b.GetName(), TargetEnvironment: env,
		InstanceProperties: &backupdrpb.RestoreBackupRequest_DiskRestoreProperties{DiskRestoreProperties: &backupdrpb.DiskRestoreProperties{Name: proto.String(rLate)}}})
	if err != nil {
		t.Fatalf("restore %s: %v", rLate, err)
	}
	t.Cleanup(func() {
		c, done := context.WithTimeout(context.Background(), 3*time.Minute)
		defer done()
		if op, err := rdisks.Delete(c, &computepb.DeleteRegionDiskRequest{Project: p, Region: region, Disk: rLate}); err == nil {
			_ = op.Wait(c)
		}
	})
	vdop, err := bdr.DeleteBackupVault(ctx, &backupdrpb.DeleteBackupVaultRequest{Name: loc + "/backupVaults/" + vault, Force: true,
		IgnoreBackupPlanReferences: true})
	if err != nil {
		t.Fatalf("force-delete the vault during a restore: %v", err)
	}
	if err := vdop.Wait(ctx); err != nil {
		t.Fatalf("force-delete the vault during a restore: %v", err)
	}
	lctx, lcancel := context.WithTimeout(ctx, 2*time.Minute)
	defer lcancel()
	start := time.Now()
	_, lerr := lop.Wait(lctx)
	switch {
	case lctx.Err() != nil:
		t.Errorf("the restore whose vault was deleted under it is not done after %s", time.Since(start).Round(time.Second))
	case lerr == nil:
		if err := regionDiskReady(ctx, rdisks, p, region, rLate); err != nil {
			t.Errorf("the restore finished, but its disk: %v", err)
		}
	default:
		// Its source snapshot is gone: the disk's insert is notFound, as
		// one from a missing snapshot. Google's docs do not say:
		// wording UNVERIFIED, re-read 2026-12-03: https://docs.cloud.google.com/backup-disaster-recovery/docs/reference/rest/v1/projects.locations.backupVaults/delete
		t.Logf("the restore whose vault was deleted under it failed after %s: %v", time.Since(start).Round(time.Second), lerr)
		if status.Code(lerr) != codes.NotFound {
			t.Errorf("the restore whose vault was deleted under it: %v, want NOT_FOUND (its snapshot)", lerr)
		}
		if _, err := rdisks.Get(ctx, &computepb.GetRegionDiskRequest{Project: p, Region: region, Disk: rLate}); httpCodeOf(err) != http.StatusNotFound {
			t.Errorf("the failed restore's disk: %v, want 404", err)
		}
	}
}

// regionDiskReady waits for a regional disk to be READY, as a restore
// gcloud has not waited for makes it.
func regionDiskReady(ctx context.Context, rdisks *computeapi.RegionDisksClient, project, region, name string) error {
	for {
		d, err := rdisks.Get(ctx, &computepb.GetRegionDiskRequest{Project: project, Region: region, Disk: name})
		if err != nil {
			return err
		}
		if d.GetStatus() == "READY" {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%s is %s: %w", name, d.GetStatus(), ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// TestBackupDRVMRestoreHyperdiskPerf2491 (#2491), the official
// cloud.google.com/go/backupdr and compute/apiv1 REST clients and gcloud: a
// C3 VM with a Hyperdisk Balanced High Availability regional disk of 50 GiB
// with 8,000 IOPS and 500 MiB/s, backed up (compute.googleapis.com/Instance)
// and restored. computeInstanceRestoreProperties.disks[] (AttachedDisk) has
// no provisioned fields, so each restored HA disk keeps its backed-up IOPS
// and throughput:
//   - restored as it is: the default replica zones (the VM's zone and the
//     region's next);
//   - with disks[].diskSizeGb growing it to 100 GiB, initializeParams
//     .diskName and .replicaZones: the values still hold, within the
//     larger disk's range;
//   - through gcloud backup-dr backups restore compute --create-disk
//     device-name,name,replica-zones.
//
// covers: backupdr.projects.locations.backupVaults.dataSources.backups.restore, compute.instances.insert, compute.instances.get, compute.regionDisks.get
func TestBackupDRVMRestoreHyperdiskPerf2491(t *testing.T) {
	h := New(t)
	bdrAddr, computeAddr := backupDRComputeFixture(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	bdr, err := backupdr.NewRESTClient(ctx, option.WithEndpoint("http://"+bdrAddr), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bdr.Close() })
	copts := []option.ClientOption{option.WithEndpoint("http://" + computeAddr), option.WithoutAuthentication()}
	rdisks, err := computeapi.NewRegionDisksRESTClient(ctx, copts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rdisks.Close() })
	insts, err := computeapi.NewInstancesRESTClient(ctx, copts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = insts.Close() })
	p := h.Project()
	const region, zone = "us-central1", "us-central1-a"
	loc := "projects/" + p + "/locations/" + region
	sfx := strconv.FormatInt(time.Now().UnixNano()%1e9, 36)
	hd, vm, vmSame, vmBig, vmG := "bvh-hd-"+sfx, "bvh-vm-"+sfx, "bvh-same-"+sfx, "bvh-big-"+sfx, "bvh-g-"+sfx
	bigDisk, gDisk := "bvh-bigd-"+sfx, "bvh-gd-"+sfx
	vault, plan := "bvh-v-"+sfx, "bvh-p-"+sfx
	t.Cleanup(func() {
		c, done := context.WithTimeout(context.Background(), 5*time.Minute)
		defer done()
		for _, n := range []string{vm, vmSame, vmBig, vmG} {
			if op, err := insts.Delete(c, &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: n}); err == nil {
				_ = op.Wait(c)
			}
		}
		if op, err := bdr.DeleteBackupPlan(c, &backupdrpb.DeleteBackupPlanRequest{Name: loc + "/backupPlans/" + plan}); err == nil {
			_ = op.Wait(c)
		}
		if op, err := bdr.DeleteBackupVault(c, &backupdrpb.DeleteBackupVaultRequest{Name: loc + "/backupVaults/" + vault, Force: true}); err == nil {
			_ = op.Wait(c)
		}
		for _, d := range []string{hd, vmSame + "-1", bigDisk, gDisk} {
			if op, err := rdisks.Delete(c, &computepb.DeleteRegionDiskRequest{Project: p, Region: region, Disk: d}); err == nil {
				_ = op.Wait(c)
			}
		}
	})
	wait := func(op *computeapi.Operation, err error) {
		t.Helper()
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	wait(rdisks.Insert(ctx, &computepb.InsertRegionDiskRequest{Project: p, Region: region, DiskResource: &computepb.Disk{
		Name: proto.String(hd), SizeGb: proto.Int64(50), Type: proto.String("projects/" + p + "/regions/" + region + "/diskTypes/hyperdisk-balanced-high-availability"),
		ProvisionedIops: proto.Int64(8000), ProvisionedThroughput: proto.Int64(500),
		ReplicaZones: []string{"projects/" + p + "/zones/us-central1-a", "projects/" + p + "/zones/us-central1-f"}}}))
	wait(insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
		Name: proto.String(vm), MachineType: proto.String("zones/" + zone + "/machineTypes/c3-standard-4"),
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true), InitializeParams: &computepb.AttachedDiskInitializeParams{
			SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}},
			{Source: proto.String("regions/" + region + "/disks/" + hd), DeviceName: proto.String("ha")}},
		NetworkInterfaces: []*computepb.NetworkInterface{{Network: proto.String("global/networks/default")}}}}))
	vop, err := bdr.CreateBackupVault(ctx, &backupdrpb.CreateBackupVaultRequest{Parent: loc, BackupVaultId: vault,
		BackupVault: &backupdrpb.BackupVault{BackupMinimumEnforcedRetentionDuration: durationpb.New(24 * time.Hour)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	ws, we := idleBackupWindow()
	pop, err := bdr.CreateBackupPlan(ctx, &backupdrpb.CreateBackupPlanRequest{Parent: loc, BackupPlanId: plan, BackupPlan: &backupdrpb.BackupPlan{
		BackupVault: loc + "/backupVaults/" + vault, ResourceType: "compute.googleapis.com/Instance",
		BackupRules: []*backupdrpb.BackupRule{{RuleId: "daily", BackupRetentionDays: 7, BackupScheduleOneof: &backupdrpb.BackupRule_StandardSchedule{
			StandardSchedule: &backupdrpb.StandardSchedule{RecurrenceType: backupdrpb.StandardSchedule_DAILY, TimeZone: "UTC",
				BackupWindow: &backupdrpb.BackupWindow{StartHourOfDay: int32(ws), EndHourOfDay: int32(we)}}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	_, b := bdrAssociateAndBackUp(ctx, t, bdr, loc, "bvh-a-"+sfx, loc+"/backupPlans/"+plan, "compute.googleapis.com/Instance",
		"projects/"+p+"/zones/"+zone+"/instances/"+vm)
	env := &backupdrpb.RestoreBackupRequest_ComputeInstanceTargetEnvironment{ComputeInstanceTargetEnvironment: &backupdrpb.ComputeInstanceTargetEnvironment{
		Project: p, Zone: zone}}
	restore := func(props *backupdrpb.ComputeInstanceRestoreProperties) {
		t.Helper()
		op, err := bdr.RestoreBackup(ctx, &backupdrpb.RestoreBackupRequest{Name: b.GetName(), TargetEnvironment: env,
			InstanceProperties: &backupdrpb.RestoreBackupRequest_ComputeInstanceRestoreProperties{ComputeInstanceRestoreProperties: props}})
		if err == nil {
			_, err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("restore %s: %v", props.GetName(), err)
		}
	}
	check := func(what, disk string, size int64, zones ...string) {
		t.Helper()
		if err := regionDiskReady(ctx, rdisks, p, region, disk); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		d, err := rdisks.Get(ctx, &computepb.GetRegionDiskRequest{Project: p, Region: region, Disk: disk})
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		var rz []string
		for _, z := range d.GetReplicaZones() {
			rz = append(rz, z[strings.LastIndex(z, "/")+1:])
		}
		if d.GetProvisionedIops() != 8000 || d.GetProvisionedThroughput() != 500 || d.GetSizeGb() != size ||
			!strings.HasSuffix(d.GetType(), "/hyperdisk-balanced-high-availability") || strings.Join(rz, ",") != strings.Join(zones, ",") {
			t.Errorf("%s: %s, %d GiB, %d IOPS, %d MiB/s, replica zones %v; want 8000 IOPS, 500 MiB/s, %d GiB, %v",
				what, d.GetType(), d.GetSizeGb(), d.GetProvisionedIops(), d.GetProvisionedThroughput(), rz, size, zones)
		}
		users := d.GetUsers()
		if len(users) != 1 {
			t.Errorf("%s: users %v, want the restored VM", what, users)
		}
	}
	restore(&backupdrpb.ComputeInstanceRestoreProperties{Name: proto.String(vmSame)})
	check("restored as it is", vmSame+"-1", 50, "us-central1-a", "us-central1-b")
	restore(&backupdrpb.ComputeInstanceRestoreProperties{Name: proto.String(vmBig), Disks: []*backupdrpb.AttachedDisk{{
		DeviceName: proto.String("ha"), DiskSizeGb: proto.Int64(100), InitializeParams: &backupdrpb.AttachedDisk_InitializeParams{
			DiskName: proto.String(bigDisk), ReplicaZones: []string{"projects/" + p + "/zones/us-central1-a", "projects/" + p + "/zones/us-central1-c"}}}}})
	check("grown to 100 GiB, in other replica zones", bigDisk, 100, "us-central1-a", "us-central1-c")
	g := newGcloudSession(t, h)
	if out, err := g.run(nil, "backup-dr", "backups", "restore", "compute", b.GetName(), "--name", vmG,
		"--target-zone", zone, "--target-project", p, "--no-async", "--quiet",
		"--create-disk", "device-name=ha,name="+gDisk+",replica-zones=projects/"+p+"/zones/us-central1-a projects/"+p+"/zones/us-central1-f"); err != nil {
		t.Errorf("gcloud backup-dr backups restore compute --create-disk --no-async: %v\n%s", err, out)
	} else if d, err := rdisks.Get(ctx, &computepb.GetRegionDiskRequest{Project: p, Region: region, Disk: gDisk}); err != nil || d.GetStatus() != "READY" {
		// --no-async waits for the restore (#2494): its disk is made.
		t.Errorf("gcloud --no-async returned before its restore ended: the disk is %s, %v\n%s", d.GetStatus(), err, out)
	} else {
		check("gcloud's restore", gDisk, 50, "us-central1-a", "us-central1-f")
	}
}
