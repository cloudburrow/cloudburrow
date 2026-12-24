package sqladmin

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"

	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
)

// swapFake takes physical copies and keeps a log (pitrFake), and counts
// the restores done by a swap of the data directory, by a load from a
// scratch server, and the log resets.
type swapFake struct {
	*pitrFake
	mu                         sync.Mutex
	data                       map[string]string
	swaps, loads, dumps, reset int
}

func (f *swapFake) Dump(_ context.Context, t DumpTarget, dir string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return os.WriteFile(filepath.Join(dir, "dump"), []byte(f.data[t.Instance]), 0o600)
}

func (f *swapFake) Load(_ context.Context, t DumpTarget, dir string) error {
	b, err := os.ReadFile(filepath.Join(dir, "dump"))
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.data[t.Instance] = string(b)
	return nil
}

func (f *swapFake) PhysicalUnsupported(DumpTarget) string { return "" }

func (f *swapFake) PhysicalDump(_ context.Context, t DumpTarget, dir string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dumps++
	return os.WriteFile(filepath.Join(dir, "copy"), []byte(f.data[t.Instance]), 0o600)
}

func (f *swapFake) restore(t DumpTarget, dir string, n *int) error {
	b, err := os.ReadFile(filepath.Join(dir, "copy"))
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	*n++
	f.data[t.Instance] = string(b)
	return nil
}

func (f *swapFake) PhysicalLoad(_ context.Context, t DumpTarget, dir string) error {
	return f.restore(t, dir, &f.loads)
}

func (f *swapFake) PhysicalSwap(_ context.Context, t DumpTarget, dir string) error {
	return f.restore(t, dir, &f.swaps)
}

func (f *swapFake) ResetPITR(context.Context, DumpTarget) error {
	f.pitrFake.mu.Lock()
	f.pitrFake.bases = nil
	f.pitrFake.mu.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reset++
	return nil
}

func (f *swapFake) counts() (swaps, loads, reset int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.swaps, f.loads, f.reset
}

