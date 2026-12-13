package main

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// TestLegacyPhysicalBackupScript2667: MySQL 5.6 and 5.7's physical copy is
// taken by XtraBackup 2.4 with the server's data directory where the
// server reports it, prepared, checked and tarred to stdout, XtraBackup's
// prepared beside the data directory on the server's volume, and checked;
// the script parses in bash, always ends its container (the done file)
// and drops its work folder when it fails.
func TestLegacyPhysicalBackupScript2667(t *testing.T) {
	if out, err := exec.Command("bash", "-n", "-c", legacyPhysicalBackup).CombinedOutput(); err != nil {
		t.Fatalf("bash -n: %v %s", err, out)
	}
	for _, w := range []string{"xtrabackup --backup --datadir=/var/lib/mysql/data", "--host=127.0.0.1 --port=3306 --user=\"$1\" --password=\"$2\"",
		"xtrabackup --prepare --target-dir=\"$B\"", "trap", legacyPhysicalDone, "$B/mysql", "B=" + mysqlVolume + "/"} {
		if !strings.Contains(legacyPhysicalBackup, w) {
			t.Errorf("the backup script lacks %q", w)
		}
	}
	// XtraBackup 2.4's image has no tar: the server's container tars the
	// copy, and removes it whatever happens.
	if strings.Contains(legacyPhysicalBackup, "tar ") {
		t.Error("the XtraBackup container runs tar")
	}
	if out, err := exec.Command("sh", "-n", "-c", legacyPhysicalTar).CombinedOutput(); err != nil {
		t.Errorf("the tar script: sh -n: %v %s", err, out)
	}
	for _, w := range []string{"tar -C \"$B\" -cf - .", "trap 'rm -rf \"$B\"' EXIT", "B=" + legacyPhysicalWork} {
		if !strings.Contains(legacyPhysicalTar, w) {
			t.Errorf("the tar script lacks %q", w)
		}
	}
	if out, err := exec.Command("sh", "-n", "-c", legacyPhysicalIdle[2]).CombinedOutput(); err != nil {
		t.Errorf("the idle command: sh -n: %v %s", err, out)
	}
	if !strings.Contains(legacyPhysicalIdle[2], legacyPhysicalDone) {
		t.Error("the idle command does not end on the done file")
	}
	for v, want := range map[string]string{"MYSQL_5_6": components.XtraBackup24Image, "MYSQL_5_7": components.XtraBackup24Image,
		"MYSQL_8_0": "", "MYSQL_8_4": "", "POSTGRES_17": ""} {
		if got := components.XtraBackupBackupImage(v); got != want {
			t.Errorf("XtraBackupBackupImage(%s) = %q, want %q", v, got, want)
		}
	}
	for v, want := range map[string]bool{"MYSQL_5_6": true, "MYSQL_5_7": true, "MYSQL_8_0": false} {
		if got := legacyPhysical(sqladmin.DumpTarget{MySQL: true, Version: v}); got != want {
			t.Errorf("legacyPhysical(%s) = %v", v, got)
		}
	}
}

// TestLegacyPhysicalScratchStart2667: the scratch server a physical copy
// is started as, where no swap is made, takes 5.6's and 5.7's options and
// statements when its third argument is "legacy": no --mysqlx, and the
// account made by GRANT ... IDENTIFIED BY (5.6 has no CREATE USER IF NOT
// EXISTS); MySQL 8.0's start is unchanged.
func TestLegacyPhysicalScratchStart2667(t *testing.T) {
	head, _, ok := strings.Cut(mysqlPhysicalStart, "nohup mysqld")
	if !ok {
		t.Fatal("no mysqld start")
	}
	// The part that writes init.sql and picks the options, run for real.
	part := strings.Replace(head[strings.Index(head, "x=--mysqlx=OFF"):], `"$W/init.sql"`, `/dev/stdout`, 2)
	for args, want := range map[string][2]string{
		"legacy": {"GRANT ALL PRIVILEGES ON *.* TO 'u'@'localhost' IDENTIFIED BY 'p' WITH GRANT OPTION;", "x="},
		"":       {"CREATE USER IF NOT EXISTS 'u'@'localhost' IDENTIFIED BY 'p';", "x=--mysqlx=OFF"},
	} {
		out, err := exec.Command("sh", "-c", part+"\necho \"x=$x\"", "sh", "u", "p", args).CombinedOutput()
		if err != nil {
			t.Fatalf("%q: %v %s", args, err, out)
		}
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if !strings.Contains(string(out), want[0]) || lines[len(lines)-1] != want[1] {
			t.Errorf("%q: %s", args, out)
		}
		if args == "legacy" && strings.Contains(string(out), "CREATE USER") {
			t.Errorf("legacy init: %s", out)
		}
	}
	if !strings.Contains(mysqlPhysicalStart, "--skip-networking $x --skip-log-bin") {
		t.Error("the mysqld options do not take $x")
	}
}
