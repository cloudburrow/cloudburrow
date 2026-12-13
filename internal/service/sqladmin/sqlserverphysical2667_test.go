package sqladmin

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sqladminapi "google.golang.org/api/sqladmin/v1"
)

// TestSQLServerPhysicalBackup2667: a SQL Server instance's backupRuns.insert
// with backupKind PHYSICAL (501 until #2667) is SQL Server's own physical
// backup, a copy-only BACKUP DATABASE of each user database with its
// logins. backupRuns.get and backups.get say PHYSICAL; restoreBackup
// replaces the instance's databases with the backup's, into the instance
// itself and into another instance of the same databaseVersion; a
// restore into another databaseVersion, even one a SNAPSHOT of SQL Server
// 2022 restores into (another edition), is 400.
func TestSQLServerPhysicalBackup2667(t *testing.T) {
	srv, svc, prov, _ := msBackupServer(t)
	msCreate(t, svc, msInstance("ms", "SQLSERVER_2022_STANDARD"), true)
	msCreate(t, svc, msInstance("twin", "SQLSERVER_2022_STANDARD"), true)
	msCreate(t, svc, msInstance("ent", "SQLSERVER_2022_ENTERPRISE"), true)
	ms := prov.engine("ms")
	ms.set("app", "v1")
	ms.logins = append(ms.logins, MSLogin{Name: "app", PasswordHash: "0x0200BB", SID: "0xAB"})

	op, err := svc.BackupRuns.Insert("proj", "ms", &sqladminapi.BackupRun{Description: "phys", BackupKind: "PHYSICAL"}).Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("physical backup: %s", msg)
	}
	runs, err := svc.BackupRuns.List("proj", "ms").Do()
	if err != nil || len(runs.Items) != 1 {
		t.Fatalf("backupRuns.list: %+v %v", runs, err)
	}
	id := runs.Items[0].Id
	if r := runs.Items[0]; r.BackupKind != "PHYSICAL" || r.Status != "SUCCESSFUL" || r.DatabaseVersion != "SQLSERVER_2022_STANDARD" {
		t.Errorf("the run: %+v", r)
	}
	if b, err := svc.Backups.GetBackup(fmt.Sprintf("projects/proj/backups/%d", id)).Do(); err != nil || b.BackupKind != "PHYSICAL" {
		t.Errorf("backups.get: %v %+v", err, b)
	}
	if len(ms.backups) != 1 || !ms.backups[0].CopyOnly {
		t.Errorf("BACKUP DATABASE run: %+v, want one copy-only", ms.backups)
	}
	dir := srv.backups.runDir(fmt.Sprint(id))
	if !IsPhysicalDir(dir) {
		t.Error("the backup's folder is not marked physical")
	}
	if b, err := os.ReadFile(filepath.Join(dir, physicalMarker)); err != nil || strings.TrimSpace(string(b)) != "SQLSERVER_2022_STANDARD" {
		t.Errorf("the marker: %q %v", b, err)
	}
	if left := prov.leftFiles("ms"); len(left) != 0 {
		t.Errorf("files left in the server: %v", left)
	}

	ms.set("app", "v2")
	ms.set("scratch", "x")
	op, err = svc.Instances.RestoreBackup("proj", "ms", &sqladminapi.InstancesRestoreBackupRequest{
		RestoreBackupContext: &sqladminapi.RestoreBackupContext{BackupRunId: id}}).Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("restore: %s", msg)
	}
	if v, _ := ms.db("app"); v != "v1" {
		t.Errorf("app after the restore: %q, want v1", v)
	}
	if _, ok := ms.db("scratch"); ok {
		t.Error("a database made after the backup survived its restore")
	}

	op, err = svc.Instances.RestoreBackup("proj", "twin", &sqladminapi.InstancesRestoreBackupRequest{
		RestoreBackupContext: &sqladminapi.RestoreBackupContext{BackupRunId: id, InstanceId: "ms"}}).Do()
	if msg := opErr(t, svc, op, err); msg != "" {
		t.Fatalf("restore into twin: %s", msg)
	}
	twin := prov.engine("twin")
	if v, _ := twin.db("app"); v != "v1" || len(twin.logins) != 2 || twin.logins[1].SID != "0xAB" {
		t.Errorf("twin after the restore: %v %+v", twin.dbs, twin.logins)
	}

	_, err = svc.Instances.RestoreBackup("proj", "ent", &sqladminapi.InstancesRestoreBackupRequest{
		RestoreBackupContext: &sqladminapi.RestoreBackupContext{BackupRunId: id, InstanceId: "ms"}}).Do()
	if code(err) != 400 || !strings.Contains(err.Error(), "same database version") {
		t.Errorf("a STANDARD physical backup into an ENTERPRISE instance: %v, want 400", err)
	}
}
