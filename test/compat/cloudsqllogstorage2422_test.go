//go:build compat

package compat

import (
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// logStorageCases are a PostgreSQL and a MySQL case, for the services
// served.
func logStorageCases(prefix string) []sqlBackupCase {
	suffix := fmt.Sprint(time.Now().UnixNano() % 1e6)
	var cases []sqlBackupCase
	if os.Getenv(EnvCloudSQL) != "" {
		cases = append(cases, sqlBackupCase{name: "postgres", version: "POSTGRES_17", instance: prefix + "-pg-" + suffix, created: true,
			table: "logs_rows", dsn: func(_, conn string) string {
				return fmt.Sprintf("host=%s user=postgres password=%s dbname=postgres sslmode=disable", conn, pgRootPassword)
			}, register: pgRegister})
	}
	if os.Getenv(EnvMySQL) != "" {
		cases = append(cases, sqlBackupCase{name: "mysql", version: "MYSQL_8_4", instance: prefix + "-my-" + suffix, created: true,
			table: "logs.logs_rows", setup: "CREATE DATABASE IF NOT EXISTS logs", dsn: func(drv, conn string) string {
				return fmt.Sprintf("root:Root-pass1@%s(%s)/mysql", drv, conn)
			}, register: mysqlRegister})
	}
	return cases
}

// wantSQL400 checks err is a 400 whose message holds want.
func wantSQL400(t *testing.T, what string, err error, want string) {
	t.Helper()
	wantHTTP(t, what, err, http.StatusBadRequest)
	if err != nil && !strings.Contains(err.Error(), want) {
		t.Errorf("%s: %v, want %q", what, err, want)
	}
}

// TestCloudSQLLogsToStorage (#2422): instances.patch with
// switchTransactionLogsToCloudStorageEnabled, through the official Go
// client, on an Enterprise edition (an Enterprise Plus instance is
// CLOUD_STORAGE from the start, #2550) PostgreSQL instance with pointInTimeRecoveryEnabled and a
// MySQL one with binaryLogEnabled: refused with another update in the same
// request, then taken; transactionalLogStorageState moves from DISK to
// SWITCHING_TO_CLOUD_STORAGE, a second switch is refused; rows written
// before and after the switch, then a clone to a time between two writes
// replays the log from the backup store and holds only the earlier rows;
// once the retention clock passes transactionLogRetentionDays the state
// is SWITCHED_TO_CLOUD_STORAGE and a switch is refused again. An instance
// without the log is refused in Google's words.
// covers: sql.instances.patch, sql.instances.clone, sql.instances.get, sql.instances.insert, sql.operations.get
func TestCloudSQLLogsToStorage(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" && os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql or cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	for _, c := range logStorageCases("logs") {
		t.Run(c.name, func(t *testing.T) {
			h := h.For(t)
			pg := strings.HasPrefix(c.version, "POSTGRES_")
			bc := &sqladmin.BackupConfiguration{Enabled: true, StartTime: "03:00", TransactionLogRetentionDays: 2}
			if pg {
				bc.PointInTimeRecoveryEnabled = true
			} else {
				bc.BinaryLogEnabled = true
			}
			op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: c.instance, DatabaseVersion: c.version,
				RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", Edition: "ENTERPRISE",
					BackupConfiguration: bc}}).Do()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if d, err := svc.Instances.Delete(project, c.instance).Do(); err == nil {
					waitSQLOp(t, svc, project, d)
				}
			}()
			waitSQLOp(t, svc, project, op)
			state := func() string {
				t.Helper()
				in, err := svc.Instances.Get(project, c.instance).Do()
				if err != nil {
					t.Fatal(err)
				}
				return in.Settings.BackupConfiguration.TransactionalLogStorageState
			}
			if got := state(); got != "DISK" {
				t.Errorf("transactionalLogStorageState: %q, want DISK", got)
			}
			waitRecoverable(t, svc, project, c.instance)
			conn := project + ":us-central1:" + c.instance
			var stmts []string
			if c.setup != "" {
				stmts = append(stmts, c.setup)
			}
			stmts = append(stmts, "CREATE TABLE "+c.table+" (id INT PRIMARY KEY, name VARCHAR(20))", "INSERT INTO "+c.table+" VALUES (1, 'a')")
			sqlBackupRows(t, h, c, conn, stmts...)

			_, err = svc.Instances.Patch(project, c.instance, &sqladmin.DatabaseInstance{SwitchTransactionLogsToCloudStorageEnabled: true,
				Settings: &sqladmin.Settings{UserLabels: map[string]string{"k": "v"}}}).Do()
			wantSQL400(t, "the switch with another update", err, "in the same request")
			op, err = svc.Instances.Patch(project, c.instance, &sqladmin.DatabaseInstance{SwitchTransactionLogsToCloudStorageEnabled: true}).Do()
			if err != nil {
				t.Fatal(err)
			}
			waitSQLOp(t, svc, project, op)
			if op, err = svc.Operations.Get(project, op.Name).Do(); err != nil || op.Error != nil {
				t.Fatalf("the switch's operation: %v %+v", err, op.Error)
			}
			if got := state(); got != "SWITCHING_TO_CLOUD_STORAGE" {
				t.Errorf("transactionalLogStorageState after the switch: %q, want SWITCHING_TO_CLOUD_STORAGE", got)
			}
			_, err = svc.Instances.Patch(project, c.instance, &sqladmin.DatabaseInstance{SwitchTransactionLogsToCloudStorageEnabled: true}).Do()
			wantSQL400(t, "a second switch", err, "The instance is already switching transaction logs used for PITR from disk to Cloud Storage.")

			sqlBackupRows(t, h, c, conn, "INSERT INTO "+c.table+" VALUES (2, 'b')")
			at := sqlServerTime(t, h, c, conn)
			sqlBackupRows(t, h, c, conn, "UPDATE "+c.table+" SET name = 'z' WHERE id = 1", "INSERT INTO "+c.table+" VALUES (3, 'c')")
			clone := c.instance + "-pit"
			op, err = svc.Instances.Clone(project, c.instance, &sqladmin.InstancesCloneRequest{CloneContext: &sqladmin.CloneContext{
				DestinationInstanceName: clone, PointInTime: at.Format(time.RFC3339Nano)}}).Do()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if d, err := svc.Instances.Delete(project, clone).Do(); err == nil {
					waitSQLOp(t, svc, project, d)
				}
			}()
			waitSQLOp(t, svc, project, op)
			if op, err = svc.Operations.Get(project, op.Name).Do(); err != nil || op.Error != nil {
				t.Fatalf("the clone's operation: %v %+v", err, op.Error)
			}
			want := []string{"1=a", "2=b"}
			if rows := sqlBackupRows(t, h, c, project+":us-central1:"+clone); !reflect.DeepEqual(rows, want) {
				t.Errorf("rows in the clone at %s: %v, want %v", at.Format(time.RFC3339Nano), rows, want)
			}

			// The switch completes once the retention window has passed it.
			advanceSQLClock(t, h, 2*24*time.Hour+time.Second)
			if got := state(); got != "SWITCHED_TO_CLOUD_STORAGE" {
				t.Errorf("transactionalLogStorageState after the retention window: %q, want SWITCHED_TO_CLOUD_STORAGE", got)
			}
			_, err = svc.Instances.Patch(project, c.instance, &sqladmin.DatabaseInstance{SwitchTransactionLogsToCloudStorageEnabled: true}).Do()
			wantSQL400(t, "a switch once switched", err, "This instance is already storing transaction logs used for PITR in Cloud Storage")

			// The clone is a new server, whose log is on its own volume.
			if in, err := svc.Instances.Get(project, clone).Do(); err != nil || in.Settings.BackupConfiguration.TransactionalLogStorageState != "DISK" {
				t.Errorf("the clone's transactionalLogStorageState: %v %+v", err, in)
			}
			// An instance without the log has nothing to switch.
			off := &sqladmin.BackupConfiguration{Enabled: true, NullFields: []string{"PointInTimeRecoveryEnabled", "BinaryLogEnabled"}}
			op, err = svc.Instances.Patch(project, clone, &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{BackupConfiguration: off}}).Do()
			if err != nil {
				t.Fatal(err)
			}
			waitSQLOp(t, svc, project, op)
			_, err = svc.Instances.Patch(project, clone, &sqladmin.DatabaseInstance{SwitchTransactionLogsToCloudStorageEnabled: true}).Do()
			eng := "MySQL"
			if pg {
				eng = "PostgreSQL"
			}
			wantSQL400(t, "a switch without the log", err, eng+" transactional logging is not enabled on this instance.")
		})
	}
}

