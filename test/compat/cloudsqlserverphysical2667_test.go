//go:build compat

package compat

import (
	"fmt"
	"strings"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLServerPhysicalBackup2667 (#2667): only for a person who
// accepted Microsoft's licence (it skips otherwise, and no CloudBurrow
// run accepts it). On a SQLSERVER_2022_EXPRESS instance, through the
// official sqladmin/v1 client and the official Go connector:
// backupRuns.insert with backupKind PHYSICAL (501 until #2667) is
// SUCCESSFUL, and backupRuns.get and backups.get say PHYSICAL; a row
// written after it is gone after restoreBackup into the instance; restored
// into a second SQLSERVER_2022_EXPRESS instance, that instance has the
// backup's row and its user signs in; into a SQLSERVER_2022_STANDARD
// instance (another databaseVersion) it is 400.
// covers: sql.backupRuns.insert, sql.backupRuns.list, sql.backupRuns.get, sql.Backups.GetBackup, sql.instances.restoreBackup, sql.operations.get
func TestCloudSQLServerPhysicalBackup2667(t *testing.T) {
	h := New(t)
	svc := sqlAdminService(t, h)
	if !mssqlOptedIn() {
		t.Skip("starts SQL Server, whose licence only you can accept: export " + EnvAcceptMSSQLEULA +
			"=Y for `cloudburrow up` and for this test to run it")
	}
	project := h.Project()
	suffix := time.Now().UnixNano() % 1e6
	name, twin, std := fmt.Sprintf("msphys-%d", suffix), fmt.Sprintf("msphys-%d-b", suffix), fmt.Sprintf("msphys-%d-s", suffix)
	const pw, appPW = "Str0ng!Passw0rd", "An0ther!Passw0rd"
	for n, v := range map[string]string{name: "SQLSERVER_2022_EXPRESS", twin: "SQLSERVER_2022_EXPRESS", std: "SQLSERVER_2022_STANDARD"} {
		mssqlRunnable(t, svc, project, &sqladmin.DatabaseInstance{Name: n, DatabaseVersion: v, RootPassword: pw,
			Settings: &sqladmin.Settings{Tier: "db-custom-2-7680"}})
	}
	op, err := svc.Databases.Insert(project, name, &sqladmin.Database{Name: "orders"}).Do()
	mssqlOpDone(t, svc, project, "databases.insert orders", op, err)
	op, err = svc.Users.Insert(project, name, &sqladmin.User{Name: "app", Password: appPW}).Do()
	mssqlOpDone(t, svc, project, "users.insert app", op, err)
	db := mssqlDB(t, h, svc, project, name, "sqlserver", pw, "orders")
	for _, s := range []string{"CREATE TABLE dbo.notes (id int PRIMARY KEY, note nvarchar(40))", "INSERT dbo.notes VALUES (1, N'before')",
		"CREATE USER app FOR LOGIN app", "GRANT SELECT ON dbo.notes TO app"} {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}

	op, err = svc.BackupRuns.Insert(project, name, &sqladmin.BackupRun{Description: "physical", BackupKind: "PHYSICAL"}).Do()
	mssqlOpDone(t, svc, project, "backupRuns.insert PHYSICAL", op, err)
	runs, err := svc.BackupRuns.List(project, name).Do()
	if err != nil || len(runs.Items) == 0 || runs.Items[0].Description != "physical" {
		t.Fatalf("backupRuns.list: %v %+v", err, runs)
	}
	id := runs.Items[0].Id
	if r, err := svc.BackupRuns.Get(project, name, id).Do(); err != nil || r.BackupKind != "PHYSICAL" || r.Status != "SUCCESSFUL" {
		t.Fatalf("backupRuns.get: %v %+v", err, r)
	}
	if b, err := svc.Backups.GetBackup(fmt.Sprintf("projects/%s/backups/%d", project, id)).Do(); err != nil || b.BackupKind != "PHYSICAL" {
		t.Errorf("backups.get: %v %+v", err, b)
	}

	if _, err := db.Exec("INSERT dbo.notes VALUES (2, N'after')"); err != nil {
		t.Fatal(err)
	}
	op, err = svc.Instances.RestoreBackup(project, name, &sqladmin.InstancesRestoreBackupRequest{
		RestoreBackupContext: &sqladmin.RestoreBackupContext{BackupRunId: id, InstanceId: name}}).Do()
	mssqlOpDone(t, svc, project, "restoreBackup", op, err)
	db = mssqlDB(t, h, svc, project, name, "sqlserver", pw, "orders")
	if got := mssqlRows(t, db); got != "1=before" {
		t.Errorf("rows after the restore: %q, want 1=before", got)
	}

	op, err = svc.Instances.RestoreBackup(project, twin, &sqladmin.InstancesRestoreBackupRequest{
		RestoreBackupContext: &sqladmin.RestoreBackupContext{BackupRunId: id, InstanceId: name}}).Do()
	mssqlOpDone(t, svc, project, "restoreBackup into "+twin, op, err)
	if got := mssqlRows(t, mssqlDB(t, h, svc, project, twin, "app", appPW, "orders")); got != "1=before" {
		t.Errorf("rows in %s as app: %q, want 1=before", twin, got)
	}

	_, err = svc.Instances.RestoreBackup(project, std, &sqladmin.InstancesRestoreBackupRequest{
		RestoreBackupContext: &sqladmin.RestoreBackupContext{BackupRunId: id, InstanceId: name}}).Do()
	if err == nil || !strings.Contains(err.Error(), "400") {
		t.Errorf("an EXPRESS physical backup into a STANDARD instance: %v, want 400", err)
	}
}
