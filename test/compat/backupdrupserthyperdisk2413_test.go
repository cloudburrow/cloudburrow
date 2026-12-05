//go:build compat

package compat

import (
	"context"
	"net/http"
	"strconv"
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
	g := newGcloudSession(t, h)
	if out, err := g.run(nil, "backup-dr", "backups", "restore", "disk", b.GetName(), "--name", rGcloud,
		"--target-region", region, "--replica-zones", "us-central1-a,us-central1-f", "--target-project", p,
		"--provisioned-iops", "12000", "--provisioned-throughput", "800", "--quiet"); err != nil {
		t.Errorf("gcloud backup-dr backups restore disk --provisioned-iops --provisioned-throughput: %v\n%s", err, out)
	} else if i, tp := perf(rGcloud); i != 12000 || tp != 800 {
		t.Errorf("gcloud's restored disk: %d IOPS, %d MiB/s, want 12000 and 800", i, tp)
	}
}
