//go:build compat

package compat

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	rmpb "cloud.google.com/go/resourcemanager/apiv3/resourcemanagerpb"
	backupdr "google.golang.org/api/backupdr/v1"
	crmv3 "google.golang.org/api/cloudresourcemanager/v3"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// bdrLienOrigin is the origin of Backup and DR's project lien here (#2501;
// Google's pages show none, so it is CloudBurrow's choice).
const bdrLienOrigin = "backupdr.googleapis.com"

// bdrLienRefusal is Resource Manager's refusal of a project delete Backup
// and DR's lien blocks, in Google's words ("A lien to prevent deletion was
// placed on the project by [user@example.com]. Remove the lien to allow
// deletion.", as gcloud prints it).
const bdrLienRefusal = "A lien to prevent deletion was placed on the project by [" + bdrLienOrigin + "]. Remove the lien to allow deletion."

// backupDRTestProject creates a project of its own for a Backup and DR test
// (#2500), through the official Resource Manager v3 client. Its cleanup,
// which runs after every cleanup registered later, deletes it. With
// wantLien, the test leaves backups inside their enforced retention there,
// as Google keeps them: the delete must be refused by Backup and DR's lien
// (#2501), and the project stays until the instance goes. Without, the
// delete must succeed.
func backupDRTestProject(t *testing.T, h *Harness, prefix string, wantLien bool) string {
	t.Helper()
	// Resource Manager as the sql shard's SQL_RESOURCEMANAGER (#1568).
	shardEndpoint(h, envSQLResourceManager, EnvResourceManager)
	_, _, pc := foldersClients(t, h)
	ctx := h.Context()
	id := fmt.Sprintf("%s%06d", prefix, time.Now().UnixNano()%1e6)
	op, err := pc.CreateProject(ctx, &rmpb.CreateProjectRequest{Project: &rmpb.Project{ProjectId: id}})
	if err != nil {
		t.Fatalf("CreateProject %s: %v", id, err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatalf("CreateProject %s: %v", id, err)
	}
	t.Cleanup(func() {
		dop, err := pc.DeleteProject(context.Background(), &rmpb.DeleteProjectRequest{Name: "projects/" + id})
		if wantLien {
			if status.Code(err) != codes.FailedPrecondition || status.Convert(err).Message() != bdrLienRefusal {
				t.Errorf("deleting project %s, which holds backups inside their enforced retention: %v; want FAILED_PRECONDITION %q", id, err, bdrLienRefusal)
			}
			return
		}
		if err == nil {
			_, err = dop.Wait(context.Background())
		}
		if err != nil {
			t.Errorf("deleting project %s, with no backup inside its enforced retention left: %v", id, err)
		}
	})
	return id
}

// wantVaultKept is a cleanup's check that a vault holding a backup inside
// its enforced retention is not deleted, even with force and
// ignoreBackupPlanReferences: "You cannot delete a backup vault until all
// contained backups meet their enforced retention and are expired or
// manually deleted" (backup-vault-create, #2498, #2500).
func wantVaultKept(t *testing.T, bdr *backupdr.Service, name string) {
	t.Helper()
	_, err := bdr.Projects.Locations.BackupVaults.Delete(name).Force(true).IgnoreBackupPlanReferences(true).Do()
	var ge *googleapi.Error
	if !errors.As(err, &ge) || ge.Code != http.StatusBadRequest || !strings.Contains(ge.Body, "FAILED_PRECONDITION") ||
		!strings.Contains(ge.Message, "enforced retention") {
		t.Errorf("force-deleting vault %s, which holds a backup inside its enforced retention: %v; want 400 FAILED_PRECONDITION naming the enforced retention", name, err)
	}
	if _, err := bdr.Projects.Locations.BackupVaults.Get(name).Do(); err != nil {
		t.Errorf("vault %s after its refused delete: %v", name, err)
	}
}

// covers: cloudresourcemanager.liens.list, cloudresourcemanager.liens.delete, cloudresourcemanager.projects.delete
//
// TestBackupDRProjectLien (#2501): "Backup and DR automatically applies a
// project-level lien to any project containing a backup vault with backups
// protected by enforced retention" (backup-vault-create), and "If you
// create a new backup with enforced retention in the project, Backup and DR
// re-applies the lien automatically" (configuration/project-liens). In a
// project of its own, with a vault whose minimum enforced retention is 60
// seconds and a created Cloud SQL instance, through the official backupdr/v1,
// cloudresourcemanager v3 and v1 clients, apiv3's ProjectsClient and gcloud:
//   - no lien before a backup; one after it: origin backupdr.googleapis.com,
//     restriction resourcemanager.projects.delete, parent the project's
//     number, listed by v3 and v1 and by `gcloud alpha resource-manager liens
//     list`;
//   - the project's delete is refused, FAILED_PRECONDITION in Google's words,
//     through apiv3 and `gcloud projects delete`;
//   - the user removes the lien (liens.delete); the next backup re-applies it;
//   - once both backups are past their enforced retention and deleted, the
//     lien is gone, and the project's delete succeeds (the cleanup).
func TestBackupDRProjectLien(t *testing.T) {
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
	project := backupDRTestProject(t, h, "bdr-lien-", false)
	bdr := backupDRService(t, h)
	wait := backupDRWaiter(t, bdr)
	svc := sqlAdminService(t, h)
	ctx := h.Context()
	v3, err := crmv3.NewService(ctx, option.WithEndpoint("http://"+h.Endpoint(EnvResourceManager)+"/"),
		option.WithoutAuthentication(), option.WithHTTPClient(http.DefaultClient))
	if err != nil {
		t.Fatal(err)
	}
	v1 := rmV1(t, h)
	_, _, pc := foldersClients(t, h)
	number := strconv.FormatInt(projectNumberOf(t, v1, project), 10)
	// liens are the project's liens, as v3 lists them, after checking v1
	// lists the same.
	liens := func() []*crmv3.Lien {
		t.Helper()
		// A context of its own: the test waits out an enforced retention.
		c := h.Context()
		l3, err := v3.Liens.List().Parent("projects/" + project).Context(c).Do()
		if err != nil {
			t.Fatalf("v3 liens.list: %v", err)
		}
		l1, err := v1.Liens.List().Parent("projects/" + project).Context(c).Do()
		if err != nil || len(l1.Liens) != len(l3.Liens) {
			t.Fatalf("v1 liens.list: %v, %d liens; v3 lists %d", err, len(l1.Liens), len(l3.Liens))
		}
		return l3.Liens
	}
	wantLien := func(what string) *crmv3.Lien {
		t.Helper()
		ls := liens()
		if len(ls) != 1 {
			t.Fatalf("%s: liens %+v; want Backup and DR's one", what, ls)
		}
		l := ls[0]
		if l.Origin != bdrLienOrigin || len(l.Restrictions) != 1 || l.Restrictions[0] != "resourcemanager.projects.delete" ||
			l.Parent != "projects/"+number || !strings.HasPrefix(l.Name, "liens/p"+number+"-l") || l.Reason == "" || l.CreateTime == "" {
			t.Errorf("%s: lien %+v", what, l)
		}
		return l
	}

	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	loc := "projects/" + project + "/locations/us-central1"
	vaultName := loc + "/backupVaults/lvault-" + suffix
	wait(bdr.Projects.Locations.BackupVaults.Create(loc, &backupdr.BackupVault{BackupMinimumEnforcedRetentionDuration: "60s"}).
		BackupVaultId("lvault-" + suffix).Do())
	t.Cleanup(func() {
		op, err := bdr.Projects.Locations.BackupVaults.Delete(vaultName).Force(true).IgnoreBackupPlanReferences(true).Do()
		if err == nil {
			waitBackupDROp(t, bdr, op, nil)
		} else {
			t.Errorf("deleting the vault, its backups gone: %v", err)
		}
	})
	planName := loc + "/backupPlans/lplan-" + suffix
	wait(bdr.Projects.Locations.BackupPlans.Create(loc, &backupdr.BackupPlan{BackupVault: vaultName,
		ResourceType: "sqladmin.googleapis.com/Instance", BackupRules: dailyRule()}).BackupPlanId("lplan-" + suffix).Do())
	t.Cleanup(func() {
		if op, err := bdr.Projects.Locations.BackupPlans.Delete(planName).Do(); err == nil {
			waitBackupDROp(t, bdr, op, nil)
		}
	})
	instance := "bdr-lien-" + suffix
	createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: instance, DatabaseVersion: version,
		Region: "us-central1", RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}})
	assocName := loc + "/backupPlanAssociations/lassoc-" + suffix
	wait(bdr.Projects.Locations.BackupPlanAssociations.Create(loc, &backupdr.BackupPlanAssociation{BackupPlan: planName,
		Resource: "projects/" + project + "/instances/" + instance, ResourceType: "sqladmin.googleapis.com/Instance"}).
		BackupPlanAssociationId("lassoc-" + suffix).Do())
	t.Cleanup(func() {
		if op, err := bdr.Projects.Locations.BackupPlanAssociations.Delete(assocName).Do(); err == nil {
			waitBackupDROp(t, bdr, op, nil)
		}
	})
	assoc, err := bdr.Projects.Locations.BackupPlanAssociations.Get(assocName).Do()
	if err != nil {
		t.Fatal(err)
	}
	if ls := liens(); len(ls) != 0 {
		t.Fatalf("liens before any backup: %+v", ls)
	}
	// backup takes one and returns the newest.
	backup := func() *backupdr.Backup {
		t.Helper()
		wait(bdr.Projects.Locations.BackupPlanAssociations.TriggerBackup(assocName, &backupdr.TriggerBackupRequest{RuleId: "daily"}).Do())
		bs, err := bdr.Projects.Locations.BackupVaults.DataSources.Backups.List(assoc.DataSource).Do()
		if err != nil || len(bs.Backups) == 0 {
			t.Fatalf("backups.list: %v %+v", err, bs)
		}
		newest := bs.Backups[0]
		for _, b := range bs.Backups {
			if b.CreateTime > newest.CreateTime {
				newest = b
			}
		}
		return newest
	}

	first := backup()
	lien := wantLien("after a backup inside its enforced retention")
	if _, err := pc.DeleteProject(ctx, &rmpb.DeleteProjectRequest{Name: "projects/" + project}); status.Code(err) != codes.FailedPrecondition ||
		status.Convert(err).Message() != bdrLienRefusal {
		t.Errorf("DeleteProject with Backup and DR's lien = %v; want FAILED_PRECONDITION %q", err, bdrLienRefusal)
	}
	t.Run("gcloud", func(t *testing.T) {
		g := newGcloudSession(t, h)
		out, err := g.run(nil, "alpha", "resource-manager", "liens", "list", "--project", project, "--format", "value(name,origin,restrictions)")
		if err != nil || !strings.Contains(out, strings.TrimPrefix(lien.Name, "liens/")) || !strings.Contains(out, bdrLienOrigin) ||
			!strings.Contains(out, "resourcemanager.projects.delete") {
			t.Errorf("gcloud alpha resource-manager liens list: %v\n%s", err, out)
		}
		out, err = g.run(nil, "projects", "delete", project, "--quiet")
		if err == nil || !strings.Contains(out, "FAILED_PRECONDITION") || !strings.Contains(out, bdrLienRefusal) {
			t.Errorf("gcloud projects delete with Backup and DR's lien: %v\n%s", err, out)
		}
	})
	if p, err := v1.Projects.Get(project).Context(ctx).Do(); err != nil || p.LifecycleState != "ACTIVE" {
		t.Fatalf("the project after its refused deletes: %v %+v", err, p)
	}

	// The user removes the lien ("To delete a project, you must first
	// remove the lien"); a new backup with enforced retention re-applies it.
	if _, err := v3.Liens.Delete(lien.Name).Context(ctx).Do(); err != nil {
		t.Fatalf("liens.delete: %v", err)
	}
	if ls := liens(); len(ls) != 0 {
		t.Fatalf("liens after liens.delete: %+v", ls)
	}
	second := backup()
	if again := wantLien("after a new backup"); again.Name == lien.Name {
		t.Errorf("the re-applied lien is the removed one, %s", lien.Name)
	}

	// Both backups past their enforced retention and deleted, the lien goes.
	end, err := time.Parse(time.RFC3339Nano, second.EnforcedRetentionEndTime)
	if err != nil || end.Sub(time.Now()) > 61*time.Second {
		t.Fatalf("the second backup's enforcedRetentionEndTime %q: %v; want within 60 s", second.EnforcedRetentionEndTime, err)
	}
	time.Sleep(time.Until(end) + 2*time.Second)
	for _, b := range []*backupdr.Backup{first, second} {
		op, err := bdr.Projects.Locations.BackupVaults.DataSources.Backups.Delete(b.Name).Do()
		if err != nil {
			t.Fatalf("deleting %s past its enforced retention: %v", b.Name, err)
		}
		waitBackupDROp(t, bdr, op, nil)
	}
	if ls := liens(); len(ls) != 0 {
		t.Errorf("liens once no backup is inside its enforced retention: %+v", ls)
	}
}
