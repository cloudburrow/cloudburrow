//go:build compat

package compat

import (
	"context"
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

// mysqlBinaryLogs is the server's binary logs, as SHOW BINARY LOGS lists
// them, through the official connector.
func mysqlBinaryLogs(t *testing.T, h *Harness, c sqlBackupCase, conn string) []string {
	t.Helper()
	drv := fmt.Sprintf("cloudsql-binlogs-%d", time.Now().UnixNano())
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
	ctx, cancel := context.WithTimeout(h.Context(), time.Minute)
	defer cancel()
	rows, err := db.QueryContext(ctx, "SHOW BINARY LOGS")
	if err != nil {
		t.Fatalf("SHOW BINARY LOGS: %v", err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		vals := make([]any, len(cols))
		var name string
		vals[0] = &name
		for i := 1; i < len(cols); i++ {
			vals[i] = new(sql.RawBytes)
		}
		if err := rows.Scan(vals...); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return names
}

// TestCloudSQLPITRFromStore (#2478): once a MySQL instance's transaction
// log is switched to Cloud Storage, "Cloud SQL uses transaction logs from
// Cloud Storage for PITR" and keeps its disk copies only "for replication
// purposes" (configure-pitr). Through the official Go client and the
// official connector: an instance with binaryLogEnabled, switched with
// switchTransactionLogsToCloudStorageEnabled; rows written; a backup run
// (whose base ships the closed binary logs); then the server's own binary
// logs purged (PURGE BINARY LOGS, as binlog_expire_logs_seconds would), so
// the first base's file is on no disk; a clone to a time between two
// writes replays the backup store's copies and holds exactly the rows
// committed by then. On MySQL 8.0 and 8.4, Enterprise edition.
// covers: sql.instances.insert, sql.instances.patch, sql.instances.clone, sql.backupRuns.insert, sql.instances.get, sql.operations.get
func TestCloudSQLPITRFromStore(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	var base sqlBackupCase
	for _, lc := range logStorageCases("pitrst") {
		if lc.name == "mysql" {
			base = lc
		}
	}
	for _, version := range []string{"MYSQL_8_0", "MYSQL_8_4"} {
		c := base
		c.version, c.instance = version, base.instance+"-"+strings.ToLower(strings.TrimPrefix(version, "MYSQL_"))
		c.instance = strings.ReplaceAll(c.instance, "_", "")
		t.Run(version, func(t *testing.T) { pitrFromStore(t, h.For(t), svc, project, c) })
	}
}

// TestCloudSQLPITRFromStoreLegacy2550 (#2550) is TestCloudSQLPITRFromStore
// on MySQL 5.7 and 5.6, which configure-pitr's switch does not leave out
// (it refuses only SQL Server, a replica, an instance without the log and
// one already switched or switching; read 2026-12-12). MySQL 5.7's clone
// applies the store's copies on a replication channel of its own, with
// its repositories in tables; MySQL 5.6 has no channels, so its clone's
// default channel takes them as its relay log. Through the official Go
// client and connector, where the cluster's node runs the linux/amd64-only
// mysql:5.7 and mysql:5.6 images; on a node that cannot, the insert is 501
// and the version skips.
// covers: sql.instances.insert, sql.instances.patch, sql.instances.clone, sql.backupRuns.insert, sql.instances.get, sql.operations.get
func TestCloudSQLPITRFromStoreLegacy2550(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	var base sqlBackupCase
	for _, lc := range logStorageCases("pitrlg") {
		if lc.name == "mysql" {
			base = lc
		}
	}
	for _, version := range []string{"MYSQL_5_7", "MYSQL_5_6"} {
		c := base
		c.version, c.instance = version, base.instance+"-"+strings.ReplaceAll(strings.ToLower(strings.TrimPrefix(version, "MYSQL_")), "_", "")
		t.Run(version, func(t *testing.T) { pitrFromStore(t, h.For(t), svc, project, c) })
	}
}

func pitrFromStore(t *testing.T, h *Harness, svc *sqladmin.Service, project string, c sqlBackupCase) {
	// An Enterprise edition instance, as db-custom tiers are: MySQL 8.4's
	// default edition is Enterprise Plus, and "All Cloud SQL Enterprise
	// Plus edition instances store their binary logs used for PITR in
	// Cloud Storage" from creation (#2550), so there the switch is refused
	// as already done.
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: c.instance, DatabaseVersion: c.version,
		RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", Edition: "ENTERPRISE",
			BackupConfiguration: &sqladmin.BackupConfiguration{Enabled: true, StartTime: "03:00", BinaryLogEnabled: true, TransactionLogRetentionDays: 2}}}).Do()
	if err != nil && (c.version == "MYSQL_5_7" || c.version == "MYSQL_5_6") {
		wantHTTP(t, "insert "+c.version, err, http.StatusNotImplemented)
		if !strings.Contains(err.Error(), "linux/amd64 only") {
			t.Errorf("the 501 does not say why: %v", err)
		}
		t.Skipf("this cluster's node does not run linux/amd64 images: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if d, err := svc.Instances.Delete(project, c.instance).Do(); err == nil {
			waitSQLOp(t, svc, project, d)
		}
	}()
	waitSQLOp(t, svc, project, op)
	waitRecoverable(t, svc, project, c.instance)
	conn := project + ":us-central1:" + c.instance
	first := mysqlBinaryLogs(t, h, c, conn)
	sqlBackupRows(t, h, c, conn, c.setup, "CREATE TABLE "+c.table+" (id INT PRIMARY KEY, name VARCHAR(20))", "INSERT INTO "+c.table+" VALUES (1, 'a')")

	op, err = svc.Instances.Patch(project, c.instance, &sqladmin.DatabaseInstance{SwitchTransactionLogsToCloudStorageEnabled: true}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, project, op)
	if op, err = svc.Operations.Get(project, op.Name).Do(); err != nil || op.Error != nil {
		t.Fatalf("the switch's operation: %v %+v", err, op.Error)
	}
	sqlBackupRows(t, h, c, conn, "INSERT INTO "+c.table+" VALUES (2, 'b')")
	at := sqlServerTime(t, h, c, conn)
	if c.version == "MYSQL_5_7" || c.version == "MYSQL_5_6" {
		// Their binary log events carry the commit time in whole seconds
		// (8.0.1 added microseconds), so a transaction in at's second is
		// before at: the later writes go in a later second.
		time.Sleep(1500 * time.Millisecond)
	}
	sqlBackupRows(t, h, c, conn, "UPDATE "+c.table+" SET name = 'z' WHERE id = 1", "INSERT INTO "+c.table+" VALUES (3, 'c')", "FLUSH BINARY LOGS")

	// A backup run's base ships every closed binary log into the store.
	op, err = svc.BackupRuns.Insert(project, c.instance, &sqladmin.BackupRun{}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if op = waitSQLOpDone(t, svc, project, op); op.Error != nil {
		t.Fatalf("the backup run: %s", op.Error.Errors[0].Message)
	}
	// The disk's copies go; the store's are what a recovery has.
	sqlBackupExec(t, h, c, conn, "PURGE BINARY LOGS BEFORE NOW(6) + INTERVAL 1 SECOND")
	left := mysqlBinaryLogs(t, h, c, conn)
	// Every log the server had before the rows, the first base's among
	// them, is gone from its disk.
	if len(first) == 0 || len(left) == 0 || left[0] <= first[len(first)-1] {
		t.Fatalf("the server's binary logs: %v before, %v after the purge, want all of the first gone", first, left)
	}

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
	if op = waitSQLOpDone(t, svc, project, op); op.Error != nil {
		t.Fatalf("the clone to %s after the purge: %s", at.Format(time.RFC3339Nano), op.Error.Errors[0].Message)
	}
	want := []string{"1=a", "2=b"}
	if rows := sqlBackupRows(t, h, c, project+":us-central1:"+clone); !reflect.DeepEqual(rows, want) {
		t.Errorf("rows in the clone at %s, replayed from the store: %v, want %v", at.Format(time.RFC3339Nano), rows, want)
	}
	// The source keeps every row.
	if rows := sqlBackupRows(t, h, c, conn); !reflect.DeepEqual(rows, []string{"1=z", "2=b", "3=c"}) {
		t.Errorf("rows in the source: %v", rows)
	}
}
