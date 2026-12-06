//go:build compat

package compat

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// logStorageInsert creates c's instance with its transaction log on,
// retained two days, on settings' edition and tier, and deletes it when
// the test ends.
func logStorageInsert(t *testing.T, svc *sqladmin.Service, project string, c sqlBackupCase, edition, tier string) {
	t.Helper()
	bc := &sqladmin.BackupConfiguration{Enabled: true, StartTime: "03:00", TransactionLogRetentionDays: 2}
	if strings.HasPrefix(c.version, "POSTGRES_") {
		bc.PointInTimeRecoveryEnabled = true
	} else {
		bc.BinaryLogEnabled = true
	}
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: c.instance, DatabaseVersion: c.version,
		RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: tier, Edition: edition, BackupConfiguration: bc}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if d, err := svc.Instances.Delete(project, c.instance).Do(); err == nil {
			waitSQLOp(t, svc, project, d)
		}
	})
	waitSQLOp(t, svc, project, op)
	if op, err = svc.Operations.Get(project, op.Name).Do(); err != nil || op.Error != nil {
		t.Fatalf("insert %s: %v %+v", c.instance, err, op.Error)
	}
}

// logStorageState is instance's transactionalLogStorageState.
func logStorageState(t *testing.T, svc *sqladmin.Service, project, instance string) string {
	t.Helper()
	in, err := svc.Instances.Get(project, instance).Do()
	if err != nil {
		t.Fatal(err)
	}
	if in.Settings == nil || in.Settings.BackupConfiguration == nil {
		return ""
	}
	return in.Settings.BackupConfiguration.TransactionalLogStorageState
}

// logStorageClone writes a row before and two changes after a time, clones
// c's instance to that time and checks the clone holds only the earlier
// rows; it returns the clone's name.
func logStorageClone(t *testing.T, h *Harness, svc *sqladmin.Service, project string, c sqlBackupCase) string {
	t.Helper()
	conn := project + ":us-central1:" + c.instance
	var stmts []string
	if c.setup != "" {
		stmts = append(stmts, c.setup)
	}
	stmts = append(stmts, "CREATE TABLE "+c.table+" (id INT PRIMARY KEY, name VARCHAR(20))", "INSERT INTO "+c.table+" VALUES (1, 'a')")
	sqlBackupRows(t, h, c, conn, stmts...)
	sqlBackupRows(t, h, c, conn, "INSERT INTO "+c.table+" VALUES (2, 'b')")
	at := sqlServerTime(t, h, c, conn)
	sqlBackupRows(t, h, c, conn, "UPDATE "+c.table+" SET name = 'z' WHERE id = 1", "INSERT INTO "+c.table+" VALUES (3, 'c')")
	clone := c.instance + "-pit"
	op, err := svc.Instances.Clone(project, c.instance, &sqladmin.InstancesCloneRequest{CloneContext: &sqladmin.CloneContext{
		DestinationInstanceName: clone, PointInTime: at.Format(time.RFC3339Nano)}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if d, err := svc.Instances.Delete(project, clone).Do(); err == nil {
			waitSQLOp(t, svc, project, d)
		}
	})
	waitSQLOp(t, svc, project, op)
	if op, err = svc.Operations.Get(project, op.Name).Do(); err != nil || op.Error != nil {
		t.Fatalf("the clone's operation: %v %+v", err, op.Error)
	}
	want := []string{"1=a", "2=b"}
	if rows := sqlBackupRows(t, h, c, project+":us-central1:"+clone); !reflect.DeepEqual(rows, want) {
		t.Errorf("rows in the clone at %s: %v, want %v", at.Format(time.RFC3339Nano), rows, want)
	}
	return clone
}

