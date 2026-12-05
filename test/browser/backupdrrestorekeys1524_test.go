//go:build browser

package browser

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	backupdr "google.golang.org/api/backupdr/v1"
	cloudkms "google.golang.org/api/cloudkms/v1"
	"google.golang.org/api/option"
	"google.golang.org/protobuf/proto"
)

// TestBackupDRRestoreEncryptionThroughThePage1524 (#1524), in the sql
// shard: a disk with a customer-managed key, protected through the API by
// a Disk plan and backed up. On the disk's vaulted backups page, Restore's
// Encryption section, as Google's restore pages offer it:
//   - Same as the source disk (the default): the new disk has the source
//     disk's key;
//   - Google-managed encryption key: the new disk has none
//     (clearOverridesFieldMask);
//   - Customer-managed encryption key (CMEK) with another key: the new disk
//     has that key.
//
// Each read back through compute/apiv1. The dialog is audited for WCAG 2.1 AA.
func TestBackupDRRestoreEncryptionThroughThePage1524(t *testing.T) {
	needService(t, "backupdr")
	needService(t, "compute-instances")
	needService(t, "kms")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	bdr, err := backupdr.NewService(ctx, option.WithEndpoint("http://"+endpoint(t, envBackupDR)+"/"),
		option.WithoutAuthentication(), option.WithHTTPClient(http.DefaultClient))
	if err != nil {
		t.Fatal(err)
	}
	kms, err := cloudkms.NewService(ctx, option.WithEndpoint("http://"+endpoint(t, envKMS)+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	disks, err := computeapi.NewDisksRESTClient(ctx, option.WithEndpoint("http://"+endpoint(t, envBDRCompute)), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	project := servedProject(t)
	const zone = "us-central1-a"
	loc := "projects/" + project + "/locations/us-central1"
	n := time.Now().UnixNano() % 1e6
	src, vault, plan := fmt.Sprintf("bek-src-%d", n), fmt.Sprintf("bek-v-%d", n), fmt.Sprintf("bek-p-%d", n)
	keyOf := map[string]string{}
	for _, k := range []string{"a", "b"} {
		ring, err := kms.Projects.Locations.KeyRings.Create(loc, &cloudkms.KeyRing{}).KeyRingId(fmt.Sprintf("bek-%s-%d", k, n)).Do()
		if err != nil {
			t.Fatal(err)
		}
		ck, err := kms.Projects.Locations.KeyRings.CryptoKeys.Create(ring.Name, &cloudkms.CryptoKey{Purpose: "ENCRYPT_DECRYPT"}).CryptoKeyId("disk").Do()
		if err != nil {
			t.Fatal(err)
		}
		keyOf[k] = ck.Name
	}
	var restored []string
	wait := func(what string, op *backupdr.Operation, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		for end := time.Now().Add(5 * time.Minute); !op.Done && time.Now().Before(end); time.Sleep(time.Second) {
			if op, err = bdr.Projects.Locations.Operations.Get(op.Name).Do(); err != nil {
				t.Fatalf("%s: operations.get: %v", what, err)
			}
		}
		if !op.Done || op.Error != nil {
			t.Fatalf("%s: %+v", what, op)
		}
	}
	t.Cleanup(func() {
		c := context.Background()
		for _, d := range append([]string{src}, restored...) {
			if op, err := disks.Delete(c, &computepb.DeleteDiskRequest{Project: project, Zone: zone, Disk: d}); err == nil {
				_ = op.Wait(c)
			}
		}
		_, _ = bdr.Projects.Locations.BackupPlanAssociations.Delete(loc + "/backupPlanAssociations/" + plan).Do()
		_, _ = bdr.Projects.Locations.BackupPlans.Delete(loc + "/backupPlans/" + plan).Do()
		_, _ = bdr.Projects.Locations.BackupVaults.Delete(loc + "/backupVaults/" + vault).Force(true).IgnoreBackupPlanReferences(true).Do()
	})
	dop, err := disks.Insert(ctx, &computepb.InsertDiskRequest{Project: project, Zone: zone, DiskResource: &computepb.Disk{
		Name: proto.String(src), SizeGb: proto.Int64(10), DiskEncryptionKey: &computepb.CustomerEncryptionKey{KmsKeyName: proto.String(keyOf["a"])}}})
	if err == nil {
		err = dop.Wait(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
	// A 0-day minimum enforced retention, Google's documented minimum
	// ("The minimum is 0 days"), so the cleanup's force delete goes
	// through (#2498, #2500); nothing here asserts the retention.
	op, err := bdr.Projects.Locations.BackupVaults.Create(loc, &backupdr.BackupVault{BackupMinimumEnforcedRetentionDuration: "0s"}).BackupVaultId(vault).Do()
	wait("backupVaults.create", op, err)
	op, err = bdr.Projects.Locations.BackupPlans.Create(loc, &backupdr.BackupPlan{BackupVault: loc + "/backupVaults/" + vault,
		ResourceType: "compute.googleapis.com/Disk", BackupRules: []*backupdr.BackupRule{{RuleId: "daily", BackupRetentionDays: 7,
			StandardSchedule: &backupdr.StandardSchedule{RecurrenceType: "DAILY", TimeZone: "UTC",
				BackupWindow: &backupdr.BackupWindow{StartHourOfDay: 1, EndHourOfDay: 7}}}}}).BackupPlanId(plan).Do()
	wait("backupPlans.create", op, err)
	op, err = bdr.Projects.Locations.BackupPlanAssociations.Create(loc, &backupdr.BackupPlanAssociation{BackupPlan: loc + "/backupPlans/" + plan,
		ResourceType: "compute.googleapis.com/Disk", Resource: "projects/" + project + "/zones/" + zone + "/disks/" + src}).BackupPlanAssociationId(plan).Do()
	wait("backupPlanAssociations.create", op, err)
	op, err = bdr.Projects.Locations.BackupPlanAssociations.TriggerBackup(loc+"/backupPlanAssociations/"+plan, &backupdr.TriggerBackupRequest{RuleId: "daily"}).Do()
	wait("triggerBackup", op, err)
	a, err := bdr.Projects.Locations.BackupPlanAssociations.Get(loc + "/backupPlanAssociations/" + plan).Do()
	if err != nil {
		t.Fatal(err)
	}
	page := "/backupdr-vaulted-backups/" + vault + "/" + a.DataSource[strings.LastIndex(a.DataSource, "/")+1:] + "?project=" + project
	openRestore := `document.querySelector("#view tbody tr .overflow-trigger").click();
		[...document.querySelectorAll(".overflow-item")].find((b) => b.textContent.trim() === "Restore").click()`

	p := open(t)
	restore := func(name, choice, key string) string {
		t.Helper()
		p.navigate(page)
		p.waitFor(settled + ` && [...document.querySelectorAll("#view tbody tr")].length > 0`)
		p.eval(openRestore, nil)
		p.waitFor(`document.querySelector(".modal.is-open #f-name") !== null`)
		setField(p, ".modal.is-open", "f-zone", zone)
		setField(p, ".modal.is-open", "f-name", name)
		if choice != "" {
			// The dialog's steps: Continue through the destination and the
			// properties to Encryption.
			p.clickText(".modal.is-open .create-step-continue button", "Continue")
			p.clickText(".modal.is-open .create-step-continue button", "Continue")
			p.clickText(".modal.is-open label", choice)
		}
		if key != "" {
			setField(p, ".modal.is-open", "f-kmsKeyName", key)
		}
		p.clickText(".modal.is-open button", "Restore")
		p.confirmByName(p.confirmWord())
		p.waitForWithin(`document.querySelector(".modal.is-open") === null`, time.Minute)
		restored = append(restored, name)
		var d *computepb.Disk
		for end := time.Now().Add(3 * time.Minute); time.Now().Before(end); time.Sleep(2 * time.Second) {
			if d, err = disks.Get(ctx, &computepb.GetDiskRequest{Project: project, Zone: zone, Disk: name}); err == nil && d.GetStatus() == "READY" {
				break
			}
		}
		if d.GetStatus() != "READY" {
			t.Fatalf("the disk restored through the page, %s: %v %v", name, d, err)
		}
		return d.GetDiskEncryptionKey().GetKmsKeyName()
	}
	if k := restore(fmt.Sprintf("bek-same-%d", n), "", ""); !strings.HasPrefix(k, keyOf["a"]+"/cryptoKeyVersions/") {
		t.Errorf("Same as the source disk: the key %q, want %s", k, keyOf["a"])
	}
	if k := restore(fmt.Sprintf("bek-google-%d", n), "Google-managed encryption key", ""); k != "" {
		t.Errorf("Google-managed encryption key: the key %q, want none", k)
	}
	if k := restore(fmt.Sprintf("bek-cmek-%d", n), "Customer-managed encryption key (CMEK)", keyOf["b"]); !strings.HasPrefix(k, keyOf["b"]+"/cryptoKeyVersions/") {
		t.Errorf("Customer-managed encryption key: the key %q, want %s", k, keyOf["b"])
	}
	auditScreens(t, []a11yPage{
		{"Restore a disk dialog with Encryption", page, settled + ` && document.querySelector("#view tbody tr") !== null`, openRestore},
	})
}
