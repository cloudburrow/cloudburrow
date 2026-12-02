package sqladmin

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// TestSQLServerRestoreForMigration (#2257): Database Migration Service's
// restores into a SQL Server instance: a full backup and the log backups
// after it, each left restoring, in the log chain's order (Google's
// "Missing WAL file" case is SQL Server's "too recent to apply"), then the
// database brought online; a .trn file is restored, which an
// instances.import of a BAK file refuses.
func TestSQLServerRestoreForMigration(t *testing.T) {
	srv, svc, prov, objs := msBackupServer(t)
	msCreate(t, svc, msInstance("src", "SQLSERVER_2022_WEB"), true)
	msCreate(t, svc, msInstance("ms", "SQLSERVER_2022_WEB"), true)
	ctx := context.Background()
	src := prov.engine("src")
	src.set("crm", "v1")
	if err := src.PrepareLogChain(ctx, "crm"); err != nil {
		t.Fatal(err)
	}
	upload := func(object, path string) {
		t.Helper()
		var b bytes.Buffer
		if err := prov.ReadServerFile(ctx, src.server, path, &b); err != nil {
			t.Fatal(err)
		}
		objs.mu.Lock()
		objs.objs["bk/"+object] = b.Bytes()
		objs.mu.Unlock()
	}
	if err := src.BackupDatabase(ctx, "crm", "/f.bak", BAKBackup{}); err != nil {
		t.Fatal(err)
	}
	upload("crm/full/crm.1700000000.bak", "/f.bak")
	src.set("crm", "v2")
	if err := src.BackupLog(ctx, "crm", "/l1.trn", BAKLog{}); err != nil {
		t.Fatal(err)
	}
	upload("crm/log/crm.1700000100.trn", "/l1.trn")
	src.set("crm", "v3")
	if err := src.BackupLog(ctx, "crm", "/l2.trn", BAKLog{}); err != nil {
		t.Fatal(err)
	}
	upload("crm/log/crm.1700000200.trn.final", "/l2.trn")

	names, err := srv.ListMigrationObjects(ctx, "bk", "crm/log/")
	if err != nil || len(names) != 2 || names[0] != "crm/log/crm.1700000100.trn" {
		t.Fatalf("list: %v %v", names, err)
	}
	restore := func(r MigrationRestore) (MigrationBackupSet, error) {
		r.Database, r.Bucket = "crm", "bk"
		return srv.RestoreForMigration(ctx, "ms", r)
	}
	set, err := restore(MigrationRestore{Objects: []string{"crm/full/crm.1700000000.bak"}, Kind: "FULL", NoRecovery: true})
	if err != nil || set.Kind != "FULL" {
		t.Fatalf("full: %+v %v", set, err)
	}
	ms := prov.engine("ms")
	if c, _ := ms.db("crm"); c != "v1" || ms.dbState("crm") != "RESTORING" {
		t.Fatalf("after the full backup: %q %s", c, ms.dbState("crm"))
	}
	// A log out of order: SQL Server's "too recent".
	if _, err := restore(MigrationRestore{Objects: []string{"crm/log/crm.1700000200.trn.final"}, Kind: "TLOG", NoRecovery: true}); err == nil ||
		!strings.Contains(err.Error(), "too recent to apply") {
		t.Fatalf("a log out of the chain: %v", err)
	}
	// A log backup restored as a full one is refused.
	if _, err := restore(MigrationRestore{Objects: []string{"crm/log/crm.1700000100.trn"}, Kind: "DIFF", NoRecovery: true}); err == nil {
		t.Fatal("a log backup was restored as a differential one")
	}
	for _, o := range []string{"crm/log/crm.1700000100.trn", "crm/log/crm.1700000200.trn.final"} {
		set, err := restore(MigrationRestore{Objects: []string{o}, Kind: "TLOG", NoRecovery: true})
		if err != nil || set.Kind != "TLOG" || set.LastLSN == "" {
			t.Fatalf("log %s: %+v %v", o, set, err)
		}
	}
	if c, _ := ms.db("crm"); c != "v3" || ms.dbState("crm") != "RESTORING" {
		t.Fatalf("after the logs: %q %s", c, ms.dbState("crm"))
	}
	if _, err := restore(MigrationRestore{RecoveryOnly: true}); err != nil {
		t.Fatal(err)
	}
	if ms.dbState("crm") != "ONLINE" {
		t.Fatalf("after promote: %s", ms.dbState("crm"))
	}
	dbs, err := srv.MigrationDatabases(ctx, "ms")
	if err != nil || len(dbs) != 1 || dbs[0] != "crm" {
		t.Fatalf("databases: %v %v", dbs, err)
	}
	// Database Migration Service's own error for a database already there.
	if _, err := restore(MigrationRestore{Objects: []string{"crm/full/crm.1700000000.bak"}, Kind: "FULL", NoRecovery: true}); err == nil ||
		!strings.Contains(err.Error(), "The following database already exists in destination: crm") {
		t.Fatalf("a full backup over crm: %v", err)
	}
	if _, err := srv.RestoreForMigration(ctx, "ms", MigrationRestore{Database: "master", Bucket: "bk", Objects: []string{"x"}, Kind: "FULL"}); err == nil {
		t.Fatal("master was restored")
	}
	if err := srv.DropMigrationDatabase(ctx, "ms", "crm"); err != nil {
		t.Fatal(err)
	}
	if _, ok := ms.db("crm"); ok {
		t.Fatal("crm was not dropped")
	}
	if _, err := srv.RestoreForMigration(ctx, "missing", MigrationRestore{Database: "crm", Bucket: "bk", Objects: []string{"x"}}); err == nil {
		t.Fatal("a restore into a missing instance")
	}
}