// TestCloudSQLLogsEnterprisePlus2550 (#2550): "All Cloud SQL Enterprise
// Plus edition instances store their binary logs [write-ahead logs] used
// for PITR in Cloud Storage": through the official Go client, a
// PostgreSQL 17 and a MySQL 8.4 Enterprise Plus instance with the log on
// is CLOUD_STORAGE from creation, with no DISK phase, and stays so past
// the retention window; the switch is refused as already storing in Cloud
// Storage; a clone to a time between two writes replays the log from the
// backup store and holds only the earlier rows, and is itself
// CLOUD_STORAGE.
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.clone, sql.instances.delete, sql.operations.get
func TestCloudSQLLogsEnterprisePlus2550(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" && os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql or cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	for _, c := range logStorageCases("plogs") {
		t.Run(c.name, func(t *testing.T) {
			h := h.For(t)
			logStorageInsert(t, svc, project, c, "ENTERPRISE_PLUS", "db-perf-optimized-N-2")
			if got := logStorageState(t, svc, project, c.instance); got != "CLOUD_STORAGE" {
				t.Errorf("transactionalLogStorageState: %q, want CLOUD_STORAGE", got)
			}
			_, err := svc.Instances.Patch(project, c.instance, &sqladmin.DatabaseInstance{SwitchTransactionLogsToCloudStorageEnabled: true}).Do()
			wantSQL400(t, "the switch", err, "This instance is already storing transaction logs used for PITR in Cloud Storage")
			waitRecoverable(t, svc, project, c.instance)
			clone := logStorageClone(t, h, svc, project, c)
			if got := logStorageState(t, svc, project, clone); got != "CLOUD_STORAGE" {
				t.Errorf("the clone's transactionalLogStorageState: %q, want CLOUD_STORAGE", got)
			}
			advanceSQLClock(t, h, 2*24*time.Hour+time.Second)
			if got := logStorageState(t, svc, project, c.instance); got != "CLOUD_STORAGE" {
				t.Errorf("transactionalLogStorageState after the retention window: %q, want CLOUD_STORAGE", got)
			}
		})
	}
}

