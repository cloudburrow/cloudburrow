package sqladmin

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"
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
// created instance's lone server swaps its data directory for the copy;
// into a high-availability instance, whose standby replicates its
// server's data directory, the copy's databases are loaded instead. Either
// restore drops the instance's archived log and takes a new base, as
// "When you restore an existing instance using a backup, these archive
// logs are deleted" (backup-recovery/restore).
func TestPhysicalRestoreSwap2445(t *testing.T) {
	dir := t.TempDir()
	srv := NewServer("", newFake())
	srv.EnableInstanceWrites(newFakeProv(), filepath.Join(dir, "instances.json"))
	d := &swapFake{pitrFake: &pitrFake{fakeDumper: &fakeDumper{data: map[string]string{}}}, data: map[string]string{}}
	if err := srv.EnableBackups(d, filepath.Join(dir, "backups"), false); err != nil {
		t.Fatal(err)
	}
	ts := serve(t, srv)
	svc, err := sqladmin.NewService(context.Background(), option.WithEndpoint(ts.URL+"/"), option.WithoutAuthentication())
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

	op, err = svc.Instances.RestoreBackup("proj", "ha", &sqladmin.InstancesRestoreBackupRequest{
		RestoreBackupContext: &sqladmin.RestoreBackupContext{BackupRunId: id, InstanceId: "solo"}}).Do()
	do("restore into ha", op, err)
	swaps, loads, reset = d.counts()
	if swaps != 1 || loads != 1 || d.data["ha"] != "v1" {
		t.Errorf("restore into the HA instance: swaps %d, loads %d, data %q; want a load and v1", swaps, loads, d.data["ha"])
	}
	if reset != 1 {
		t.Errorf("an instance without point-in-time recovery had its log reset: %d", reset)
	}
}
