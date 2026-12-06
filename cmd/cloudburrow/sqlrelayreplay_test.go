package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

func TestStoreBinlogs(t *testing.T) {
	dir := t.TempDir()
	for _, n := range []string{"binlog.000003", "binlog.000001", ".tmp-binlog.000004", "binlog.000002"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := storeBinlogs(dir)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"binlog.000001", "binlog.000002", "binlog.000003"}; !reflect.DeepEqual(got, want) {
		t.Errorf("storeBinlogs: %v, want %v (no temporary file, no directory)", got, want)
	}
	if got, err := storeBinlogs(filepath.Join(dir, "missing")); err != nil || got != nil {
		t.Errorf("storeBinlogs of a missing store: %v %v, want nothing", got, err)
	}
}

func TestMergeLogs(t *testing.T) {
	// The server purged 1 and 2; the store has not yet got 5, the one the
	// server is writing.
	got := mergeLogs([]string{"binlog.000001", "binlog.000002", "binlog.000003", "binlog.000004"},
		[]string{"binlog.000003", "binlog.000004", "binlog.000005", ""})
	want := []string{"binlog.000001", "binlog.000002", "binlog.000003", "binlog.000004", "binlog.000005"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("mergeLogs: %v, want %v", got, want)
	}
}

func TestRelaySpan(t *testing.T) {
	logs := []string{"binlog.000001", "binlog.000002", "binlog.000003", "binlog.000004"}
	store := []string{"binlog.000001", "binlog.000002", "binlog.000003"}
	for _, c := range []struct {
		first, last string
		want        []string
		ok          bool
	}{
		{"binlog.000001", "binlog.000003", []string{"binlog.000001", "binlog.000002", "binlog.000003"}, true},
		{"binlog.000002", "binlog.000002", []string{"binlog.000002"}, true},
		// The stop is in a file the store lacks: no replay from the store.
		{"binlog.000003", "binlog.000004", nil, false},
		// A base file neither has.
		{"binlog.000000", "binlog.000002", nil, false},
	} {
		got, ok := relaySpan(logs, store, c.first, c.last)
		if ok != c.ok || !reflect.DeepEqual(got, c.want) {
			t.Errorf("relaySpan(%s, %s): %v %v, want %v %v", c.first, c.last, got, ok, c.want, c.ok)
		}
	}
	// A hole in the store's run of files.
	if _, ok := relaySpan(logs, []string{"binlog.000001", "binlog.000003"}, "binlog.000001", "binlog.000003"); ok {
		t.Error("relaySpan over a file missing from the store: ok, want refused")
	}
}

func TestRelayReplayScript(t *testing.T) {
	if got := relayName("host-relay-bin", 2); got != "host-relay-bin-cloudsqlpitr.000002" {
		t.Errorf("relayName: %q", got)
	}
	s84 := relayReplayScript("MYSQL_8_4")
	if strings.Contains(s84, "LEGACY_REPOSITORIES") || strings.Contains(s84, "master_info_repository") {
		t.Errorf("MySQL 8.4's replay sets the 5.7 repositories:\n%s", s84)
	}
	for _, want := range []string{"RELAY_LOG_FILE = '$first', RELAY_LOG_POS = $pos", "START REPLICA SQL_THREAD UNTIL RELAY_LOG_FILE = '$last', RELAY_LOG_POS = $until",
		"FOR CHANNEL 'cloudsqlpitr'", "Last_SQL_Error"} {
		if !strings.Contains(s84, want) {
			t.Errorf("the replay lacks %q", want)
		}
	}
	if s := relayReplayScript("MYSQL_5_7"); !strings.Contains(s, "SET GLOBAL master_info_repository = 'TABLE'") {
		t.Errorf("MySQL 5.7's replay leaves the repositories in files:\n%s", s)
	}
}

// TestMySQLBaseHeaderRewrite: MySQL 8.0's mysqldump --source-data writes
// the base's position as CHANGE MASTER TO; the rewrite gives it the names
// the recovery's scripts read, leaves 8.4's alone, and is a no-op in 5.7's
// dialect.
func TestMySQLBaseHeaderRewrite(t *testing.T) {
	sed, err := exec.LookPath("sed")
	if err != nil {
		t.Skip("no sed")
	}
	for in, want := range map[string]string{
		"-- CHANGE MASTER TO MASTER_LOG_FILE='binlog.000002', MASTER_LOG_POS=879;\n":              "-- CHANGE REPLICATION SOURCE TO SOURCE_LOG_FILE='binlog.000002', SOURCE_LOG_POS=879;\n",
		"-- CHANGE REPLICATION SOURCE TO SOURCE_LOG_FILE='binlog.000003', SOURCE_LOG_POS=157;\n":  "-- CHANGE REPLICATION SOURCE TO SOURCE_LOG_FILE='binlog.000003', SOURCE_LOG_POS=157;\n",
		"INSERT INTO t VALUES ('-- CHANGE MASTER TO MASTER_LOG_FILE=''x'', MASTER_LOG_POS=1');\n": "INSERT INTO t VALUES ('-- CHANGE MASTER TO MASTER_LOG_FILE=''x'', MASTER_LOG_POS=1');\n",
	} {
		cmd := exec.Command(sed, mysqlBaseHeaderRewrite)
		cmd.Stdin = strings.NewReader(in)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		if string(out) != want {
			t.Errorf("rewrite of %q: %q, want %q", in, out, want)
		}
	}
	if got := sqladmin.MySQLDialect("MYSQL_5_7", mysqlBaseHeaderRewrite); !strings.Contains(got, "/-- CHANGE MASTER TO MASTER_LOG_FILE=\\1, MASTER_LOG_POS=/") {
		t.Errorf("5.7's rewrite is not a no-op: %s", got)
	}
}
