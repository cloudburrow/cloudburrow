package sqladmin

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"

	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
)

// physicalFake is a fakeDumper that also takes physical copies, kept in
// their own file, and counts the physical loads.
type physicalFake struct {
	*fakeDumper
	why          string
	loads, dumps int
}

func (p *physicalFake) PhysicalUnsupported(DumpTarget) string { return p.why }

func (p *physicalFake) PhysicalDump(_ context.Context, t DumpTarget, dir string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.dumps++
	return os.WriteFile(filepath.Join(dir, "copy"), []byte(p.data[t.Instance]), 0o600)
}

func (p *physicalFake) PhysicalLoad(_ context.Context, t DumpTarget, dir string) error {
	b, err := os.ReadFile(filepath.Join(dir, "copy"))
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.loads++
	p.data[t.Instance] = string(b)
	return nil
}

// TestPhysicalBackups2418: backupRuns.insert with backupKind PHYSICAL takes
// a physical copy, which backupRuns.get, list and backups.get report as
// PHYSICAL and restoreBackup loads as one; the default is SNAPSHOT; an
// unknown kind is 400; a server whose dumper cannot take a copy is 501.
func TestPhysicalBackups2418(t *testing.T) {
	dir := t.TempDir()
	srv := NewServer("", newFake())
	srv.EnableInstanceWrites(newFakeProv(), filepath.Join(dir, "instances.json"))
	d := &physicalFake{fakeDumper: &fakeDumper{data: map[string]string{"pg": "v1"}}}
	if err := srv.EnableBackups(d, filepath.Join(dir, "backups"), true); err != nil {
		t.Fatal(err)
	}
	ts := serve(t, srv)
	svc, err := sqladmin.NewService(context.Background(), option.WithEndpoint(ts.URL+"/"), apiauthtest.REST())
	if err != nil {
		t.Fatal(err)
	}
	op, err := svc.BackupRuns.Insert("proj", "pg", &sqladmin.BackupRun{Description: "phys", BackupKind: "PHYSICAL"}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if got := wait(t, svc, "proj", op); got.Error != nil {
		t.Fatalf("physical backup: %+v", got.Error)
	}
	list, err := svc.BackupRuns.List("proj", "pg").Do()
	if err != nil || len(list.Items) != 1 || list.Items[0].BackupKind != "PHYSICAL" || list.Items[0].Status != "SUCCESSFUL" {
		t.Fatalf("list: %v %+v", err, list.Items)
	}
	id := list.Items[0].Id
	if d.dumps != 1 {
		t.Errorf("physical copies taken: %d, want 1", d.dumps)
	}
	runDir := filepath.Join(dir, "backups", strconv.FormatInt(id, 10))
	if !IsPhysicalDir(runDir) {
		t.Errorf("%s is not marked physical", runDir)
	}
	if got, err := svc.BackupRuns.Get("proj", "pg", id).Do(); err != nil || got.BackupKind != "PHYSICAL" {
		t.Errorf("get: %v %+v", err, got)
	}
	if b, err := svc.Backups.GetBackup("projects/proj/backups/" + strconv.FormatInt(id, 10)).Do(); err != nil || b.BackupKind != "PHYSICAL" {
		t.Errorf("backups.get: %v %+v", err, b)
	}

	// The default is SNAPSHOT, as SQL_BACKUP_KIND_UNSPECIFIED is.
	for _, kind := range []string{"", "SQL_BACKUP_KIND_UNSPECIFIED", "SNAPSHOT"} {
		op, err := svc.BackupRuns.Insert("proj", "pg", &sqladmin.BackupRun{BackupKind: kind}).Do()
		if err != nil {
			t.Fatalf("%q: %v", kind, err)
		}
		wait(t, svc, "proj", op)
		l, _ := svc.BackupRuns.List("proj", "pg").Do()
		if l.Items[0].BackupKind != "SNAPSHOT" {
			t.Errorf("backupKind %q: the run is %s, want SNAPSHOT", kind, l.Items[0].BackupKind)
		}
	}
	if d.dumps != 1 {
		t.Errorf("a SNAPSHOT backup took a physical copy: %d", d.dumps)
	}
	_, err = svc.BackupRuns.Insert("proj", "pg", &sqladmin.BackupRun{BackupKind: "DISK"}).Do()
	if err == nil || !strings.Contains(err.Error(), "400") {
		t.Errorf("backupKind DISK: %v, want 400", err)
	}

	// The restore loads the copy.
	d.mu.Lock()
	d.data["pg"] = "v2"
	d.mu.Unlock()
	op, err = svc.Instances.RestoreBackup("proj", "pg", &sqladmin.InstancesRestoreBackupRequest{
		RestoreBackupContext: &sqladmin.RestoreBackupContext{BackupRunId: id, InstanceId: "pg"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if got := wait(t, svc, "proj", op); got.Error != nil || d.get("pg") != "v1" || d.loads != 1 {
		t.Fatalf("restore: %+v, data %q, physical loads %d", got.Error, d.get("pg"), d.loads)
	}

	// A server that cannot take a copy refuses PHYSICAL with 501.
	d.why = "no clone plugin"
	_, err = svc.BackupRuns.Insert("proj", "pg", &sqladmin.BackupRun{BackupKind: "PHYSICAL"}).Do()
	if err == nil || !strings.Contains(err.Error(), "501") || !strings.Contains(err.Error(), "no clone plugin") {
		t.Errorf("PHYSICAL where unsupported: %v, want 501", err)
	}
}

// TestPhysicalVersionRefusal2418: a physical backup restores only into an
// instance of the same databaseVersion; a SNAPSHOT is not checked here.
func TestPhysicalVersionRefusal2418(t *testing.T) {
	r := BackupRun{ID: "1", DatabaseVersion: "POSTGRES_17", BackupKind: BackupKindPhysical}
	if err := physicalVersionRefusal(r, "POSTGRES_17"); err != nil {
		t.Errorf("same version: %v", err)
	}
	err := physicalVersionRefusal(r, "POSTGRES_16")
	if err == nil || !strings.Contains(err.Error(), "same database version") {
		t.Errorf("another version: %v", err)
	}
	r.BackupKind = ""
	if err := physicalVersionRefusal(r, "POSTGRES_16"); err != nil {
		t.Errorf("a SNAPSHOT: %v", err)
	}
	if got := backupKindOf(&r); got != BackupKindSnapshot {
		t.Errorf("an old run's kind: %s", got)
	}
}

// A SQL Server instance takes a PHYSICAL backup (#2667, was 501 under
// #2418), whatever the backup store's dumper: it is BACKUP DATABASE's
// files. A logical-only dumper still refuses one on the other engines.
func TestPhysicalRefusalSQLServer2418(t *testing.T) {
	srv := NewServer("", newFake())
	if err := srv.EnableBackups(&physicalFake{fakeDumper: &fakeDumper{data: map[string]string{}}}, t.TempDir(), false); err != nil {
		t.Fatal(err)
	}
	ms := &namedFake{fake: newFake(), name: "ms", version: "SQLSERVER_2022_STANDARD"}
	if err := srv.physicalRefusal(ms); err != nil {
		t.Errorf("SQL Server: %v", err)
	}
	if err := srv.physicalRefusal(newFake()); err != nil {
		t.Errorf("PostgreSQL: %v", err)
	}
	srv2 := NewServer("", newFake())
	if err := srv2.EnableBackups(&fakeDumper{data: map[string]string{}}, t.TempDir(), false); err != nil {
		t.Fatal(err)
	}
	if err := srv2.physicalRefusal(newFake()); err == nil {
		t.Error("a logical-only dumper took PHYSICAL")
	}
	if err := srv2.physicalRefusal(ms); err != nil {
		t.Errorf("SQL Server with a logical-only dumper: %v", err)
	}
}