// TestGcloudSQLLogsToStorage (#2422): `gcloud sql instances patch
// --switch-transaction-logs-to-cloud-storage` on a PostgreSQL instance
// made with --enable-point-in-time-recovery and a MySQL one with
// --enable-bin-log, `gcloud sql instances describe` reading the state,
// then `gcloud sql instances clone --point-in-time` between two writes:
// the clone, replayed from the backup store, holds only the first row.
// Through the configuration `cloudburrow gcloud-setup` writes, with
// egress to Google blocked.
// covers: sql.instances.insert, sql.instances.patch, sql.instances.get, sql.instances.clone, sql.instances.delete, sql.operations.get
func TestGcloudSQLLogsToStorage(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" && os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql or cloudsql-mysql")
	}
	g := newGcloudSession(t, h)
	svc := sqlAdminService(t, h)
	for _, c := range logStorageCases("glogs") {
		t.Run(c.name, func(t *testing.T) {
			h := h.For(t)
			src, clone := c.instance, c.instance+"-cl"
			log := "--enable-point-in-time-recovery"
			if !strings.HasPrefix(c.version, "POSTGRES_") {
				log = "--enable-bin-log"
			}
			g.must("sql", "instances", "create", src, "--project", g.project, "--database-version="+c.version,
				"--tier=db-custom-1-3840", "--edition=enterprise", "--region=us-central1", "--backup", log, "--root-password=Root-pass1", "--quiet")
			defer g.run(nil, "sql", "instances", "delete", src, "--project", g.project, "--quiet")
			waitRecoverable(t, svc, g.project, src)
			conn := g.project + ":us-central1:" + src
			var stmts []string
			if c.setup != "" {
				stmts = append(stmts, c.setup)
			}
			stmts = append(stmts, "CREATE TABLE "+c.table+" (id INT PRIMARY KEY, name VARCHAR(20))", "INSERT INTO "+c.table+" VALUES (1, 'a')")
			sqlBackupRows(t, h, c, conn, stmts...)
			g.must("sql", "instances", "patch", src, "--project", g.project, "--switch-transaction-logs-to-cloud-storage", "--quiet")
			if got := strings.TrimSpace(g.must("sql", "instances", "describe", src, "--project", g.project,
				"--format=value(settings.backupConfiguration.transactionalLogStorageState)")); got != "SWITCHING_TO_CLOUD_STORAGE" {
				t.Errorf("gcloud describe's transactionalLogStorageState: %q, want SWITCHING_TO_CLOUD_STORAGE", got)
			}
			at := sqlServerTime(t, h, c, conn)
			sqlBackupRows(t, h, c, conn, "INSERT INTO "+c.table+" VALUES (2, 'b')")
			g.must("sql", "instances", "clone", src, clone, "--project", g.project, "--point-in-time", at.Format(time.RFC3339Nano), "--quiet")
			defer g.run(nil, "sql", "instances", "delete", clone, "--project", g.project, "--quiet")
			if rows := sqlBackupRows(t, h, c, g.project+":us-central1:"+clone); !reflect.DeepEqual(rows, []string{"1=a"}) {
				t.Errorf("rows in the gcloud clone at %s: %v, want [1=a]", at.Format(time.RFC3339Nano), rows)
			}
		})
	}
}
