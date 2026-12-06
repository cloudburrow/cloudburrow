//go:build compat

package compat

import (
	"context"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	backupdr "cloud.google.com/go/backupdr/apiv1"
	"cloud.google.com/go/backupdr/apiv1/backupdrpb"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	bdrv1 "google.golang.org/api/backupdr/v1"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// TestBackupDRRestoreEncryptionKeys1524 (#1524): the encryption keys of
// restored Compute Engine disks, and clearOverridesFieldMask (501 before),
// through the official Backup and DR, Compute Engine and Cloud KMS Go
// clients and gcloud. As Google documents a restore (re-read 2026-12-02:
// cloud-console/compute/disk-restore and compute-instance-restore, the
// restore reference), "the new disk attempts to use the same encryption
// key as the source disk" by default, a restore may name another key, and
// clearOverridesFieldMask (gcloud's --clear-encryption-key) clears that
// default to Google-managed encryption. A disk with a customer-managed key
// (in a vault without one, as a disk's backups must be):
//   - restored as it is, gets the source disk's key;
//   - with clearOverridesFieldMask diskRestoreProperties.disk_encryption_key,
//     gets none; with diskRestoreProperties.diskEncryptionKey, the other key;
//   - a mask naming another field is INVALID_ARGUMENT, and one naming the
//     other kind of restore's properties too;
//   - through gcloud backup-dr backups restore disk, --clear-encryption-key
//     and --kms-key do the same.
//
// A VM with that disk attached, its backup restored with
// computeInstanceRestoreProperties.disks.*.disk_encryption_key cleared and
// the data disk's key overridden by its device name: the data disk gets
// the other key, the boot disk none.
//
// Masks go in snake_case: cloud.google.com/go/backupdr's REST client
// refuses a mixed-case FieldMask path ("irreversible value") and any path
// with "*" ("invalid path"), so the requests with a "*" path go through
// the discovery client, google.golang.org/api/backupdr/v1.
// covers: backupdr.projects.locations.backupVaults.dataSources.backups.restore, backupdr.projects.locations.operations.get, compute.disks.get, compute.disks.insert, compute.instances.insert
func TestBackupDRRestoreEncryptionKeys1524(t *testing.T) {
	h := New(t)
	// The sql shard, which serves Backup and DR, exports its Cloud KMS as
	// CMEK_KMS, so the KMS suite stays in served (CI run 47374693358: this
	// test, which read KMS alone, skipped in every shard).
	if os.Getenv(envCMEKKMS) == "" && os.Getenv(EnvKMS) == "" {
		t.Skip("needs --services kms")
	}
	bdrAddr, computeAddr := backupDRComputeFixture(t, h)
	shardEndpoint(h, envCMEKKMS, EnvKMS)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	bdr, err := backupdr.NewRESTClient(ctx, option.WithEndpoint("http://"+bdrAddr), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bdr.Close() })
	copts := []option.ClientOption{option.WithEndpoint("http://" + computeAddr), option.WithoutAuthentication()}
	insts, err := computeapi.NewInstancesRESTClient(ctx, copts...)
	if err != nil {
		t.Fatal(err)
	}
	disks, _ := computeapi.NewDisksRESTClient(ctx, copts...)
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	loc := "projects/" + p + "/locations/" + region
	sfx := strconv.FormatInt(time.Now().UnixNano()%1e9, 36)
	keysA, _ := diskKeys(t, h, "brka-"+sfx, region)
	keysB, _ := diskKeys(t, h, "brkb-"+sfx, region)
	keyA, keyB := keysA[region], keysB[region]
	src, vm := "brk-src-"+sfx, "brk-vm-"+sfx
	rDefault, rClear, rOther, gClear, gOther, vm2 := "brk-def-"+sfx, "brk-clr-"+sfx, "brk-oth-"+sfx, "brk-gclr-"+sfx, "brk-goth-"+sfx, "brk-vm2-"+sfx
	wait := func(op *computeapi.Operation, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if err := op.Wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		c := context.Background()
		for _, n := range []string{vm, vm2} {
			if op, err := insts.Delete(c, &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: n}); err == nil {
				_ = op.Wait(c)
			}
		}
		for _, d := range []string{src, rDefault, rClear, rOther, gClear, gOther, vm2 + "-1"} {
			if op, err := disks.Delete(c, &computepb.DeleteDiskRequest{Project: p, Zone: zone, Disk: d}); err == nil {
				_ = op.Wait(c)
			}
		}
	})
	wait(disks.Insert(ctx, &computepb.InsertDiskRequest{Project: p, Zone: zone, DiskResource: &computepb.Disk{
		Name: proto.String(src), SizeGb: proto.Int64(10), DiskEncryptionKey: &computepb.CustomerEncryptionKey{KmsKeyName: proto.String(keyA)}}}))

	// A vault without a key, with a plan for disks and one for VMs.
	vault, dplan, iplan := "brk-v-"+sfx, "brk-dp-"+sfx, "brk-ip-"+sfx
	t.Cleanup(func() {
		c0 := context.Background()
		for _, pl := range []string{dplan, iplan} {
			if op, err := bdr.DeleteBackupPlan(c0, &backupdrpb.DeleteBackupPlanRequest{Name: loc + "/backupPlans/" + pl}); err == nil {
				_ = op.Wait(c0)
			}
		}
		if op, err := bdr.DeleteBackupVault(c0, &backupdrpb.DeleteBackupVaultRequest{Name: loc + "/backupVaults/" + vault, Force: true}); err == nil {
			_ = op.Wait(c0)
		}
	})
	// A 0-day minimum enforced retention (Google's minimum), so the cleanup
	// can delete the vault holding the test's on-demand backup: "You cannot
	// delete a backup vault until all contained backups meet their enforced
	// retention" (#2498), and such a backup would also lien the project
	// (#2501). The test asserts nothing on the retention.
	vop, err := bdr.CreateBackupVault(ctx, &backupdrpb.CreateBackupVaultRequest{Parent: loc, BackupVaultId: vault,
		BackupVault: &backupdrpb.BackupVault{BackupMinimumEnforcedRetentionDuration: durationpb.New(0)}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	ws, we := idleBackupWindow()
	for plan, typ := range map[string]string{dplan: "compute.googleapis.com/Disk", iplan: "compute.googleapis.com/Instance"} {
		pop, err := bdr.CreateBackupPlan(ctx, &backupdrpb.CreateBackupPlanRequest{Parent: loc, BackupPlanId: plan, BackupPlan: &backupdrpb.BackupPlan{
			BackupVault: loc + "/backupVaults/" + vault, ResourceType: typ,
			BackupRules: []*backupdrpb.BackupRule{{RuleId: "daily", BackupRetentionDays: 7, BackupScheduleOneof: &backupdrpb.BackupRule_StandardSchedule{
				StandardSchedule: &backupdrpb.StandardSchedule{RecurrenceType: backupdrpb.StandardSchedule_DAILY, TimeZone: "UTC",
					BackupWindow: &backupdrpb.BackupWindow{StartHourOfDay: int32(ws), EndHourOfDay: int32(we)}}}}}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pop.Wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	_, db := bdrAssociateAndBackUp(ctx, t, bdr, loc, "brk-da-"+sfx, loc+"/backupPlans/"+dplan, "compute.googleapis.com/Disk",
		"projects/"+p+"/zones/"+zone+"/disks/"+src)

	diskEnv := &backupdrpb.RestoreBackupRequest_DiskTargetEnvironment{DiskTargetEnvironment: &backupdrpb.DiskTargetEnvironment{Project: p, Zone: zone}}
	restoreDisk := func(name string, key *backupdrpb.CustomerEncryptionKey, mask ...string) error {
		t.Helper()
		req := &backupdrpb.RestoreBackupRequest{Name: db.GetName(), TargetEnvironment: diskEnv,
			InstanceProperties: &backupdrpb.RestoreBackupRequest_DiskRestoreProperties{DiskRestoreProperties: &backupdrpb.DiskRestoreProperties{
				Name: proto.String(name), DiskEncryptionKey: key}}}
		if len(mask) > 0 {
			req.ClearOverridesFieldMask = &fieldmaskpb.FieldMask{Paths: mask}
		}
		op, err := bdr.RestoreBackup(ctx, req)
		if err != nil {
			return err
		}
		_, err = op.Wait(ctx)
		return err
	}
	keyOf := func(name string) string {
		t.Helper()
		d, err := disks.Get(ctx, &computepb.GetDiskRequest{Project: p, Zone: zone, Disk: name})
		if err != nil {
			t.Fatalf("the restored disk %s: %v", name, err)
		}
		return d.GetDiskEncryptionKey().GetKmsKeyName()
	}
	if err := restoreDisk(rDefault, nil); err != nil {
		t.Fatalf("restore the disk: %v", err)
	}
	if k := keyOf(rDefault); !strings.HasPrefix(k, keyA+"/cryptoKeyVersions/") {
		t.Errorf("the restored disk's key: %q, want the source disk's, %s", k, keyA)
	}
	if err := restoreDisk(rClear, nil, "disk_restore_properties.disk_encryption_key"); err != nil {
		t.Fatalf("restore with clearOverridesFieldMask: %v", err)
	}
	if k := keyOf(rClear); k != "" {
		t.Errorf("the restored disk's key with the key cleared: %q, want Google-managed encryption", k)
	}
	if err := restoreDisk(rOther, &backupdrpb.CustomerEncryptionKey{Key: &backupdrpb.CustomerEncryptionKey_KmsKeyName{KmsKeyName: keyB}}); err != nil {
		t.Fatalf("restore with another key: %v", err)
	}
	if k := keyOf(rOther); !strings.HasPrefix(k, keyB+"/cryptoKeyVersions/") {
		t.Errorf("the restored disk's key with diskEncryptionKey: %q, want %s", k, keyB)
	}
	if err := restoreDisk("brk-bad-"+sfx, nil, "disk_restore_properties.name"); httpCodeOf(err) != http.StatusBadRequest {
		t.Errorf("clearOverridesFieldMask diskRestoreProperties.name: %v, want 400", err)
	}
	// Google's own path for a VM's disks has a "*", which the
	// cloud.google.com/go client's FieldMask refuses to send over REST
	// ("contains invalid path"); the discovery client sends the mask as
	// Google's reference writes it.
	dsvc := backupDRService(t, h)
	_, err = dsvc.Projects.Locations.BackupVaults.DataSources.Backups.Restore(db.GetName(), &bdrv1.RestoreBackupRequest{
		DiskTargetEnvironment:   &bdrv1.DiskTargetEnvironment{Project: p, Zone: zone},
		DiskRestoreProperties:   &bdrv1.DiskRestoreProperties{Name: "brk-bad-" + sfx},
		ClearOverridesFieldMask: "computeInstanceRestoreProperties.disks.*.disk_encryption_key"}).Do()
	if httpCodeOf(err) != http.StatusBadRequest {
		t.Errorf("clearOverridesFieldMask of a VM's disks on a disk's restore: %v, want 400", err)
	}

	// gcloud's --clear-encryption-key and --kms-key.
	g := newGcloudSession(t, h)
	if out, err := g.run(nil, "backup-dr", "backups", "restore", "disk", db.GetName(), "--name", gClear,
		"--target-zone", zone, "--target-project", p, "--clear-encryption-key", "--quiet"); err != nil {
		t.Errorf("gcloud backup-dr backups restore disk --clear-encryption-key: %v\n%s", err, out)
	} else if k := keyOf(gClear); k != "" {
		t.Errorf("gcloud --clear-encryption-key: the disk's key %q, want none", k)
	}
	if out, err := g.run(nil, "backup-dr", "backups", "restore", "disk", db.GetName(), "--name", gOther,
		"--target-zone", zone, "--target-project", p, "--kms-key", keyB, "--quiet"); err != nil {
		t.Errorf("gcloud backup-dr backups restore disk --kms-key: %v\n%s", err, out)
	} else if k := keyOf(gOther); !strings.HasPrefix(k, keyB+"/cryptoKeyVersions/") {
		t.Errorf("gcloud --kms-key: the disk's key %q, want %s", k, keyB)
	}

	// A VM with the keyed disk attached: its restore clears the default
	// keys and gives the data disk the other key.
	wait(insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
		Name:        proto.String(vm),
		MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"),
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
			InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}},
			{Source: proto.String("zones/" + zone + "/disks/" + src), DeviceName: proto.String("data")}},
		NetworkInterfaces: []*computepb.NetworkInterface{{Network: proto.String("global/networks/default")}},
	}}))
	_, ib := bdrAssociateAndBackUp(ctx, t, bdr, loc, "brk-ia-"+sfx, loc+"/backupPlans/"+iplan, "compute.googleapis.com/Instance",
		"projects/"+p+"/zones/"+zone+"/instances/"+vm)
	rop, err := dsvc.Projects.Locations.BackupVaults.DataSources.Backups.Restore(ib.GetName(), &bdrv1.RestoreBackupRequest{
		ComputeInstanceTargetEnvironment: &bdrv1.ComputeInstanceTargetEnvironment{Project: p, Zone: zone},
		ComputeInstanceRestoreProperties: &bdrv1.ComputeInstanceRestoreProperties{Name: vm2,
			Disks: []*bdrv1.AttachedDisk{{DeviceName: "data", DiskEncryptionKey: &bdrv1.CustomerEncryptionKey{KmsKeyName: keyB}}}},
		ClearOverridesFieldMask: "computeInstanceRestoreProperties.disks.*.disk_encryption_key"}).Do()
	waitBackupDROp(t, dsvc, rop, err)
	got, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: zone, Instance: vm2})
	if err != nil {
		t.Fatal(err)
	}
	for _, ad := range got.GetDisks() {
		k := keyOf(ad.GetSource()[strings.LastIndex(ad.GetSource(), "/")+1:])
		switch {
		case ad.GetBoot() && k != "":
			t.Errorf("the restored boot disk's key: %q, want none", k)
		case !ad.GetBoot() && !strings.HasPrefix(k, keyB+"/cryptoKeyVersions/"):
			t.Errorf("the restored data disk's key: %q, want %s", k, keyB)
		}
	}
}
