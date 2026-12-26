package sqladmin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"

	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
)

// shipFake is a pitrFake that ships: each ShipLogs writes one log file
// into the store, and the targets it was given are recorded.
type shipFake struct {
	*pitrFake
	smu     sync.Mutex
	shipped []DumpTarget
}

func (f *shipFake) ShipLogs(_ context.Context, t DumpTarget, dir string) error {
	f.smu.Lock()
	defer f.smu.Unlock()
	f.shipped = append(f.shipped, t)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "000000010000000000000001"), []byte("wal"), 0o600)
}

func (f *shipFake) ships() []DumpTarget {
	f.smu.Lock()
	defer f.smu.Unlock()
	return append([]DumpTarget(nil), f.shipped...)
}

// TestSwitchTransactionLogsToCloudStorage (#2422): configure-pitr's rules
// for instances.patch with switchTransactionLogsToCloudStorageEnabled, the
// states it moves transactionalLogStorageState through, and the log
// shipped into the backup store.
func TestSwitchTransactionLogsToCloudStorage(t *testing.T) {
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
	state := func(name string) string {
		t.Helper()
		in, err := svc.Instances.Get("proj", name).Do()
		if err != nil {
			t.Fatal(err)
		}
		return in.Settings.BackupConfiguration.TransactionalLogStorageState
	}
	switchLogs := func(name string, in *sqladmin.DatabaseInstance) (*sqladmin.Operation, error) {
		if in == nil {
			in = &sqladmin.DatabaseInstance{}
		}
		in.SwitchTransactionLogsToCloudStorageEnabled = true
		return svc.Instances.Patch("proj", name, in).Do()
	}
	refused := func(what string, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "400") || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want 400 %q", what, err, want)
		}
	}

	// Not on instances.insert.
	_, err = svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "new", DatabaseVersion: "POSTGRES_17",
		SwitchTransactionLogsToCloudStorageEnabled: true, Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}}).Do()
	refused("insert", err, "instances.patch")

	// Without point-in-time recovery there is no log to switch, and no state.
	create(&sqladmin.DatabaseInstance{Name: "nopitr", DatabaseVersion: "POSTGRES_17", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}})
	if got := state("nopitr"); got != "" {
		t.Errorf("state without PITR: %q, want unset", got)
	}
	_, err = switchLogs("nopitr", nil)
	refused("PostgreSQL without PITR", err, "PostgreSQL transactional logging is not enabled on this instance.")
	// MySQL's refusal without binaryLogEnabled is TestCloudSQLLogsToStorage's
	// (test/compat): the fake provider serves no MySQL image.

	create(&sqladmin.DatabaseInstance{Name: "pit", DatabaseVersion: "POSTGRES_17", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840",
		Edition: "ENTERPRISE", BackupConfiguration: &sqladmin.BackupConfiguration{Enabled: true, PointInTimeRecoveryEnabled: true,
			TransactionLogRetentionDays: 2}}})
	if got := state("pit"); got != logStorageDisk {
		t.Fatalf("state: %q, want DISK", got)
	}
	// "You can't make additional updates to the instance in the same request."
	_, err = switchLogs("pit", &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{UserLabels: map[string]string{"a": "b"}}})
	refused("with another update", err, "in the same request")
	if got := state("pit"); got != logStorageDisk {
		t.Fatalf("state after a refused switch: %q, want DISK", got)
	}

	// A replica's refusal is TestCloudSQLLogsToStorage's (test/compat): the
	// fake provider's servers cannot be replicated.

	// An advance before the switch does not count towards it.
	if _, err := srv.Advance(3 * 24 * time.Hour); err != nil {
		t.Fatal(err)
	}
	op, err := switchLogs("pit", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := wait(t, svc, "proj", op); got.Error != nil || got.OperationType != "UPDATE" {
		t.Fatalf("switch: %+v %+v", got.OperationType, got.Error)
	}
	if got := state("pit"); got != logStorageSwitching {
		t.Errorf("state after the switch: %q, want %s", got, logStorageSwitching)
	}
	store := filepath.Join(dir, "backups", "transaction-logs", "pit")
	ships := d.ships()
	if len(ships) == 0 || ships[0].Instance != "pit" || ships[0].LogStore != store {
		t.Fatalf("shipped: %+v, want pit into %s", ships, store)
	}
	if _, err := os.Stat(filepath.Join(store, "000000010000000000000001")); err != nil {
		t.Errorf("the store: %v", err)
	}
	_, err = switchLogs("pit", nil)
	refused("while switching", err, "The instance is already switching transaction logs used for PITR from disk to Cloud Storage.")

	// A base, and so each backup, ships the log too, and a recovery's
	// target carries the store.
	before := len(d.ships())
	op, err = svc.BackupRuns.Insert("proj", "pit", &sqladmin.BackupRun{}).Do()
	if err != nil {
		t.Fatal(err)
	}
	wait(t, svc, "proj", op)
	if len(d.ships()) <= before {
		t.Errorf("a backup shipped nothing")
	}
	e := srv.engine("pit")
	if e == nil || srv.target(e).LogStore != store {
		t.Errorf("the recovery target's store: %+v", e)
	}

	// The switch completes once the retention window has passed it, from
	// when it was made: an advance before it does not count.
	if _, err := srv.Advance(2*24*time.Hour + time.Second); err != nil {
		t.Fatal(err)
	}
	if got := state("pit"); got != logStorageSwitched {
		t.Errorf("state after the retention window: %q, want %s", got, logStorageSwitched)
	}
	_, err = switchLogs("pit", nil)
	refused("once switched", err, "This instance is already storing transaction logs used for PITR in Cloud Storage")

	// false asks for nothing: an ordinary patch.
	op, err = svc.Instances.Patch("proj", "pit", &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{
		UserLabels: map[string]string{"a": "b"}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	wait(t, svc, "proj", op)
	if got := state("pit"); got != logStorageSwitched {
		t.Errorf("state after a patch: %q, want %s", got, logStorageSwitched)
	}
}