// TestCloudSQLLogsUpgradeSwitch2550 (#2550): "If you upgrade a Cloud SQL
// Enterprise edition instance to Cloud SQL Enterprise Plus edition, then
// the upgrade process switches the log storage location to Cloud Storage
// automatically": through the official Go client, an Enterprise
// PostgreSQL 17 and MySQL 8.4 instance whose log is on DISK is patched to
// settings.edition ENTERPRISE_PLUS with an Enterprise Plus tier, as gcloud
// sql instances patch --edition=enterprise-plus sends it; it is then
// SWITCHING_TO_CLOUD_STORAGE, a switch is refused as already switching, a
// clone to a time between two writes holds only the earlier rows, and
// once the retention clock has passed transactionLogRetentionDays it is
// SWITCHED_TO_CLOUD_STORAGE. A second Enterprise instance without the log,
// upgraded, has no state until the log is turned on, then CLOUD_STORAGE.
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.clone, sql.instances.delete, sql.operations.get
func TestCloudSQLLogsUpgradeSwitch2550(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" && os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql or cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	patch := func(t *testing.T, name string, in *sqladmin.DatabaseInstance) {
		t.Helper()
		op, err := svc.Instances.Patch(project, name, in).Do()
		if err != nil {
			t.Fatalf("patch %s: %v", name, err)
		}
		waitSQLOp(t, svc, project, op)
		if op, err = svc.Operations.Get(project, op.Name).Do(); err != nil || op.Error != nil {
			t.Fatalf("patch %s: %v %+v", name, err, op.Error)
		}
	}
	upgrade := &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{Edition: "ENTERPRISE_PLUS", Tier: "db-perf-optimized-N-2"}}
	for _, c := range logStorageCases("ulogs") {
		t.Run(c.name, func(t *testing.T) {
			h := h.For(t)
			pg := strings.HasPrefix(c.version, "POSTGRES_")
			logStorageInsert(t, svc, project, c, "ENTERPRISE", "db-custom-1-3840")
			if got := logStorageState(t, svc, project, c.instance); got != "DISK" {
				t.Fatalf("transactionalLogStorageState: %q, want DISK", got)
			}
			waitRecoverable(t, svc, project, c.instance)
			patch(t, c.instance, upgrade)
			if in, err := svc.Instances.Get(project, c.instance).Do(); err != nil || in.Settings.Edition != "ENTERPRISE_PLUS" ||
				in.Settings.BackupConfiguration.TransactionalLogStorageState != "SWITCHING_TO_CLOUD_STORAGE" {
				t.Errorf("after the upgrade: %v %+v", err, in)
			}
			_, err := svc.Instances.Patch(project, c.instance, &sqladmin.DatabaseInstance{SwitchTransactionLogsToCloudStorageEnabled: true}).Do()
			wantSQL400(t, "a switch after the upgrade", err, "The instance is already switching transaction logs used for PITR from disk to Cloud Storage.")
			logStorageClone(t, h, svc, project, c)
			advanceSQLClock(t, h, 2*24*time.Hour+time.Second)
			if got := logStorageState(t, svc, project, c.instance); got != "SWITCHED_TO_CLOUD_STORAGE" {
				t.Errorf("transactionalLogStorageState after the retention window: %q, want SWITCHED_TO_CLOUD_STORAGE", got)
			}

			// Without the log there is nothing on disk to switch.
			bare := c
			bare.instance = c.instance + "-b"
			op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: bare.instance, DatabaseVersion: c.version,
				RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", Edition: "ENTERPRISE"}}).Do()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if d, err := svc.Instances.Delete(project, bare.instance).Do(); err == nil {
					waitSQLOp(t, svc, project, d)
				}
			})
			waitSQLOp(t, svc, project, op)
			patch(t, bare.instance, upgrade)
			if got := logStorageState(t, svc, project, bare.instance); got != "" {
				t.Errorf("an upgraded instance without the log: %q, want unset", got)
			}
			on := &sqladmin.BackupConfiguration{Enabled: true, StartTime: "03:00"}
			if pg {
				on.PointInTimeRecoveryEnabled = true
			} else {
				on.BinaryLogEnabled = true
			}
			patch(t, bare.instance, &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{BackupConfiguration: on}})
			if got := logStorageState(t, svc, project, bare.instance); got != "CLOUD_STORAGE" {
				t.Errorf("an upgraded instance with the log turned on: %q, want CLOUD_STORAGE", got)
			}
		})
	}
}

// TestCloudSQLLogsSwitchReplicaRefused2550 (#2550): the switch on a read
// replica of a MySQL 8.0 primary with binaryLogEnabled is refused with
// configure-pitr's "This command is not supported on replica instances.
// Run the command on the primary instance instead.", through the official
// Go client; the primary's state is left DISK. (SQL Server's refusal is
// TestSwitchLogsRefusals2550's, a unit test: no SQL Server instance is
// created without its user accepting Microsoft's licence.)
// covers: sql.instances.insert, sql.instances.patch, sql.instances.get, sql.instances.delete
func TestCloudSQLLogsSwitchReplicaRefused2550(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	name := "lrep-" + strings.ReplaceAll(time.Now().Format("150405.000"), ".", "")
	createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "MYSQL_8_0", RootPassword: "Root-pass1",
		Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", Edition: "ENTERPRISE",
			BackupConfiguration: &sqladmin.BackupConfiguration{Enabled: true, StartTime: "03:00", BinaryLogEnabled: true}}})
	createSQLInstance(t, svc, project, &sqladmin.DatabaseInstance{Name: name + "-r", MasterInstanceName: name,
		InstanceType: "READ_REPLICA_INSTANCE", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}})
	_, err := svc.Instances.Patch(project, name+"-r", &sqladmin.DatabaseInstance{SwitchTransactionLogsToCloudStorageEnabled: true}).Do()
	wantSQL400(t, "the switch on a replica", err, "This command is not supported on replica instances. Run the command on the primary instance instead.")
	if got := logStorageState(t, svc, project, name); got != "DISK" {
		t.Errorf("the primary's transactionalLogStorageState: %q, want DISK", got)
	}
}
