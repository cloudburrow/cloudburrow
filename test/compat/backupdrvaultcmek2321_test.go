//go:build compat

package compat

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	backupdr "cloud.google.com/go/backupdr/apiv1"
	"cloud.google.com/go/backupdr/apiv1/backupdrpb"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/filestore/apiv1/filestorepb"
	"cloud.google.com/go/kms/apiv1/kmspb"
	fileapi "google.golang.org/api/file/v1"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
)

// bdrVaultWithKey makes a backup vault with the customer-managed key key
// and a daily plan for typ in it, through the official Backup and DR
// client, and answers the plan's name; both are deleted at the end.
func bdrVaultWithKey(ctx context.Context, t *testing.T, bdr *backupdr.Client, loc, vault, plan, key, typ string) string {
	t.Helper()
	t.Cleanup(func() {
		c0 := context.Background()
		if op, err := bdr.DeleteBackupPlan(c0, &backupdrpb.DeleteBackupPlanRequest{Name: loc + "/backupPlans/" + plan}); err == nil {
			_ = op.Wait(c0)
		}
		if op, err := bdr.DeleteBackupVault(c0, &backupdrpb.DeleteBackupVaultRequest{Name: loc + "/backupVaults/" + vault, Force: true}); err == nil {
			_ = op.Wait(c0)
		}
	})
	vop, err := bdr.CreateBackupVault(ctx, &backupdrpb.CreateBackupVaultRequest{Parent: loc, BackupVaultId: vault,
		BackupVault: &backupdrpb.BackupVault{BackupMinimumEnforcedRetentionDuration: durationpb.New(24 * time.Hour),
			EncryptionConfig: &backupdrpb.BackupVault_EncryptionConfig{KmsKeyName: &key}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	ws, we := idleBackupWindow()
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
	return loc + "/backupPlans/" + plan
}

// bdrAssociateAndBackUp protects res with plan, takes an on-demand backup
// and answers it, ACTIVE; the association is deleted at the end.
func bdrAssociateAndBackUp(ctx context.Context, t *testing.T, bdr *backupdr.Client, loc, id, plan, typ, res string) (*backupdrpb.BackupPlanAssociation, *backupdrpb.Backup) {
	t.Helper()
	t.Cleanup(func() {
		c0 := context.Background()
		if op, err := bdr.DeleteBackupPlanAssociation(c0, &backupdrpb.DeleteBackupPlanAssociationRequest{Name: loc + "/backupPlanAssociations/" + id}); err == nil {
			_ = op.Wait(c0)
		}
	})
	aop, err := bdr.CreateBackupPlanAssociation(ctx, &backupdrpb.CreateBackupPlanAssociationRequest{Parent: loc, BackupPlanAssociationId: id,
		BackupPlanAssociation: &backupdrpb.BackupPlanAssociation{BackupPlan: plan, ResourceType: typ, Resource: res}})
	if err != nil {
		t.Fatal(err)
	}
	a, err := aop.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	top, err := bdr.TriggerBackup(ctx, &backupdrpb.TriggerBackupRequest{Name: a.GetName(), RuleId: "daily"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := top.Wait(ctx); err != nil {
		t.Fatalf("the backup: %v", err)
	}
	b, err := bdr.ListBackups(ctx, &backupdrpb.ListBackupsRequest{Parent: a.GetDataSource()}).Next()
	if err != nil || b.GetState() != backupdrpb.Backup_ACTIVE {
		t.Fatalf("the backup: %v, %v", b, err)
	}
	return a, b
}

// TestBackupDRFilestoreCMEKVault (#2321): a Zonal Filestore instance
// protected by a plan whose backup vault has a customer-managed key,
// through the official Backup and DR, Filestore and Cloud KMS Go clients
// (file/v1 for sourceBackupdrBackup). As Backup and DR documents it
// ("Filestore instance | Backup vault CMEK", concepts/cmek), the backup's
// copy of the share in the instance's state directory is sealed (the
// salted CBFSENC2 format) and does not hold the file a client wrote
// through the share. While the vault key's version is disabled, a backup
// is refused and so is the restore, FAILED_PRECONDITION, with no instance
// made; enabled, the backup restores into a new instance whose share holds
// the file.
//
// covers: backupdr.projects.locations.backupVaults.create, backupdr.projects.locations.backupPlanAssociations.triggerBackup, google.cloud.filestore.v1.CloudFilestoreManager/CreateInstance
func TestBackupDRFilestoreCMEKVault(t *testing.T) {
	h := New(t)
	bdrAddr := runShardEndpoint(h, envFilestoreBackupDR, EnvBackupDR)
	if bdrAddr == "" {
		t.Fatal("no Backup and DR endpoint")
	}
	fg, _ := filestoreClients(t, h)
	shardEndpoint(h, envCMEKKMS, EnvKMS)
	k := kmsClients(t, h)["grpc"]
	node := fsNode(t)
	instDir := instanceDirFrom(t, cliArgs())
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	bdr, err := backupdr.NewRESTClient(ctx, option.WithEndpoint("http://"+bdrAddr), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bdr.Close() })
	files, err := fileapi.NewService(ctx, option.WithEndpoint("http://"+h.Endpoint(EnvFilestore)+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	project := h.Project()
	zone := "projects/" + project + "/locations/us-central1-a"
	loc := "projects/" + project + "/locations/us-central1"
	sfx := strconv.FormatInt(time.Now().UnixNano()%1e9, 36)
	key := aiCMEKKey(t, h, k, "us-central1", "bdfk-"+sfx, aiServiceAgent(project, "gcp-sa-backupdr.iam.gserviceaccount.com"))
	restoredID := "ct-fs-bdk-r" + sfx
	t.Cleanup(func() {
		c0 := context.Background()
		for _, id := range []string{restoredID, restoredID + "x"} {
			if op, err := fg.DeleteInstance(c0, &filestorepb.DeleteInstanceRequest{Name: zone + "/instances/" + id, Force: true}); err == nil {
				_ = op.Wait(c0)
			}
		}
	})
	in := fsInstance(t, fg, zone, "ct-fs-bdk"+sfx, &filestorepb.Instance{Tier: filestorepb.Instance_ZONAL,
		FileShares: fsShare("vol1", 1024), Networks: fsNetwork})
	ip := in.GetNetworks()[0].GetIpAddresses()[0]
	marker := "cloudburrow-vault-sealed-" + sfx
	mount := func(ip string) string {
		return `d=/mnt/ct-bdk-` + sfx + `; mkdir -p $d; mount -t nfs -o vers=3,nolock,soft,timeo=50,retrans=2,retry=0 ` + ip + `:/vol1 $d`
	}
	fsStep(t, ip, "write through the share", 2*time.Minute, func(ctx context.Context) error {
		out, err := dockerSh(ctx, node, `set -e; `+mount(ip)+`; for i in $(seq 1 200); do echo `+marker+`; done > $d/note.txt; sync; umount $d`)
		if err != nil {
			return fmt.Errorf("%v: %s", err, out)
		}
		return nil
	})

	backups := filepath.Join(instDir, "filestore", "backups")
	before := map[string]bool{}
	if l, err := os.ReadDir(backups); err == nil {
		for _, e := range l {
			before[e.Name()] = true
		}
	}
	plan := bdrVaultWithKey(ctx, t, bdr, loc, "bdfk-v-"+sfx, "bdfk-p-"+sfx, key, "file.googleapis.com/Instance")
	a, b := bdrAssociateAndBackUp(ctx, t, bdr, loc, "bdfk-a-"+sfx, plan, "file.googleapis.com/Instance", in.GetName())

	// On disk: the backup's copy is sealed, salted, without the file.
	l, err := os.ReadDir(backups)
	if err != nil {
		t.Fatal(err)
	}
	var fresh []string
	for _, e := range l {
		if !before[e.Name()] && strings.HasPrefix(e.Name(), "backupdr-") && strings.HasSuffix(e.Name(), ".tar") {
			fresh = append(fresh, e.Name())
		}
	}
	if len(fresh) != 1 {
		t.Fatalf("new Backup and DR copies in %s: %v", backups, fresh)
	}
	raw, err := os.ReadFile(filepath.Join(backups, fresh[0]))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(raw, []byte("CBFSENC2")) || len(raw) < 1024 {
		t.Errorf("the copy %s starts %q (%d bytes), want the sealed format", fresh[0], raw[:min(len(raw), 8)], len(raw))
	}
	if bytes.Contains(raw, []byte(marker)) || bytes.Contains(raw, []byte("note.txt")) {
		t.Errorf("the copy %s holds the share's file in the clear", fresh[0])
	}

	create := func(id string) (*fileapi.Operation, error) {
		return files.Projects.Locations.Instances.Create(zone, &fileapi.Instance{Tier: "ZONAL",
			FileShares: []*fileapi.FileShareConfig{{Name: "vol1", CapacityGb: 1024, SourceBackupdrBackup: b.GetName()}},
			Networks:   []*fileapi.NetworkConfig{{Network: "default"}}}).InstanceId(id).Context(ctx).Do()
	}
	v1 := key + "/cryptoKeyVersions/1"
	setVersionState(t, h, k, v1, kmspb.CryptoKeyVersion_DISABLED)
	if _, err := create(restoredID + "x"); httpCodeOf(err) != http.StatusBadRequest || !strings.Contains(err.Error(), key) {
		t.Errorf("a restore with the vault key's version disabled: %v, want 400 FAILED_PRECONDITION naming the key", err)
	}
	if _, err := files.Projects.Locations.Instances.Get(zone + "/instances/" + restoredID + "x").Context(ctx).Do(); httpCodeOf(err) != http.StatusNotFound {
		t.Errorf("the refused restore made an instance: %v", err)
	}
	if _, err := bdr.TriggerBackup(ctx, &backupdrpb.TriggerBackupRequest{Name: a.GetName(), RuleId: "daily"}); httpCodeOf(err) != http.StatusBadRequest {
		t.Errorf("a backup with the vault key's version disabled: %v, want 400 FAILED_PRECONDITION", err)
	}
	setVersionState(t, h, k, v1, kmspb.CryptoKeyVersion_ENABLED)

	cop, err := create(restoredID)
	if err != nil {
		t.Fatal(err)
	}
	for !cop.Done {
		time.Sleep(time.Second)
		if cop, err = files.Projects.Locations.Operations.Get(cop.Name).Context(ctx).Do(); err != nil {
			t.Fatal(err)
		}
	}
	if cop.Error != nil {
		t.Fatalf("the restore: %s", cop.Error.Message)
	}
	restored, err := fg.GetInstance(ctx, &filestorepb.GetInstanceRequest{Name: zone + "/instances/" + restoredID})
	if err != nil {
		t.Fatal(err)
	}
	rip := restored.GetNetworks()[0].GetIpAddresses()[0]
	fsStep(t, rip, "read the restored share", 2*time.Minute, func(ctx context.Context) error {
		out, err := dockerSh(ctx, node, `set -e; `+mount(rip)+`; head -n 1 $d/note.txt; umount $d`)
		if err != nil || out != marker {
			return fmt.Errorf("%v: %q, want %q", err, out, marker)
		}
		return nil
	})
}

// clusterKubectl runs kubectl against the instance's cluster in its
// namespace; the test skips without CLOUDBURROW_TEST_KUBECONFIG and
// CLOUDBURROW_TEST_CLUSTER, as the storage can't be inspected then.
func clusterKubectl(t *testing.T) (func(args ...string) string, string) {
	t.Helper()
	kubeconfig := strings.TrimSpace(os.Getenv(envKubeconfig))
	cluster := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CLUSTER"))
	if kubeconfig == "" || cluster == "" {
		t.Skipf("%s and CLOUDBURROW_TEST_CLUSTER are required to read the vault's storage", envKubeconfig)
	}
	return func(args ...string) string {
		t.Helper()
		out, err := exec.Command("kubectl", append([]string{"--kubeconfig", kubeconfig, "-n", "cloudburrow"}, args...)...).Output()
		if err != nil {
			t.Fatalf("kubectl %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}, cluster + "-control-plane"
}

// TestBackupDRComputeCMEKVaultRoundTrip (#2321), the official Backup and
// DR, Compute Engine and Cloud KMS Go clients: a VM whose data disk (of
// Google default encryption) holds a file, protected by a plan whose
// backup vault has a customer-managed key. As Backup and DR documents it
// ("Compute Engine instance | Backup vault CMEK": "the vault's Cloud Key
// Management Service key encrypts the backup data, regardless of the
// instance's disk encryption status", concepts/cmek), each of the
// backup's snapshots is on this machine as the dm-crypt image alone,
// without the file. While the vault key's version is disabled the restore
// is refused, 400 FAILED_PRECONDITION; enabled, the VM restores into
// another zone, its data disk holding the file. A disk plan in the keyed
// vault is refused: a disk's backups keep the source disk's key, "in a
// backup vault that is not configured with CMEK".
//
// covers: backupdr.projects.locations.backupPlans.create, backupdr.projects.locations.backupVaults.dataSources.backups.restore, compute.instances.insert, compute.disks.insert
func TestBackupDRComputeCMEKVaultRoundTrip(t *testing.T) {
	h := New(t)
	bdrAddr, computeAddr := backupDRComputeFixture(t, h)
	shardEndpoint(h, envCMEKKMS, EnvKMS)
	k := kmsClients(t, h)["grpc"]
	kubectl, node := clusterKubectl(t)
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
	const zone, zone2, region = "us-central1-a", "us-central1-b", "us-central1"
	loc := "projects/" + p + "/locations/" + region
	sfx := strconv.FormatInt(time.Now().UnixNano()%1e9, 36)
	vm, data, vm2 := "bvk-vm-"+sfx, "bvk-data-"+sfx, "bvk-vm2-"+sfx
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
		for _, i := range []struct{ zone, name string }{{zone, vm}, {zone2, vm2}} {
			if op, err := insts.Delete(c, &computepb.DeleteInstanceRequest{Project: p, Zone: i.zone, Instance: i.name}); err == nil {
				_ = op.Wait(c)
			}
		}
		for _, d := range []struct{ zone, name string }{{zone, data}, {zone2, vm2 + "-1"}} {
			if op, err := disks.Delete(c, &computepb.DeleteDiskRequest{Project: p, Zone: d.zone, Disk: d.name}); err == nil {
				_ = op.Wait(c)
			}
		}
	})
	key := aiCMEKKey(t, h, k, region, "bvk-"+sfx, aiServiceAgent(p, "gcp-sa-backupdr.iam.gserviceaccount.com"))

	// The data disk's storage, plain on this machine, gets the file
	// written on the node.
	pathOf := func(z, name string) string {
		t.Helper()
		d, err := disks.Get(ctx, &computepb.GetDiskRequest{Project: p, Zone: z, Disk: name})
		if err != nil {
			t.Fatal(err)
		}
		pv := kubectl("get", "pvc", fmt.Sprintf("disk-%d", d.GetId()), "-o", "jsonpath={.spec.volumeName}")
		path := kubectl("get", "pv", pv, "-o", "jsonpath={.spec.local.path}{.spec.hostPath.path}")
		if path == "" || strings.ContainsAny(path, "'\"$`;") {
			t.Fatalf("the volume path of %s: %q", name, path)
		}
		return path
	}
	nodeSh := func(script string) string {
		t.Helper()
		out, err := exec.Command("docker", "exec", node, "sh", "-c", script).CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v %s", script, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	marker := "cloudburrow-vm-vault-" + sfx
	wait(disks.Insert(ctx, &computepb.InsertDiskRequest{Project: p, Zone: zone, DiskResource: &computepb.Disk{
		Name: proto.String(data), SizeGb: proto.Int64(10)}}))
	wait(insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
		Name:        proto.String(vm),
		MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"),
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
			InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}},
			{Source: proto.String("zones/" + zone + "/disks/" + data), DeviceName: proto.String("data")}},
		NetworkInterfaces: []*computepb.NetworkInterface{{Network: proto.String("global/networks/default")}},
	}}))
	// The claim is bound once the VM uses it.
	nodeSh("for i in $(seq 1 200); do echo " + marker + "; done > '" + pathOf(zone, data) + "/note.txt'; sync")

	snapClaims := func() map[string]bool {
		out := map[string]bool{}
		for _, n := range strings.Fields(kubectl("get", "pvc", "-o", "jsonpath={range .items[*]}{.metadata.name} {end}")) {
			if strings.HasPrefix(n, "snap-") {
				out[n] = true
			}
		}
		return out
	}
	before := snapClaims()
	vault, dplan := "bvk-v-"+sfx, "bvk-dp-"+sfx
	iplan := bdrVaultWithKey(ctx, t, bdr, loc, vault, "bvk-ip-"+sfx, key, "compute.googleapis.com/Instance")
	ws, we := idleBackupWindow()
	_, err = bdr.CreateBackupPlan(ctx, &backupdrpb.CreateBackupPlanRequest{Parent: loc, BackupPlanId: dplan, BackupPlan: &backupdrpb.BackupPlan{
		BackupVault: loc + "/backupVaults/" + vault, ResourceType: "compute.googleapis.com/Disk",
		BackupRules: []*backupdrpb.BackupRule{{RuleId: "daily", BackupRetentionDays: 7, BackupScheduleOneof: &backupdrpb.BackupRule_StandardSchedule{
			StandardSchedule: &backupdrpb.StandardSchedule{RecurrenceType: backupdrpb.StandardSchedule_DAILY, TimeZone: "UTC",
				BackupWindow: &backupdrpb.BackupWindow{StartHourOfDay: int32(ws), EndHourOfDay: int32(we)}}}}}}})
	if httpCodeOf(err) != http.StatusBadRequest || !strings.Contains(err.Error(), key) {
		t.Errorf("a disk plan in a vault with a customer-managed key: %v, want 400 naming the key", err)
	}
	_, b := bdrAssociateAndBackUp(ctx, t, bdr, loc, "bvk-a-"+sfx, iplan, "compute.googleapis.com/Instance", "projects/"+p+"/zones/"+zone+"/instances/"+vm)

	// Each snapshot's storage is the dm-crypt image alone.
	var fresh []string
	for n := range snapClaims() {
		if !before[n] {
			fresh = append(fresh, n)
		}
	}
	if len(fresh) != 2 {
		t.Fatalf("the backup's snapshot claims: %v, want 2", fresh)
	}
	for _, c := range fresh {
		pv := kubectl("get", "pvc", c, "-o", "jsonpath={.spec.volumeName}")
		path := kubectl("get", "pv", pv, "-o", "jsonpath={.spec.local.path}{.spec.hostPath.path}")
		if path == "" || strings.ContainsAny(path, "'\"$`;") {
			t.Fatalf("the volume path of %s: %q", c, path)
		}
		if names := nodeSh("ls -A '" + path + "'"); names != ".cloudburrow-crypt" {
			t.Errorf("snapshot %s's storage holds %q, want the dm-crypt image alone", c, names)
		}
		if n := nodeSh("grep -r -l -a -F " + marker + " '" + path + "' | wc -l"); n != "0" {
			t.Errorf("snapshot %s's storage holds the file in the clear", c)
		}
	}

	restore := func() error {
		op, err := bdr.RestoreBackup(ctx, &backupdrpb.RestoreBackupRequest{Name: b.GetName(),
			TargetEnvironment:  &backupdrpb.RestoreBackupRequest_ComputeInstanceTargetEnvironment{ComputeInstanceTargetEnvironment: &backupdrpb.ComputeInstanceTargetEnvironment{Project: p, Zone: zone2}},
			InstanceProperties: &backupdrpb.RestoreBackupRequest_ComputeInstanceRestoreProperties{ComputeInstanceRestoreProperties: &backupdrpb.ComputeInstanceRestoreProperties{Name: proto.String(vm2)}}})
		if err != nil {
			return err
		}
		_, err = op.Wait(ctx)
		return err
	}
	v1 := key + "/cryptoKeyVersions/1"
	setVersionState(t, h, k, v1, kmspb.CryptoKeyVersion_DISABLED)
	if err := restore(); httpCodeOf(err) != http.StatusBadRequest || !strings.Contains(err.Error(), key) {
		t.Errorf("a restore with the vault key's version disabled: %v, want 400 FAILED_PRECONDITION naming the key", err)
	}
	setVersionState(t, h, k, v1, kmspb.CryptoKeyVersion_ENABLED)
	if err := restore(); err != nil {
		t.Fatalf("the restore: %v", err)
	}
	d, err := disks.Get(ctx, &computepb.GetDiskRequest{Project: p, Zone: zone2, Disk: vm2 + "-1"})
	if err != nil {
		t.Fatal(err)
	}
	if d.GetDiskEncryptionKey() != nil {
		t.Errorf("the restored data disk's key: %v, want Google default encryption", d.GetDiskEncryptionKey())
	}
	if got := nodeSh("head -n 1 '" + pathOf(zone2, vm2+"-1") + "/note.txt'"); got != marker {
		t.Errorf("the restored VM's data disk holds %q, want the backed up file", got)
	}
}
