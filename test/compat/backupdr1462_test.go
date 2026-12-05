//go:build compat

package compat

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	backupdr "google.golang.org/api/backupdr/v1"
	"google.golang.org/api/googleapi"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestBackupDRUpdatesAndViews (#1462): through the official backupdr/v1
// client, on a vault, two plans and the association of a created Cloud SQL
// instance with one backup:
//   - patches: a vault's description and labels; a plan's description and
//     rules, which makes revision v1 (revisions.list and get show v0's
//     snapshot too); a data source's labels; a backup's expiry and enforced
//     retention, which can be extended and not reduced; an association
//     moved to a plan in another vault, which gives the instance a data
//     source there;
//   - the vault holding that backup, inside its one-day enforced
//     retention, is not deleted, even with force and
//     ignoreBackupPlanReferences: FAILED_PRECONDITION (#2498). The test
//     runs in a project of its own (#2500): its cleanup checks the vault is
//     still refused, and that the project's delete is refused by Backup
//     and DR's lien (#2501), as on Google, where both stay; here they go
//     with the instance;
//   - views: fetchUsable, testIamPermissions, the fetchForResourceType
//     methods and data source references, each listing the Cloud SQL
//     resources and nothing for another type;
//   - operations.cancel and operations.delete.
//
// covers: backupdr.projects.locations.backupVaults.patch, backupdr.projects.locations.backupVaults.delete, backupdr.projects.locations.backupPlans.patch, backupdr.projects.locations.backupPlans.revisions.list, backupdr.projects.locations.backupPlans.revisions.get, backupdr.projects.locations.backupPlanAssociations.patch, backupdr.projects.locations.backupVaults.dataSources.patch, backupdr.projects.locations.backupVaults.dataSources.backups.patch
// covers: backupdr.projects.locations.backupVaults.fetchUsable, backupdr.projects.locations.backupVaults.testIamPermissions, backupdr.projects.locations.backupPlanAssociations.fetchForResourceType, backupdr.projects.locations.backupVaults.dataSources.backups.fetchForResourceType, backupdr.projects.locations.dataSourceReferences.list, backupdr.projects.locations.dataSourceReferences.get, backupdr.projects.locations.dataSourceReferences.fetchForResourceType
// covers: backupdr.projects.locations.operations.cancel, backupdr.projects.locations.operations.delete
func TestBackupDRUpdatesAndViews(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvBackupDR) == "" {
		t.Skip("needs --services backupdr")
	}
	version := "POSTGRES_17"
	switch {
	case os.Getenv(EnvCloudSQL) != "":
	case os.Getenv(EnvMySQL) != "":
		version = "MYSQL_8_4"
	default:
		t.Skip("needs --services cloudsql or cloudsql-mysql")
	}
	bdr := backupDRService(t, h)
	wait := backupDRWaiter(t, bdr)
	svc := sqlAdminService(t, h)
	project := backupDRTestProject(t, h, "bdr-upd-", true)
	loc := "projects/" + project + "/locations/us-central1"
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	const sqlType = "sqladmin.googleapis.com/Instance"

	// vault makes a vault with a one-day minimum enforced retention. One
	// that will hold a backup is kept: its cleanup checks the delete is
	// refused. Another is deleted.
	vault := func(id string, keeps bool) string {
		wait(bdr.Projects.Locations.BackupVaults.Create(loc, &backupdr.BackupVault{
			BackupMinimumEnforcedRetentionDuration: "86400s"}).BackupVaultId(id).Do())
		name := loc + "/backupVaults/" + id
		t.Cleanup(func() {
			if keeps {
				wantVaultKept(t, bdr, name)
				return
			}
			op, err := bdr.Projects.Locations.BackupVaults.Delete(name).Force(true).Do()
			if err != nil {
				t.Errorf("force-deleting vault %s, which holds no backup: %v", name, err)
				return
			}
			waitBackupDROp(t, bdr, op, nil)
		})
		return name
	}
	plan := func(id, vaultName string) string {
		wait(bdr.Projects.Locations.BackupPlans.Create(loc, &backupdr.BackupPlan{BackupVault: vaultName,
			ResourceType: sqlType, BackupRules: dailyRule()}).BackupPlanId(id).Do())
		name := loc + "/backupPlans/" + id
		t.Cleanup(func() {
			if op, err := bdr.Projects.Locations.BackupPlans.Delete(name).Do(); err == nil {
				waitBackupDROp(t, bdr, op, nil)
			}
		})
		return name
	}
	vaultA, vaultB := vault("upd-a-"+suffix, true), vault("upd-b-"+suffix, false)
	planA, planB := plan("upd-a-"+suffix, vaultA), plan("upd-b-"+suffix, vaultB)

	instance := "bdr-upd-" + suffix
	createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: instance, DatabaseVersion: version,
		RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}})
	assocName := loc + "/backupPlanAssociations/upd-" + suffix
	wait(bdr.Projects.Locations.BackupPlanAssociations.Create(loc, &backupdr.BackupPlanAssociation{
		BackupPlan: planA, Resource: "projects/" + project + "/instances/" + instance, ResourceType: sqlType}).
		BackupPlanAssociationId("upd-" + suffix).Do())
	t.Cleanup(func() {
		if op, err := bdr.Projects.Locations.BackupPlanAssociations.Delete(assocName).Do(); err == nil {
			waitBackupDROp(t, bdr, op, nil)
		}
	})
	wait(bdr.Projects.Locations.BackupPlanAssociations.TriggerBackup(assocName, &backupdr.TriggerBackupRequest{RuleId: "daily"}).Do())
	assoc, err := bdr.Projects.Locations.BackupPlanAssociations.Get(assocName).Do()
	if err != nil {
		t.Fatal(err)
	}
	dsA := assoc.DataSource
	backups, err := bdr.Projects.Locations.BackupVaults.DataSources.Backups.List(dsA).Do()
	if err != nil || len(backups.Backups) != 1 {
		t.Fatalf("backups.list: %v %+v", err, backups)
	}
	bk := backups.Backups[0]

	t.Run("views", func(t *testing.T) {
		u, err := bdr.Projects.Locations.BackupVaults.FetchUsable(loc).Do()
		if err != nil || !hasVault(u.BackupVaults, vaultA) || !hasVault(u.BackupVaults, vaultB) {
			t.Errorf("fetchUsable: %v", err)
		}
		perms := []string{"backupdr.backupVaults.get", "backupdr.backupVaults.update"}
		if p, err := bdr.Projects.Locations.BackupVaults.TestIamPermissions(vaultA, &backupdr.TestIamPermissionsRequest{Permissions: perms}).Do(); err != nil || len(p.Permissions) != 2 {
			t.Errorf("testIamPermissions: %v %+v", err, p)
		}
		fa, err := bdr.Projects.Locations.BackupPlanAssociations.FetchForResourceType(loc).ResourceType(sqlType).Do()
		if err != nil || !hasAssociation(fa.BackupPlanAssociations, assocName) {
			t.Errorf("backupPlanAssociations.fetchForResourceType: %v", err)
		}
		if fa, err := bdr.Projects.Locations.BackupPlanAssociations.FetchForResourceType(loc).ResourceType("compute.googleapis.com/Instance").Do(); err != nil || len(fa.BackupPlanAssociations) != 0 {
			t.Errorf("backupPlanAssociations.fetchForResourceType for Compute Engine: %v %+v", err, fa)
		}
		if fb, err := bdr.Projects.Locations.BackupVaults.DataSources.Backups.FetchForResourceType(dsA).ResourceType(sqlType).Do(); err != nil || len(fb.Backups) != 1 || fb.Backups[0].Name != bk.Name {
			t.Errorf("backups.fetchForResourceType: %v %+v", err, fb)
		}
		refs, err := bdr.Projects.Locations.DataSourceReferences.List(loc).Do()
		var ref *backupdr.DataSourceReference
		for _, r := range refs.DataSourceReferences {
			if r.DataSource == dsA {
				ref = r
			}
		}
		if err != nil || ref == nil {
			t.Fatalf("dataSourceReferences.list: %v, no reference to %s", err, dsA)
		}
		got, err := bdr.Projects.Locations.DataSourceReferences.Get(ref.Name).Do()
		if err != nil || got.DataSourceBackupCount != 1 || got.DataSourceGcpResourceInfo == nil ||
			got.DataSourceGcpResourceInfo.CloudSqlInstanceProperties.Name != "projects/"+project+"/instances/"+instance {
			t.Errorf("dataSourceReferences.get: %v %+v", err, got)
		}
		fr, err := bdr.Projects.Locations.DataSourceReferences.FetchForResourceType(loc).ResourceType(sqlType).Do()
		if err != nil || len(fr.DataSourceReferences) == 0 {
			t.Errorf("dataSourceReferences.fetchForResourceType: %v", err)
		}
	})

	t.Run("patches", func(t *testing.T) {
		op := wait(bdr.Projects.Locations.BackupVaults.Patch(vaultA, &backupdr.BackupVault{Description: "gold",
			Labels: map[string]string{"tier": "gold"}}).UpdateMask("description,labels").Do())
		if op.Response == nil {
			t.Errorf("vault patch: no response")
		}
		if v, err := bdr.Projects.Locations.BackupVaults.Get(vaultA).Do(); err != nil || v.Description != "gold" || v.Labels["tier"] != "gold" {
			t.Errorf("vault after patch: %v %+v", err, v)
		}
		_, err := bdr.Projects.Locations.BackupVaults.Patch(vaultA, &backupdr.BackupVault{Description: "x"}).Do()
		wantBackupDRCode(t, "a patch without updateMask", err, http.StatusBadRequest, "updateMask")

		hourly := []*backupdr.BackupRule{{RuleId: "hourly", BackupRetentionDays: 3, StandardSchedule: &backupdr.StandardSchedule{
			RecurrenceType: "HOURLY", HourlyFrequency: 6, TimeZone: "UTC"}}}
		wait(bdr.Projects.Locations.BackupPlans.Patch(planA, &backupdr.BackupPlan{Description: "every six hours", BackupRules: hourly}).
			UpdateMask("description,backupRules").Do())
		p, err := bdr.Projects.Locations.BackupPlans.Get(planA).Do()
		if err != nil || p.RevisionId != "v1" || p.Description != "every six hours" || len(p.BackupRules) != 1 || p.BackupRules[0].RuleId != "hourly" {
			t.Errorf("plan after patch: %v %+v", err, p)
		}
		revs, err := bdr.Projects.Locations.BackupPlans.Revisions.List(planA).Do()
		if err != nil || len(revs.BackupPlanRevisions) != 2 || revs.BackupPlanRevisions[0].RevisionId != "v1" || revs.BackupPlanRevisions[0].State != "ACTIVE" {
			t.Errorf("revisions.list: %v %+v", err, revs)
		}
		v0, err := bdr.Projects.Locations.BackupPlans.Revisions.Get(planA + "/revisions/v0").Do()
		if err != nil || v0.State != "INACTIVE" || v0.BackupPlanSnapshot == nil || v0.BackupPlanSnapshot.BackupRules[0].RuleId != "daily" {
			t.Errorf("revisions.get v0: %v %+v", err, v0)
		}
		if a, err := bdr.Projects.Locations.BackupPlanAssociations.Get(assocName).Do(); err != nil || a.BackupPlanRevisionId != "v1" {
			t.Errorf("association after the plan's patch: %v %+v", err, a)
		}

		wait(bdr.Projects.Locations.BackupVaults.DataSources.Patch(dsA, &backupdr.DataSource{Labels: map[string]string{"env": "test"}}).
			UpdateMask("labels").Do())
		if d, err := bdr.Projects.Locations.BackupVaults.DataSources.Get(dsA).Do(); err != nil || d.Labels["env"] != "test" {
			t.Errorf("data source after patch: %v %+v", err, d)
		}

		exp, err := time.Parse(time.RFC3339Nano, bk.ExpireTime)
		if err != nil {
			t.Fatal(err)
		}
		wait(bdr.Projects.Locations.BackupVaults.DataSources.Backups.Patch(bk.Name, &backupdr.Backup{
			ExpireTime: exp.Add(48 * time.Hour).Format(time.RFC3339), EnforcedRetentionEndTime: exp.Add(24 * time.Hour).Format(time.RFC3339)}).
			UpdateMask("expireTime,enforcedRetentionEndTime").Do())
		b, err := bdr.Projects.Locations.BackupVaults.DataSources.Backups.Get(bk.Name).Do()
		if err != nil || !strings.HasPrefix(b.ExpireTime, exp.Add(48*time.Hour).UTC().Format("2006-01-02T15:04:05")) ||
			!strings.HasPrefix(b.EnforcedRetentionEndTime, exp.Add(24*time.Hour).UTC().Format("2006-01-02T15:04:05")) {
			t.Errorf("backup after patch: %v %+v", err, b)
		}
		_, err = bdr.Projects.Locations.BackupVaults.DataSources.Backups.Patch(bk.Name, &backupdr.Backup{
			EnforcedRetentionEndTime: exp.Format(time.RFC3339)}).UpdateMask("enforcedRetentionEndTime").Do()
		wantBackupDRCode(t, "reducing enforced retention", err, http.StatusBadRequest, "not reduced")
		// "You can delete a backup only after it exceeds its minimum
		// enforced retention period" (bv-backup-manage, #1844).
		_, err = bdr.Projects.Locations.BackupVaults.DataSources.Backups.Delete(bk.Name).Do()
		wantBackupDRCode(t, "deleting a backup inside its enforced retention", err, http.StatusBadRequest, "enforced retention")
		// "You cannot delete a backup vault until all contained backups
		// meet their enforced retention and are expired or manually
		// deleted" (backup-vault-create, #2498): not with force, nor
		// ignoreBackupPlanReferences.
		_, err = bdr.Projects.Locations.BackupVaults.Delete(vaultA).Force(true).IgnoreBackupPlanReferences(true).Do()
		wantBackupDRCode(t, "force-deleting a vault holding a backup inside its enforced retention", err, http.StatusBadRequest, "enforced retention")
		var ge *googleapi.Error
		if errors.As(err, &ge) && !strings.Contains(ge.Body, "FAILED_PRECONDITION") {
			t.Errorf("force-deleting a vault holding a backup inside its enforced retention: %s; want FAILED_PRECONDITION", ge.Body)
		}
		if _, err := bdr.Projects.Locations.BackupVaults.DataSources.Backups.Get(bk.Name).Do(); err != nil {
			t.Errorf("the backup after the refused vault delete: %v", err)
		}
		if _, err := bdr.Projects.Locations.BackupVaults.Get(vaultA).Do(); err != nil {
			t.Errorf("the vault after its refused delete: %v", err)
		}

		wait(bdr.Projects.Locations.BackupPlanAssociations.Patch(assocName, &backupdr.BackupPlanAssociation{BackupPlan: planB}).
			UpdateMask("backupPlan").Do())
		a, err := bdr.Projects.Locations.BackupPlanAssociations.Get(assocName).Do()
		if err != nil || a.BackupPlan != planB || !strings.HasPrefix(a.DataSource, vaultB+"/") {
			t.Errorf("association after patch: %v %+v", err, a)
		}
		if d, err := bdr.Projects.Locations.BackupVaults.DataSources.Get(dsA).Do(); err != nil || d.ConfigState != "PASSIVE" {
			t.Errorf("the first vault's data source after the move: %v %+v", err, d)
		}
	})

	t.Run("operations", func(t *testing.T) {
		ops, err := bdr.Projects.Locations.Operations.List(loc).Do()
		if err != nil || len(ops.Operations) == 0 {
			t.Fatalf("operations.list: %v", err)
		}
		name := ops.Operations[0].Name
		if _, err := bdr.Projects.Locations.Operations.Cancel(name, &backupdr.CancelOperationRequest{}).Do(); err != nil {
			t.Errorf("operations.cancel: %v", err)
		}
		if _, err := bdr.Projects.Locations.Operations.Delete(name).Do(); err != nil {
			t.Errorf("operations.delete: %v", err)
		}
		_, err = bdr.Projects.Locations.Operations.Get(name).Do()
		wantBackupDRCode(t, "a deleted operation", err, http.StatusNotFound, "does not exist")
	})
}

