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
	"cloud.google.com/go/kms/apiv1/kmspb"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

// TestBackupDRRestoreInstanceEncryptionKey2568 (#2568): an instance's
// instanceEncryptionKey ("Encrypts suspended data for an instance with a
// customer-managed encryption key", compute/docs/reference/rest/v1/
// instances) and Backup and DR's restore setting of the same name
// (computeInstanceRestoreProperties.instanceEncryptionKey, gcloud's
// --instance-kms-key), through the official Compute Engine, Cloud KMS and
// Backup and DR Go clients and gcloud, on a real VM:
//   - instances.insert with a Cloud KMS key: the instance answers the key
//     version that wrapped its data key; suspend and resume work, and a
//     disabled version refuses suspend;
//   - a VM's backup restored with instanceEncryptionKey: the restored VM
//     has that key; restored without, none (a backup keeps none);
//   - gcloud backup-dr backups restore compute --instance-kms-key does the
//     same.
//
// covers: backupdr.projects.locations.backupVaults.dataSources.backups.restore, compute.instances.insert, compute.instances.get, compute.instances.suspend, compute.instances.resume
func TestBackupDRRestoreInstanceEncryptionKey2568(t *testing.T) {
	h := New(t)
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
	insts, err := computeapi.NewInstancesRESTClient(ctx, option.WithEndpoint("http://"+computeAddr), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	loc := "projects/" + p + "/locations/" + region
	sfx := strconv.FormatInt(time.Now().UnixNano()%1e9, 36)
	keysA, setState := diskKeys(t, h, "bik-a-"+sfx, region)
	keysB, _ := diskKeys(t, h, "bik-b-"+sfx, region)
	keyA, keyB := keysA[region], keysB[region]
	vm, rKeyed, rPlain, rGcloud := "bik-vm-"+sfx, "bik-rk-"+sfx, "bik-rp-"+sfx, "bik-rg-"+sfx
	wait := func(op *computeapi.Operation, err error) error {
		t.Helper()
		if err != nil {
			return err
		}
		return op.Wait(ctx)
	}
	t.Cleanup(func() {
		c := context.Background()
		for _, n := range []string{vm, rKeyed, rPlain, rGcloud} {
			if op, err := insts.Delete(c, &computepb.DeleteInstanceRequest{Project: p, Zone: zone, Instance: n}); err == nil {
				_ = op.Wait(c)
			}
		}
	})
	instanceKey := func(name string) string {
		t.Helper()
		o, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: zone, Instance: name})
		if err != nil {
			t.Fatalf("instances.get %s: %v", name, err)
		}
		return o.GetInstanceEncryptionKey().GetKmsKeyName()
	}

	// Compute Engine: a VM with a Cloud KMS instanceEncryptionKey.
	if err := wait(insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
		Name:        proto.String(vm),
		MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"),
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
			InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
		NetworkInterfaces:     []*computepb.NetworkInterface{{Network: proto.String("global/networks/default")}},
		InstanceEncryptionKey: &computepb.CustomerEncryptionKey{KmsKeyName: proto.String(keyA)},
	}})); err != nil {
		t.Fatalf("instances.insert with instanceEncryptionKey: %v", err)
	}
	version := instanceKey(vm)
	if !strings.HasPrefix(version, keyA+"/cryptoKeyVersions/") {
		t.Fatalf("instanceEncryptionKey.kmsKeyName = %q, want a version of %s", version, keyA)
	}
	setState(version, kmspb.CryptoKeyVersion_DISABLED)
	err = wait(insts.Suspend(ctx, &computepb.SuspendInstanceRequest{Project: p, Zone: zone, Instance: vm}))
	if httpCodeOf(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "DISABLED") {
		t.Errorf("suspend with the key's version disabled: %v, want 400 naming the disabled version", err)
	}
	setState(version, kmspb.CryptoKeyVersion_ENABLED)
	if err := wait(insts.Suspend(ctx, &computepb.SuspendInstanceRequest{Project: p, Zone: zone, Instance: vm})); err != nil {
		t.Fatalf("suspend: %v", err)
	}
	if err := wait(insts.Resume(ctx, &computepb.ResumeInstanceRequest{Project: p, Zone: zone, Instance: vm})); err != nil {
		t.Fatalf("resume: %v", err)
	}

	// Backup and DR: the VM's backup, restored with and without a key.
	vault, plan := "bik-v-"+sfx, "bik-p-"+sfx
	t.Cleanup(func() {
		c0 := context.Background()
		if op, err := bdr.DeleteBackupPlan(c0, &backupdrpb.DeleteBackupPlanRequest{Name: loc + "/backupPlans/" + plan}); err == nil {
			_ = op.Wait(c0)
		}
		if op, err := bdr.DeleteBackupVault(c0, &backupdrpb.DeleteBackupVaultRequest{Name: loc + "/backupVaults/" + vault, Force: true}); err == nil {
			_ = op.Wait(c0)
		}
	})
	// A 0-day minimum enforced retention, so the cleanup can delete the
	// vault (#2498, #2501).
	vop, err := bdr.CreateBackupVault(ctx, &backupdrpb.CreateBackupVaultRequest{Parent: loc, BackupVaultId: vault,
		BackupVault: &backupdrpb.BackupVault{BackupMinimumEnforcedRetentionDuration: durationpb.New(0)}})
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
	_, ib := bdrAssociateAndBackUp(ctx, t, bdr, loc, "bik-a-"+sfx, loc+"/backupPlans/"+plan, "compute.googleapis.com/Instance",
		"projects/"+p+"/zones/"+zone+"/instances/"+vm)
	restore := func(name string, key *backupdrpb.CustomerEncryptionKey) error {
		t.Helper()
		op, err := bdr.RestoreBackup(ctx, &backupdrpb.RestoreBackupRequest{Name: ib.GetName(),
			TargetEnvironment: &backupdrpb.RestoreBackupRequest_ComputeInstanceTargetEnvironment{
				ComputeInstanceTargetEnvironment: &backupdrpb.ComputeInstanceTargetEnvironment{Project: p, Zone: zone}},
			InstanceProperties: &backupdrpb.RestoreBackupRequest_ComputeInstanceRestoreProperties{
				ComputeInstanceRestoreProperties: &backupdrpb.ComputeInstanceRestoreProperties{Name: proto.String(name), InstanceEncryptionKey: key}}})
		if err != nil {
			return err
		}
		_, err = op.Wait(ctx)
		return err
	}
	if err := restore(rKeyed, &backupdrpb.CustomerEncryptionKey{Key: &backupdrpb.CustomerEncryptionKey_KmsKeyName{KmsKeyName: keyB}}); err != nil {
		t.Fatalf("restore with instanceEncryptionKey: %v", err)
	}
	if k := instanceKey(rKeyed); !strings.HasPrefix(k, keyB+"/cryptoKeyVersions/") {
		t.Errorf("the restored VM's instanceEncryptionKey: %q, want a version of %s", k, keyB)
	}
	if err := restore(rPlain, nil); err != nil {
		t.Fatalf("restore without instanceEncryptionKey: %v", err)
	}
	if k := instanceKey(rPlain); k != "" {
		t.Errorf("the VM restored without a key: instanceEncryptionKey %q, want none (a backup keeps none)", k)
	}

	// gcloud's --instance-kms-key.
	g := newGcloudSession(t, h)
	if out, err := g.run(nil, "backup-dr", "backups", "restore", "compute", ib.GetName(), "--name", rGcloud,
		"--target-zone", zone, "--target-project", p, "--instance-kms-key", keyB, "--quiet"); err != nil {
		t.Errorf("gcloud backup-dr backups restore compute --instance-kms-key: %v\n%s", err, out)
	} else if k := instanceKey(rGcloud); !strings.HasPrefix(k, keyB+"/cryptoKeyVersions/") {
		t.Errorf("gcloud --instance-kms-key: the VM's instanceEncryptionKey %q, want a version of %s", k, keyB)
	}
}
