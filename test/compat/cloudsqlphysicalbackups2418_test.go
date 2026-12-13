//go:build compat

package compat

import (
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLPhysicalBackups2418 (#2418): through the official Go client
// and the official connector, on the PostgreSQL and MySQL servers `up`
// runs and on created PostgreSQL and MySQL instances (whose accounts the
// copy carries; their restore swaps the data directory, #2445, and a
// restore to a new instance loads the copy),
// backupRuns.insert with backupKind PHYSICAL takes a physical copy of
// the server's data directory (pg_basebackup, MySQL's clone plugin);
// backupRuns.get and the Backups API's backups.get say PHYSICAL; the rows
// changed after it are gone after instances.restoreBackup restores it.
// covers: sql.backupRuns.insert, sql.backupRuns.get, sql.backupRuns.delete, sql.Backups.GetBackup, sql.instances.restoreBackup, sql.operations.get
func TestCloudSQLPhysicalBackups2418(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" && os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql or cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	var cases []sqlBackupCase
	if os.Getenv(EnvCloudSQL) != "" {
		cases = append(cases, sqlBackupCase{name: "up-postgres", version: "POSTGRES_17", instance: "postgres", table: "phys_rows",
			dsn: func(_, conn string) string {
				return fmt.Sprintf("host=%s user=cloudburrow password=%s dbname=cloudburrow sslmode=disable", conn, upPGPassword())
			}, register: pgRegister},
			// A created instance's lone server: the restore swaps its data
			// directory for the copy (#2445).
			sqlBackupCase{name: "created-postgres", version: "POSTGRES_17", instance: "phys-pg-" + suffix, created: true, table: "phys_rows",
				dsn: func(_, conn string) string {
					return fmt.Sprintf("host=%s user=postgres password=%s dbname=postgres sslmode=disable", conn, pgRootPassword)
				}, register: pgRegister})
	}
	if os.Getenv(EnvMySQL) != "" {
		cases = append(cases, sqlBackupCase{name: "up-mysql", version: "MYSQL_8_4", instance: "mysql", table: "phys_rows",
			dsn: func(drv, conn string) string {
				return fmt.Sprintf("cloudburrow:%s@%s(%s)/cloudburrow", os.Getenv(EnvMySQLPassword), drv, conn)
			}, register: mysqlRegister},
			sqlBackupCase{name: "created-mysql", version: "MYSQL_8_4", instance: "phys-my-" + suffix, created: true, table: "phys.phys_rows",
				setup: "CREATE DATABASE IF NOT EXISTS phys",
				dsn: func(drv, conn string) string {
					return fmt.Sprintf("root:Root-pass1@%s(%s)/mysql", drv, conn)
				}, register: mysqlRegister})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := h.For(t)
			if c.created {
				root := "Root-pass1"
				if strings.HasPrefix(c.version, "POSTGRES") {
					root = pgRootPassword
				}
				op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: c.instance, DatabaseVersion: c.version,
					RootPassword: root, Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}}).Do()
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					if d, err := svc.Instances.Delete(project, c.instance).Do(); err == nil {
						waitSQLOp(t, svc, project, d)
					}
				}()
				waitSQLOp(t, svc, project, op)
			}
			conn := project + ":us-central1:" + c.instance
			want := []string{"1=a", "2=b"}
			var setup []string
			if c.setup != "" {
				setup = append(setup, c.setup)
			}
			if got := sqlBackupRows(t, h, c, conn, append(setup, "DROP TABLE IF EXISTS "+c.table,
				"CREATE TABLE "+c.table+" (id INT PRIMARY KEY, name VARCHAR(20))",
				"INSERT INTO "+c.table+" VALUES (1, 'a'), (2, 'b')")...); !reflect.DeepEqual(got, want) {
				t.Fatalf("rows written: %v", got)
			}
			defer sqlBackupExec(t, h, c, conn, "DROP TABLE IF EXISTS "+c.table)

			op, err := svc.BackupRuns.Insert(project, c.instance, &sqladmin.BackupRun{Description: "physical", BackupKind: "PHYSICAL"}).Do()
			if err != nil {
				t.Fatal(err)
			}
			waitSQLOp(t, svc, project, op)
			list, err := svc.BackupRuns.List(project, c.instance).Do()
			if err != nil || len(list.Items) == 0 || list.Items[0].Description != "physical" {
				t.Fatalf("backupRuns.list: %v %+v", err, list)
			}
			id := list.Items[0].Id
			run, err := svc.BackupRuns.Get(project, c.instance, id).Do()
			if err != nil || run.BackupKind != "PHYSICAL" || run.Status != "SUCCESSFUL" || run.DatabaseVersion != c.version {
				t.Fatalf("backupRuns.get: %v %+v", err, run)
			}
			defer func() {
				if d, err := svc.BackupRuns.Delete(project, c.instance, id).Do(); err == nil {
					waitSQLOp(t, svc, project, d)
				}
			}()
			if b, err := svc.Backups.GetBackup(fmt.Sprintf("projects/%s/backups/%d", project, id)).Do(); err != nil || b.BackupKind != "PHYSICAL" {
				t.Errorf("backups.get: %v %+v", err, b)
			}

			if got := sqlBackupRows(t, h, c, conn, "UPDATE "+c.table+" SET name = 'z' WHERE id = 1",
				"INSERT INTO "+c.table+" VALUES (3, 'c')"); !reflect.DeepEqual(got, []string{"1=z", "2=b", "3=c"}) {
				t.Fatalf("rows changed: %v", got)
			}
			op, err = svc.Instances.RestoreBackup(project, c.instance, &sqladmin.InstancesRestoreBackupRequest{
				RestoreBackupContext: &sqladmin.RestoreBackupContext{BackupRunId: id, InstanceId: c.instance, Project: project}}).Do()
			if err != nil {
				t.Fatal(err)
			}
			waitSQLOp(t, svc, project, op)
			if got := sqlBackupRows(t, h, c, conn); !reflect.DeepEqual(got, want) {
				t.Errorf("rows after restoring the physical backup: %v, want %v", got, want)
			}
			if c.created {
				// The copy's accounts are the instance's again: root (postgres
				// on PostgreSQL) signs in (above), and users.list still has it.
				admin, other := "root", "postgres"
				if strings.HasPrefix(c.version, "POSTGRES") {
					admin, other = "postgres", "mysql"
				}
				us, err := svc.Users.List(project, c.instance).Do()
				var names []string
				if err == nil {
					for _, u := range us.Items {
						names = append(names, u.Name)
					}
				}
				if !slices.Contains(names, admin) {
					t.Errorf("users after the restore: %v %v", err, names)
				}
				// Restored to a new instance (the Backups API's backup): the
				// copy is loaded into its server, and so are its rows (#2445).
				target := c.instance + "-new"
				op, err = svc.Instances.RestoreBackup(project, target, &sqladmin.InstancesRestoreBackupRequest{
					Backup: fmt.Sprintf("projects/%s/backups/%d", project, id)}).Do()
				if err != nil {
					t.Fatalf("restore to a new instance: %v", err)
				}
				defer func() {
					if d, err := svc.Instances.Delete(project, target).Do(); err == nil {
						waitSQLOp(t, svc, project, d)
					}
				}()
				waitSQLOp(t, svc, project, op)
				if got := sqlBackupRows(t, h, c, project+":us-central1:"+target); !reflect.DeepEqual(got, want) {
					t.Errorf("rows in the new instance restored from the physical backup: %v, want %v", got, want)
				}
				// A physical backup restores only into the same version: not
				// into the other engine's server `up` runs.
				_, err = svc.Instances.RestoreBackup(project, other, &sqladmin.InstancesRestoreBackupRequest{
					RestoreBackupContext: &sqladmin.RestoreBackupContext{BackupRunId: id, InstanceId: c.instance, Project: project}}).Do()
				if err == nil || !strings.Contains(err.Error(), "400") {
					t.Errorf("restoring a %s physical backup into %s: %v, want 400", c.version, other, err)
				}
			}
		})
	}
}

