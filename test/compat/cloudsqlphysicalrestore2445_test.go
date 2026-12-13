//go:build compat

package compat

import (
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// physicalRestoreCases are the created-instance cases of #2445's
// topology tests, for each engine enabled: PostgreSQL 17 and MySQL 8.4,
// signed in through the official connector as their admin user. The
// backup configuration is what a high-availability instance needs (MySQL's
// binary log; PostgreSQL's point-in-time recovery), which a read replica's
// primary needs too.
func physicalRestoreCases(t *testing.T, prefix string) []sqlBackupCase {
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	var cases []sqlBackupCase
	if os.Getenv(EnvCloudSQL) != "" {
		cases = append(cases, sqlBackupCase{name: "postgres", version: "POSTGRES_17", instance: prefix + "-pg-" + suffix, created: true,
			table: "phys_rows", dsn: func(_, conn string) string {
				return fmt.Sprintf("host=%s user=postgres password=%s dbname=postgres sslmode=disable", conn, pgRootPassword)
			}, register: pgRegister})
	}
	if os.Getenv(EnvMySQL) != "" {
		cases = append(cases, sqlBackupCase{name: "mysql", version: "MYSQL_8_4", instance: prefix + "-my-" + suffix, created: true,
			table: "phys.phys_rows", setup: "CREATE DATABASE IF NOT EXISTS phys", dsn: func(drv, conn string) string {
				return fmt.Sprintf("root:Root-pass1@%s(%s)/mysql", drv, conn)
			}, register: mysqlRegister})
	}
	if len(cases) == 0 {
		t.Skip("needs --services cloudsql or cloudsql-mysql")
	}
	return cases
}

func physicalRestoreInstance(c sqlBackupCase, name, availability string) *sqladmin.DatabaseInstance {
	root := "Root-pass1"
	bc := &sqladmin.BackupConfiguration{Enabled: true, BinaryLogEnabled: true}
	if strings.HasPrefix(c.version, "POSTGRES") {
		root = pgRootPassword
		bc = &sqladmin.BackupConfiguration{Enabled: true, PointInTimeRecoveryEnabled: true}
	}
	return &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: c.version, RootPassword: root,
		Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", AvailabilityType: availability, BackupConfiguration: bc}}
}

// physicalBackup writes rows 1=a and 2=b, takes a PHYSICAL backup run of
// c's instance, changes the rows, and returns the run's ID.
func physicalBackup(t *testing.T, h *Harness, svc *sqladmin.Service, project string, c sqlBackupCase, conn string) int64 {
	t.Helper()
	var setup []string
	if c.setup != "" {
		setup = append(setup, c.setup)
	}
	if got := sqlBackupRows(t, h, c, conn, append(setup, "DROP TABLE IF EXISTS "+c.table,
		"CREATE TABLE "+c.table+" (id INT PRIMARY KEY, name VARCHAR(20))",
		"INSERT INTO "+c.table+" VALUES (1, 'a'), (2, 'b')")...); !reflect.DeepEqual(got, []string{"1=a", "2=b"}) {
		t.Fatalf("rows written: %v", got)
	}
	op, err := svc.BackupRuns.Insert(project, c.instance, &sqladmin.BackupRun{Description: "physical-2445", BackupKind: "PHYSICAL"}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, project, op)
	list, err := svc.BackupRuns.List(project, c.instance).Do()
	if err != nil || len(list.Items) == 0 || list.Items[0].Description != "physical-2445" || list.Items[0].BackupKind != "PHYSICAL" {
		t.Fatalf("backupRuns.list: %v %+v", err, list)
	}
	if got := sqlBackupRows(t, h, c, conn, "UPDATE "+c.table+" SET name = 'z' WHERE id = 1",
		"INSERT INTO "+c.table+" VALUES (3, 'c')"); !reflect.DeepEqual(got, []string{"1=z", "2=b", "3=c"}) {
		t.Fatalf("rows changed: %v", got)
	}
	return list.Items[0].Id
}

// TestCloudSQLPhysicalRestoreHighAvailability2445 (#2445): through the
// official Go client and the official connector, a PHYSICAL backup
// restored into a high-availability (REGIONAL) PostgreSQL or MySQL
// instance swaps its primary's data directory for the copy and makes its
// standby again from the restored primary: the backup's rows read back, a
// row written after the restore commits (the primary's synchronous
// replication has its standby again), and after instances.failover the
// standby, now the primary, serves the backup's rows and that row.
// covers: sql.instances.insert, sql.backupRuns.insert, sql.backupRuns.list, sql.instances.restoreBackup, sql.instances.failover, sql.instances.get, sql.operations.get
func TestCloudSQLPhysicalRestoreHighAvailability2445(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvSQLAdmin)
	svc := sqlAdminService(t, h)
	project := h.Project()
	for _, c := range physicalRestoreCases(t, "physha") {
		t.Run(c.name, func(t *testing.T) {
			h := h.For(t)
			createSQLInstance(t, svc, project, physicalRestoreInstance(c, c.instance, "REGIONAL"))
			conn := project + ":us-central1:" + c.instance
			id := physicalBackup(t, h, svc, project, c, conn)

			op, err := svc.Instances.RestoreBackup(project, c.instance, &sqladmin.InstancesRestoreBackupRequest{
				RestoreBackupContext: &sqladmin.RestoreBackupContext{BackupRunId: id, InstanceId: c.instance, Project: project}}).Do()
			if err != nil {
				t.Fatal(err)
			}
			waitSQLOp(t, svc, project, op)
			if got := sqlBackupRows(t, h, c, conn); !reflect.DeepEqual(got, []string{"1=a", "2=b"}) {
				t.Fatalf("rows after restoring the physical backup: %v, want [1=a 2=b]", got)
			}
			if in, err := svc.Instances.Get(project, c.instance).Do(); err != nil || in.State != "RUNNABLE" ||
				in.Settings.AvailabilityType != "REGIONAL" {
				t.Fatalf("instance after the restore: %v %+v", err, in)
			}
			// A commit waits for the standby (synchronous replication): it
			// returns only if the standby was made again.
			want := []string{"1=a", "2=b", "4=d"}
			if got := sqlBackupRows(t, h, c, conn, "INSERT INTO "+c.table+" VALUES (4, 'd')"); !reflect.DeepEqual(got, want) {
				t.Fatalf("rows written after the restore: %v, want %v", got, want)
			}
			op, err = svc.Instances.Failover(project, c.instance, &sqladmin.InstancesFailoverRequest{}).Do()
			if err != nil {
				t.Fatal(err)
			}
			waitSQLOp(t, svc, project, op)
			if got := sqlBackupRows(t, h, c, conn); !reflect.DeepEqual(got, want) {
				t.Errorf("rows on the standby after a failover: %v, want %v", got, want)
			}
		})
	}
}

