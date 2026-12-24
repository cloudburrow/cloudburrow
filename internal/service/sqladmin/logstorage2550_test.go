package sqladmin

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"

	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
)

// TestEnterprisePlusLogStorage2550 (#2550): an Enterprise Plus instance
// stores its point-in-time recovery log in Cloud Storage from the start
// (CLOUD_STORAGE, no DISK phase), and its log is shipped to the store; an
// upgrade from Enterprise switches a log on disk to Cloud Storage
// automatically (SWITCHING_TO_CLOUD_STORAGE, then SWITCHED_TO_CLOUD_STORAGE
// once the retention window has passed), and an instance without the log
// becomes CLOUD_STORAGE, which it keeps once the log is turned on and
// after a downgrade.
func TestEnterprisePlusLogStorage2550(t *testing.T) {
	dir := t.TempDir()
	srv := NewServer("", newFake())
	srv.EnableInstanceWrites(newFakeProv(), filepath.Join(dir, "instances.json"))
	d := &shipFake{pitrFake: &pitrFake{fakeDumper: &fakeDumper{data: map[string]string{}}}}
	if err := srv.EnableBackups(d, filepath.Join(dir, "backups"), false); err != nil {
		t.Fatal(err)
	}
	ts := serve(t, srv)
	svc, err := sqladmin.NewService(context.Background(), option.WithEndpoint(ts.URL+"/"), apiauthtest.REST())
	if err != nil {
		t.Fatal(err)
	}
	create := func(in *sqladmin.DatabaseInstance) {
		t.Helper()
		op, err := svc.Instances.Insert("proj", in).Do()
		if err != nil {
			t.Fatalf("insert %s: %v", in.Name, err)
		}
		if got := wait(t, svc, "proj", op); got.Error != nil {
			t.Fatalf("insert %s: %+v", in.Name, got.Error)
		}
	}
	patch := func(name string, in *sqladmin.DatabaseInstance) {
		t.Helper()
		op, err := svc.Instances.Patch("proj", name, in).Do()
		if err != nil {
			t.Fatalf("patch %s: %v", name, err)
		}
		if got := wait(t, svc, "proj", op); got.Error != nil {
			t.Fatalf("patch %s: %+v", name, got.Error)
		}
	}
	state := func(name string) string {
		t.Helper()
		in, err := svc.Instances.Get("proj", name).Do()
		if err != nil {
			t.Fatal(err)
		}
		return in.Settings.BackupConfiguration.TransactionalLogStorageState
	}
	pitrOn := func(days int64) *sqladmin.BackupConfiguration {
		return &sqladmin.BackupConfiguration{Enabled: true, PointInTimeRecoveryEnabled: true, TransactionLogRetentionDays: days}
	}

	// Created on Enterprise Plus, by POSTGRES_17's default edition and by
	// settings.edition: CLOUD_STORAGE, and the switch has nothing to do.
	create(&sqladmin.DatabaseInstance{Name: "plus", DatabaseVersion: "POSTGRES_17", Settings: &sqladmin.Settings{
		Tier: "db-perf-optimized-N-2", BackupConfiguration: pitrOn(2)}})
	create(&sqladmin.DatabaseInstance{Name: "plus15", DatabaseVersion: "POSTGRES_15", Settings: &sqladmin.Settings{
		Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS", BackupConfiguration: pitrOn(2)}})
	for _, n := range []string{"plus", "plus15"} {
		if got := state(n); got != logStorageCloud {
			t.Errorf("%s: state %q, want %s", n, got, logStorageCloud)
		}
		_, err := svc.Instances.Patch("proj", n, &sqladmin.DatabaseInstance{SwitchTransactionLogsToCloudStorageEnabled: true}).Do()
		if err == nil || !strings.Contains(err.Error(), "This instance is already storing transaction logs used for PITR in Cloud Storage") {
			t.Errorf("%s: the switch: %v, want already storing", n, err)
		}
	}
	// Its log is shipped into the store, as a switched instance's.
	store := filepath.Join(dir, "backups", "transaction-logs", "plus")
	if e := srv.engine("plus"); e == nil || srv.target(e).LogStore != store {
		t.Errorf("plus's recovery target's store: %+v", e)
	}
	before := len(d.ships())
	op, err := svc.BackupRuns.Insert("proj", "plus", &sqladmin.BackupRun{}).Do()
	if err != nil {
		t.Fatal(err)
	}
	wait(t, svc, "proj", op)
	if len(d.ships()) <= before {
		t.Error("a backup of an Enterprise Plus instance shipped nothing")
	}
	// The retention clock leaves it CLOUD_STORAGE.
	if _, err := srv.Advance(3 * 24 * time.Hour); err != nil {
		t.Fatal(err)
	}
	if got := state("plus"); got != logStorageCloud {
		t.Errorf("plus after the retention window: %q, want %s", got, logStorageCloud)
	}

	// Enterprise with the log on disk, upgraded: the switch, automatically.
	create(&sqladmin.DatabaseInstance{Name: "ent", DatabaseVersion: "POSTGRES_17", Settings: &sqladmin.Settings{
		Tier: "db-custom-1-3840", Edition: "ENTERPRISE", BackupConfiguration: pitrOn(2)}})
	if got := state("ent"); got != logStorageDisk {
		t.Fatalf("ent: state %q, want DISK", got)
	}
	// Another patch leaves it on disk.
	patch("ent", &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{UserLabels: map[string]string{"a": "b"}}})
	if got := state("ent"); got != logStorageDisk {
		t.Fatalf("ent after a patch: %q, want DISK", got)
	}
	patch("ent", &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{Edition: "ENTERPRISE_PLUS", Tier: "db-perf-optimized-N-2"}})
	if got := state("ent"); got != logStorageSwitching {
		t.Errorf("ent after the upgrade: %q, want %s", got, logStorageSwitching)
	}
	_, err = svc.Instances.Patch("proj", "ent", &sqladmin.DatabaseInstance{SwitchTransactionLogsToCloudStorageEnabled: true}).Do()
	if err == nil || !strings.Contains(err.Error(), "The instance is already switching transaction logs used for PITR from disk to Cloud Storage.") {
		t.Errorf("a switch after the upgrade: %v", err)
	}
	if e := srv.engine("ent"); e == nil || srv.target(e).LogStore != filepath.Join(dir, "backups", "transaction-logs", "ent") {
		t.Errorf("ent's recovery target's store: %+v", e)
	}
	if _, err := srv.Advance(2*24*time.Hour + time.Second); err != nil {
		t.Fatal(err)
	}
	if got := state("ent"); got != logStorageSwitched {
		t.Errorf("ent after the retention window: %q, want %s", got, logStorageSwitched)
	}
	// Back to Enterprise: the log stays in Cloud Storage.
	patch("ent", &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{Edition: "ENTERPRISE", Tier: "db-custom-1-3840"}})
	if got := state("ent"); got != logStorageSwitched {
		t.Errorf("ent after the downgrade: %q, want %s", got, logStorageSwitched)
	}

	// Enterprise without the log, upgraded: nothing on disk, CLOUD_STORAGE
	// once the log is on.
	create(&sqladmin.DatabaseInstance{Name: "bare", DatabaseVersion: "POSTGRES_15", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}})
	patch("bare", &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{Edition: "ENTERPRISE_PLUS", Tier: "db-perf-optimized-N-2"}})
	if got := state("bare"); got != "" {
		t.Errorf("bare without the log: %q, want unset", got)
	}
	patch("bare", &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{BackupConfiguration: pitrOn(2)}})
	if got := state("bare"); got != logStorageCloud {
		t.Errorf("bare with the log: %q, want %s", got, logStorageCloud)
	}
}