// TestGcloudSQLPhysicalBackups2418 (#2418): gcloud has no flag for the
// backup kind, so `gcloud sql backups create` takes a SNAPSHOT, which
// `gcloud sql backups describe` shows; a PHYSICAL backup taken through
// the official Go client is described as PHYSICAL, and `gcloud sql
// backups restore` restores it, on the PostgreSQL server `up` runs.
// covers: sql.backupRuns.insert, sql.backupRuns.list, sql.backupRuns.get, sql.backupRuns.delete, sql.instances.restoreBackup, sql.instances.get, sql.operations.get
func TestGcloudSQLPhysicalBackups2418(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	h.Endpoint(EnvSQLAdmin)
	svc := sqlAdminService(t, h)
	c := pgConnect(t, h, "cloudburrow")
	exec := func(s string) {
		t.Helper()
		if _, err := c.Exec(h.Context(), s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	exec("DROP TABLE IF EXISTS gphys_rows")
	exec("CREATE TABLE gphys_rows (id INT PRIMARY KEY)")
	exec("INSERT INTO gphys_rows VALUES (1), (2)")
	defer func() {
		c2 := pgConnect(t, h, "cloudburrow")
		_, _ = c2.Exec(h.Context(), "DROP TABLE IF EXISTS gphys_rows")
	}()
	g := newGcloudSession(t, h)
	p := "--project=" + h.Project()

	g.must("sql", "backups", "create", "--instance=postgres", "--description=gsnap", p)
	out := g.must("sql", "backups", "list", "--instance=postgres", p, "--format=value(id,description)")
	snap := ""
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[1] == "gsnap" {
			snap = f[0]
			break
		}
	}
	if snap == "" {
		t.Fatalf("sql backups list: %q", out)
	}
	defer g.must("sql", "backups", "delete", snap, "--instance=postgres", p, "--quiet")
	if got := strings.TrimSpace(g.must("sql", "backups", "describe", snap, "--instance=postgres", p, "--format=value(backupKind)")); got != "SNAPSHOT" {
		t.Errorf("gcloud's backup's backupKind: %q, want SNAPSHOT", got)
	}

	op, err := svc.BackupRuns.Insert(h.Project(), "postgres", &sqladmin.BackupRun{Description: "gphys", BackupKind: "PHYSICAL"}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, h.Project(), op)
	out = g.must("sql", "backups", "list", "--instance=postgres", p, "--format=value(id,description)")
	phys := ""
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[1] == "gphys" {
			phys = f[0]
			break
		}
	}
	if phys == "" {
		t.Fatalf("sql backups list: %q", out)
	}
	defer g.must("sql", "backups", "delete", phys, "--instance=postgres", p, "--quiet")
	if got := strings.TrimSpace(g.must("sql", "backups", "describe", phys, "--instance=postgres", p, "--format=value(backupKind)")); got != "PHYSICAL" {
		t.Errorf("the physical backup's backupKind: %q, want PHYSICAL", got)
	}

	exec("INSERT INTO gphys_rows VALUES (3)")
	g.must("sql", "backups", "restore", phys, "--restore-instance=postgres", p, "--quiet")
	c3 := pgConnect(t, h, "cloudburrow")
	var n int
	if err := c3.QueryRow(h.Context(), "SELECT count(*) FROM gphys_rows").Scan(&n); err != nil || n != 2 {
		t.Errorf("rows after gcloud's restore of the physical backup: %d, %v, want 2", n, err)
	}
}