// TestBackupDRRefusals (#1462): the backup appliance's internal protocol
// is refused 501, naming why (management servers and serviceConfig.
// initialize are served since #1524: backupdrmgmt1524_test.go). (A folder's and
// the organization's fetch are served since #1536: backupdrhierarchy_test.go.)
// covers: backupdr.projects.locations.backupVaults.dataSources.initiateBackup (unimplemented), backupdr.projects.locations.backupVaults.dataSources.finalizeBackup (unimplemented), backupdr.projects.locations.backupVaults.dataSources.abandonBackup (unimplemented), backupdr.projects.locations.backupVaults.dataSources.fetchAccessToken (unimplemented), backupdr.projects.locations.backupVaults.dataSources.setInternalStatus (unimplemented), backupdr.projects.locations.backupVaults.dataSources.remove (unimplemented)
func TestBackupDRRefusals(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvBackupDR) == "" {
		t.Skip("needs --services backupdr")
	}
	bdr := backupDRService(t, h)
	loc := "projects/" + h.Project() + "/locations/us-central1"
	ds := loc + "/backupVaults/v/dataSources/d"
	l := bdr.Projects.Locations
	for _, c := range []struct {
		what, want string
		call       func() error
	}{
		{"dataSources.initiateBackup", "appliance", func() error {
			_, err := l.BackupVaults.DataSources.InitiateBackup(ds, &backupdr.InitiateBackupRequest{}).Do()
			return err
		}},
		{"dataSources.finalizeBackup", "appliance", func() error {
			_, err := l.BackupVaults.DataSources.FinalizeBackup(ds, &backupdr.FinalizeBackupRequest{}).Do()
			return err
		}},
		{"dataSources.abandonBackup", "appliance", func() error {
			_, err := l.BackupVaults.DataSources.AbandonBackup(ds, &backupdr.AbandonBackupRequest{}).Do()
			return err
		}},
		{"dataSources.fetchAccessToken", "appliance", func() error {
			_, err := l.BackupVaults.DataSources.FetchAccessToken(ds, &backupdr.FetchAccessTokenRequest{}).Do()
			return err
		}},
		{"dataSources.setInternalStatus", "Compute Engine", func() error {
			_, err := l.BackupVaults.DataSources.SetInternalStatus(ds, &backupdr.SetInternalStatusRequest{}).Do()
			return err
		}},
		{"dataSources.remove", "Compute Engine", func() error {
			_, err := l.BackupVaults.DataSources.Remove(ds, &backupdr.RemoveDataSourceRequest{}).Do()
			return err
		}},
	} {
		wantBackupDRCode(t, c.what, c.call(), http.StatusNotImplemented, c.want)
	}
}

func hasAssociation(as []*backupdr.BackupPlanAssociation, name string) bool {
	for _, a := range as {
		if a.Name == name {
			return true
		}
	}
	return false
}
