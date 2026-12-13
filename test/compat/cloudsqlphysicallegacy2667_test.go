//go:build compat

package compat

import (
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLPhysicalBackupsMySQL57_2667 and
// TestCloudSQLPhysicalBackupsMySQL56_2667 (#2667): through the official Go
// client and the official connector, a created MYSQL_5_7 (MYSQL_5_6)
// instance, which has no clone plugin, takes a backupRuns.insert with
// backupKind PHYSICAL (501 until #2667): Percona XtraBackup 2.4's prepared
// copy of its data directory. backupRuns.get and backups.get say PHYSICAL
// and the run's databaseVersion; the rows changed after it are gone after
// instances.restoreBackup restores it into the instance (a swap of the
// server's data directory), the instance's root still signs in and
// users.list still has a user made before the backup; restored to a new
// instance (restoreBackup with the Backups API's backup), the new instance
// has the backup's rows and version; a restore into an instance of
// another databaseVersion (the MYSQL_8_4 server `up` runs) is 400. It
// skips where the node runs no linux/amd64 binaries, as the instance's
// insert is 501 there.
// covers: sql.instances.insert, sql.instances.get, sql.instances.delete, sql.users.insert, sql.users.list, sql.backupRuns.insert, sql.backupRuns.list, sql.backupRuns.get, sql.backupRuns.delete, sql.Backups.GetBackup, sql.instances.restoreBackup, sql.operations.get
func TestCloudSQLPhysicalBackupsMySQL57_2667(t *testing.T) {
	testLegacyPhysicalBackup(t, "MYSQL_5_7", "5.7.44")
}

// covers: sql.instances.insert, sql.instances.get, sql.instances.delete, sql.users.insert, sql.users.list, sql.backupRuns.insert, sql.backupRuns.list, sql.backupRuns.get, sql.backupRuns.delete, sql.Backups.GetBackup, sql.instances.restoreBackup, sql.operations.get
func TestCloudSQLPhysicalBackupsMySQL56_2667(t *testing.T) {
	testLegacyPhysicalBackup(t, "MYSQL_5_6", "5.6.51")
}

func testLegacyPhysicalBackup(t *testing.T, version, release string) {
	h := New(t)
	if os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	name := fmt.Sprintf("phys-%s-%d", strings.ReplaceAll(strings.ToLower(version), "_", ""), time.Now().UnixNano()%1e6)
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: version, RootPassword: "Root-pass1",
		Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}}).Do()
	if err != nil {
		wantHTTP(t, "insert "+version, err, http.StatusNotImplemented)
		t.Skipf("this cluster's node does not run linux/amd64 images: %v", err)
	}
	t.Cleanup(func() {
		if d, err := svc.Instances.Delete(project, name).Do(); err == nil {
			waitSQLOpDone(t, svc, project, d)
		}
	})
	if op = waitSQLOpDone(t, svc, project, op); op.Error != nil {
		t.Fatalf("create %s: %+v", name, op.Error.Errors[0])
	}
	uop, err := svc.Users.Insert(project, name, &sqladmin.User{Name: "physuser", Password: "Phys-pass1", Host: "%"}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOpDone(t, svc, project, uop)

	c := sqlBackupCase{name: version, version: version, instance: name, created: true, table: "phys.phys_rows",
		dsn: func(drv, conn string) string {
			return fmt.Sprintf("root:Root-pass1@%s(%s)/mysql", drv, conn)
		}, register: mysqlRegister}
	conn := project + ":us-central1:" + name
	want := []string{"1=a", "2=b"}
	if got := sqlBackupRows(t, h, c, conn, "CREATE DATABASE IF NOT EXISTS phys",
		"CREATE TABLE phys.phys_rows (id INT PRIMARY KEY, name VARCHAR(20)) ENGINE=InnoDB",
		"INSERT INTO phys.phys_rows VALUES (1, 'a'), (2, 'b')"); !reflect.DeepEqual(got, want) {
		t.Fatalf("rows written: %v", got)
	}

	start := time.Now()
	op, err = svc.BackupRuns.Insert(project, name, &sqladmin.BackupRun{Description: "physical", BackupKind: "PHYSICAL"}).Do()
	if err != nil {
		t.Fatalf("a PHYSICAL backup of %s: %v", version, err)
	}
	if op = waitSQLOpDone(t, svc, project, op); op.Error != nil {
		t.Fatalf("the PHYSICAL backup: %+v", op.Error.Errors[0])
	}
	t.Logf("the physical backup took %s", time.Since(start).Round(time.Second))
	list, err := svc.BackupRuns.List(project, name).Do()
	if err != nil || len(list.Items) == 0 || list.Items[0].Description != "physical" {
		t.Fatalf("backupRuns.list: %v %+v", err, list)
	}
	id := list.Items[0].Id
	run, err := svc.BackupRuns.Get(project, name, id).Do()
	if err != nil || run.BackupKind != "PHYSICAL" || run.Status != "SUCCESSFUL" || run.DatabaseVersion != version {
		t.Fatalf("backupRuns.get: %v %+v", err, run)
	}
	defer func() {
		if d, err := svc.BackupRuns.Delete(project, name, id).Do(); err == nil {
			waitSQLOpDone(t, svc, project, d)
		}
	}()
	if b, err := svc.Backups.GetBackup(fmt.Sprintf("projects/%s/backups/%d", project, id)).Do(); err != nil || b.BackupKind != "PHYSICAL" ||
		b.DatabaseVersion != version {
		t.Errorf("backups.get: %v %+v", err, b)
	}

	if got := sqlBackupRows(t, h, c, conn, "UPDATE phys.phys_rows SET name = 'z' WHERE id = 1",
		"INSERT INTO phys.phys_rows VALUES (3, 'c')"); !reflect.DeepEqual(got, []string{"1=z", "2=b", "3=c"}) {
		t.Fatalf("rows changed: %v", got)
	}
	start = time.Now()
	op, err = svc.Instances.RestoreBackup(project, name, &sqladmin.InstancesRestoreBackupRequest{
		RestoreBackupContext: &sqladmin.RestoreBackupContext{BackupRunId: id, InstanceId: name, Project: project}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if op = waitSQLOpDone(t, svc, project, op); op.Error != nil {
		t.Fatalf("restore into %s: %+v", name, op.Error.Errors[0])
	}
	t.Logf("the restore into the instance took %s", time.Since(start).Round(time.Second))
	if got := sqlBackupRows(t, h, c, conn); !reflect.DeepEqual(got, want) {
		t.Errorf("rows after restoring the physical backup: %v, want %v", got, want)
	}
	if got := legacyVersion(t, h, c, conn); !strings.HasPrefix(got, release) {
		t.Errorf("version() after the restore: %q, want %s", got, release)
	}
	us, err := svc.Users.List(project, name).Do()
	found := false
	if err == nil {
		for _, u := range us.Items {
			found = found || u.Name == "physuser"
		}
	}
	if !found {
		t.Errorf("users.list after the restore has no physuser: %v %+v", err, us)
	}

	// Restored to a new instance (the Backups API's backup).
	target := name + "-new"
	start = time.Now()
	op, err = svc.Instances.RestoreBackup(project, target, &sqladmin.InstancesRestoreBackupRequest{
		Backup: fmt.Sprintf("projects/%s/backups/%d", project, id)}).Do()
	if err != nil {
		t.Fatalf("restore to a new instance: %v", err)
	}
	t.Cleanup(func() {
		if d, err := svc.Instances.Delete(project, target).Do(); err == nil {
			waitSQLOpDone(t, svc, project, d)
		}
	})
	if op = waitSQLOpDone(t, svc, project, op); op.Error != nil {
		t.Fatalf("restore to %s: %+v", target, op.Error.Errors[0])
	}
	t.Logf("the restore to a new instance took %s", time.Since(start).Round(time.Second))
	if got, err := svc.Instances.Get(project, target).Do(); err != nil || got.DatabaseVersion != version {
		t.Errorf("the new instance: %v %+v", err, got)
	}
	tconn := project + ":us-central1:" + target
	if got := sqlBackupRows(t, h, c, tconn); !reflect.DeepEqual(got, want) {
		t.Errorf("rows in the new instance restored from the physical backup: %v, want %v", got, want)
	}

	// Only into the same databaseVersion: not into the MYSQL_8_4 server
	// `up` runs.
	_, err = svc.Instances.RestoreBackup(project, "mysql", &sqladmin.InstancesRestoreBackupRequest{
		RestoreBackupContext: &sqladmin.RestoreBackupContext{BackupRunId: id, InstanceId: name, Project: project}}).Do()
	if err == nil || !strings.Contains(err.Error(), "400") {
		t.Errorf("restoring a %s physical backup into the MYSQL_8_4 server: %v, want 400", version, err)
	}
}

// legacyVersion is SELECT version() on conn, through the connector.
func legacyVersion(t *testing.T, h *Harness, c sqlBackupCase, conn string) string {
	t.Helper()
	drv := fmt.Sprintf("cloudsql-phv-%d", time.Now().UnixNano())
	cleanup, err := c.register(drv, connectorOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	db, err := sql.Open(drv, c.dsn(drv, conn))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v string
	if err := db.QueryRow("SELECT version()").Scan(&v); err != nil {
		t.Errorf("SELECT version(): %v", err)
	}
	return v
}