// TestCloudSQLPhysicalRestoreReplica2445 (#2445): "If you are restoring to
// an instance with read replicas, then you must delete all replicas and
// recreate them after the restore operation completes" (Cloud SQL's
// backup-recovery/restore, MySQL and PostgreSQL). Through the official Go
// client, a PHYSICAL backup's restore into a primary with a read replica
// is refused with 400, and so is one into the read replica; once the
// replica is deleted, the restore swaps the primary's data directory and
// its rows read back through the official connector.
// covers: sql.instances.insert, sql.instances.delete, sql.backupRuns.insert, sql.backupRuns.list, sql.instances.restoreBackup, sql.operations.get
func TestCloudSQLPhysicalRestoreReplica2445(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvSQLAdmin)
	svc := sqlAdminService(t, h)
	project := h.Project()
	for _, c := range physicalRestoreCases(t, "physrr") {
		t.Run(c.name, func(t *testing.T) {
			h := h.For(t)
			createSQLInstance(t, svc, project, physicalRestoreInstance(c, c.instance, "ZONAL"))
			replica := c.instance + "-r"
			op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: replica, MasterInstanceName: c.instance,
				DatabaseVersion: c.version, Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}}).Do()
			if err != nil {
				t.Fatal(err)
			}
			replicaGone := false
			defer func() {
				if replicaGone {
					return
				}
				if d, err := svc.Instances.Delete(project, replica).Do(); err == nil {
					waitSQLOpDone(t, svc, project, d)
				}
			}()
			waitSQLOp(t, svc, project, op)
			conn := project + ":us-central1:" + c.instance
			id := physicalBackup(t, h, svc, project, c, conn)
			req := &sqladmin.InstancesRestoreBackupRequest{
				RestoreBackupContext: &sqladmin.RestoreBackupContext{BackupRunId: id, InstanceId: c.instance, Project: project}}

			_, err = svc.Instances.RestoreBackup(project, c.instance, req).Do()
			if err == nil || !strings.Contains(err.Error(), "Error 400") || !strings.Contains(err.Error(), replica) {
				t.Errorf("restore into a primary with a read replica: %v, want 400 naming %s", err, replica)
			}
			_, err = svc.Instances.RestoreBackup(project, replica, req).Do()
			if err == nil || !strings.Contains(err.Error(), "Error 400") || !strings.Contains(err.Error(), "read replica") {
				t.Errorf("restore into the read replica: %v, want 400", err)
			}
			if got := sqlBackupRows(t, h, c, conn); !reflect.DeepEqual(got, []string{"1=z", "2=b", "3=c"}) {
				t.Fatalf("a refused restore changed the rows: %v", got)
			}

			d, err := svc.Instances.Delete(project, replica).Do()
			if err != nil {
				t.Fatal(err)
			}
			waitSQLOp(t, svc, project, d)
			replicaGone = true
			op, err = svc.Instances.RestoreBackup(project, c.instance, req).Do()
			if err != nil {
				t.Fatalf("restore once the replica is gone: %v", err)
			}
			waitSQLOp(t, svc, project, op)
			if got := sqlBackupRows(t, h, c, conn); !reflect.DeepEqual(got, []string{"1=a", "2=b"}) {
				t.Errorf("rows after the restore: %v, want [1=a 2=b]", got)
			}
		})
	}
}