// TestPhysicalRestoreSwap2445 (#2445): a PHYSICAL backup restored into a
// created instance's server swaps its data directory for the copy; into a
// high-availability instance the swap also makes its standby again from
// the restored primary (the provisioner's Start). Either restore drops the instance's archived log and takes a new base, as
// "When you restore an existing instance using a backup, these archive
// logs are deleted" (backup-recovery/restore).
func TestPhysicalRestoreSwap2445(t *testing.T) {
	dir := t.TempDir()
	srv := NewServer("", newFake())
	prov := newFakeProv()
	srv.EnableInstanceWrites(prov, filepath.Join(dir, "instances.json"))
	d := &swapFake{pitrFake: &pitrFake{fakeDumper: &fakeDumper{data: map[string]string{}}}, data: map[string]string{}}
	if err := srv.EnableBackups(d, filepath.Join(dir, "backups"), false); err != nil {
		t.Fatal(err)
	}
	ts := serve(t, srv)
	svc, err := sqladmin.NewService(context.Background(), option.WithEndpoint(ts.URL+"/"), apiauthtest.REST())
	if err != nil {
		t.Fatal(err)
	}
	do := func(what string, op *sqladmin.Operation, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if got := wait(t, svc, "proj", op); got.Error != nil {
			t.Fatalf("%s: %+v", what, got.Error)
		}
	}
	pitr := &sqladmin.BackupConfiguration{Enabled: true, PointInTimeRecoveryEnabled: true}
	for _, in := range []*sqladmin.DatabaseInstance{
		{Name: "solo", DatabaseVersion: "POSTGRES_16", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", BackupConfiguration: pitr}},
		{Name: "ha", DatabaseVersion: "POSTGRES_16", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", AvailabilityType: "REGIONAL"}},
	} {
		op, err := svc.Instances.Insert("proj", in).Do()
		do("insert "+in.Name, op, err)
	}
	d.mu.Lock()
	d.data["solo"] = "v1"
	d.mu.Unlock()
	op, err := svc.BackupRuns.Insert("proj", "solo", &sqladmin.BackupRun{BackupKind: "PHYSICAL"}).Do()
	do("physical backup", op, err)
	list, err := svc.BackupRuns.List("proj", "solo").Do()
	if err != nil || len(list.Items) != 1 || list.Items[0].BackupKind != "PHYSICAL" {
		t.Fatalf("list: %v %+v", err, list)
	}
	id := list.Items[0].Id
	d.mu.Lock()
	d.data["solo"] = "v2"
	d.mu.Unlock()
	basesBefore := d.count()

	op, err = svc.Instances.RestoreBackup("proj", "solo", &sqladmin.InstancesRestoreBackupRequest{
		RestoreBackupContext: &sqladmin.RestoreBackupContext{BackupRunId: id, InstanceId: "solo"}}).Do()
	do("restore into solo", op, err)
	swaps, loads, reset := d.counts()
	if swaps != 1 || loads != 0 || d.data["solo"] != "v1" {
		t.Errorf("restore into the lone server: swaps %d, loads %d, data %q; want one swap and v1", swaps, loads, d.data["solo"])
	}
	if reset != 1 || d.count() != 1 {
		t.Errorf("the log after the restore: %d resets, %d bases (%d before); want one reset and one new base", reset, d.count(), basesBefore)
	}

	prov.mu.Lock()
	delete(prov.started, "ha")
	prov.mu.Unlock()
	op, err = svc.Instances.RestoreBackup("proj", "ha", &sqladmin.InstancesRestoreBackupRequest{
		RestoreBackupContext: &sqladmin.RestoreBackupContext{BackupRunId: id, InstanceId: "solo"}}).Do()
	do("restore into ha", op, err)
	swaps, loads, reset = d.counts()
	if swaps != 2 || loads != 0 || d.data["ha"] != "v1" {
		t.Errorf("restore into the HA instance: swaps %d, loads %d, data %q; want a swap and v1", swaps, loads, d.data["ha"])
	}
	prov.mu.Lock()
	sb, rebuilt := prov.started["ha"]
	prov.mu.Unlock()
	if !rebuilt || !sb.Regional() {
		t.Errorf("the HA instance's standby was not made again after the swap: %v %+v", rebuilt, sb)
	}
	if reset != 1 {
		t.Errorf("an instance without point-in-time recovery had its log reset: %d", reset)
	}
}

// TestRestoreReplicaRefusal2445 (#2445): "If you are restoring to an
// instance with read replicas, then you must delete all replicas"
// (backup-recovery/restore), on every engine, and a read
// replica, read-only, takes no restore; once the replica is gone the
// primary restores.
func TestRestoreReplicaRefusal2445(t *testing.T) {
	dir := t.TempDir()
	srv := NewServer("", newFake())
	srv.EnableInstanceWrites(newPoolProv(), filepath.Join(dir, "instances.json"))
	d := &swapFake{pitrFake: &pitrFake{fakeDumper: &fakeDumper{data: map[string]string{}}}, data: map[string]string{}}
	if err := srv.EnableBackups(d, filepath.Join(dir, "backups"), false); err != nil {
		t.Fatal(err)
	}
	ts := serve(t, srv)
	svc, err := sqladmin.NewService(context.Background(), option.WithEndpoint(ts.URL+"/"), apiauthtest.REST())
	if err != nil {
		t.Fatal(err)
	}
	do := func(what string, op *sqladmin.Operation, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if got := wait(t, svc, "proj", op); got.Error != nil {
			t.Fatalf("%s: %+v", what, got.Error)
		}
	}
	for _, version := range []string{"POSTGRES_16"} { // MySQL: TestCloudSQLPhysicalRestoreTopologies2445 (compat)
		p, r := "p"+strings.ToLower(version[:2]), "r"+strings.ToLower(version[:2])
		bin := &sqladmin.BackupConfiguration{Enabled: true, BinaryLogEnabled: version != "POSTGRES_16"}
		op, err := svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: p, DatabaseVersion: version,
			Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", BackupConfiguration: bin}}).Do()
		do("insert "+p, op, err)
		op, err = svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: r, DatabaseVersion: version, MasterInstanceName: p,
			Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}}).Do()
		do("insert "+r, op, err)
		op, err = svc.BackupRuns.Insert("proj", p, &sqladmin.BackupRun{BackupKind: "PHYSICAL"}).Do()
		do("backup "+p, op, err)
		list, err := svc.BackupRuns.List("proj", p).Do()
		if err != nil || len(list.Items) != 1 {
			t.Fatalf("list: %v %+v", err, list)
		}
		ctx := &sqladmin.RestoreBackupContext{BackupRunId: list.Items[0].Id, InstanceId: p}
		_, err = svc.Instances.RestoreBackup("proj", p, &sqladmin.InstancesRestoreBackupRequest{RestoreBackupContext: ctx}).Do()
		if err == nil || !strings.Contains(err.Error(), "400") || !strings.Contains(err.Error(), "read replicas ("+r+")") {
			t.Errorf("%s: restore into a primary with a replica: %v, want 400", version, err)
		}
		_, err = svc.Instances.RestoreBackup("proj", r, &sqladmin.InstancesRestoreBackupRequest{RestoreBackupContext: ctx}).Do()
		if err == nil || !strings.Contains(err.Error(), "400") || !strings.Contains(err.Error(), "is a read replica of "+p) {
			t.Errorf("%s: restore into a replica: %v, want 400", version, err)
		}
		op, err = svc.Instances.Delete("proj", r).Do()
		do("delete "+r, op, err)
		op, err = svc.Instances.RestoreBackup("proj", p, &sqladmin.InstancesRestoreBackupRequest{RestoreBackupContext: ctx}).Do()
		do("restore "+p+" without its replica", op, err)
	}
	if swaps, loads, _ := d.counts(); swaps != 1 || loads != 0 {
		t.Errorf("swaps %d, loads %d; want a swap", swaps, loads)
	}
}