// TestSwitchLogsRefusals2550 (#2550): the switch's refusals for SQL Server
// and for a replica, configure-pitr's troubleshooting messages, on
// instances recorded directly: no SQL Server instance is created (its
// licence is the user's to accept) and the fake provider's servers cannot
// be replicated. The replica's refusal through a real replica is
// TestCloudSQLLogsSwitchReplicaRefused2550 (test/compat).
func TestSwitchLogsRefusals2550(t *testing.T) {
	dir := t.TempDir()
	srv := NewServer("", newFake())
	srv.EnableInstanceWrites(newFakeProv(), filepath.Join(dir, "instances.json"))
	bc := map[string]any{"enabled": true, "pointInTimeRecoveryEnabled": true, "binaryLogEnabled": true}
	body := map[string]any{switchLogsField: true}
	for _, c := range []struct {
		spec Spec
		want string
	}{
		{Spec{Name: "ms", DatabaseVersion: "SQLSERVER_2022_STANDARD", Settings: map[string]any{"backupConfiguration": bc}},
			"Switching the storage location of the transaction logs used for PITR is not supported for instances with database type SQLSERVER_2022_STANDARD."},
		{Spec{Name: "rep", DatabaseVersion: "MYSQL_8_0", MasterInstanceName: "src", Settings: map[string]any{"backupConfiguration": bc}},
			"This command is not supported on replica instances. Run the command on the primary instance instead."},
	} {
		_, err := srv.switchLogs("/", "proj", c.spec.Name, &created{spec: c.spec, state: "RUNNABLE"}, body)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.spec.Name, err, c.want)
			continue
		}
		if e, ok := err.(*apiError); !ok || e.HTTPStatus() != http.StatusBadRequest {
			t.Errorf("%s: %#v, want a 400", c.spec.Name, err)
		}
	}
}
