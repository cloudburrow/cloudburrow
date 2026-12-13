package main

import (
	"encoding/binary"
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
	if got := relayName("host-relay-bin", "MYSQL_8_4", 2); got != "host-relay-bin-cloudsqlpitr.000002" {
		t.Errorf("relayName: %q", got)
	}
	if got := relayName("host-relay-bin", "MYSQL_5_6", 2); got != "host-relay-bin.000002" {
		t.Errorf("relayName on MySQL 5.6: %q, want the default channel's", got)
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
	if s := relayReplayScript("MYSQL_5_7"); !strings.Contains(s, "SET GLOBAL master_info_repository = 'TABLE'") ||
		!strings.Contains(s, "FOR CHANNEL 'cloudsqlpitr'") {
		t.Errorf("MySQL 5.7's replay leaves the repositories in files, or has no channel:\n%s", s)
	}
	// MySQL 5.6 has no channels (#2550): the default channel, in 5.6's
	// statements, with its repositories left as they are.
	s56 := sqladmin.MySQLDialect("MYSQL_5_6", relayReplayScript("MYSQL_5_6"))
	for _, bad := range []string{"FOR CHANNEL", "CHANNEL_CLAUSE", "master_info_repository", "REPLICA", "SOURCE_HOST"} {
		if strings.Contains(s56, bad) {
			t.Errorf("MySQL 5.6's replay has %q:\n%s", bad, s56)
		}
	}
	for _, want := range []string{`ch=""`, "CHANGE MASTER TO MASTER_HOST = 'cloudsql-pitr-store', RELAY_LOG_FILE = '$first'",
		"START SLAVE SQL_THREAD UNTIL RELAY_LOG_FILE = '$last', RELAY_LOG_POS = $until", "SHOW SLAVE STATUS", "Slave_SQL_Running"} {
		if !strings.Contains(s56, want) {
			t.Errorf("MySQL 5.6's replay lacks %q:\n%s", want, s56)
		}
	}
}

// TestRelayPrepareScript (#2550): the replay's relay log is the channel's
// on 8.0, 8.4 and 5.7, and on MySQL 5.6 the default channel's, which is
// reset first and whose index is the server's relay_log_index.
func TestRelayPrepareScript(t *testing.T) {
	for _, v := range []string{"MYSQL_8_4", "MYSQL_5_7"} {
		s := relayPrepareScript(v)
		for _, want := range []string{`rm -f "$d/$b"-cloudsqlpitr.[0-9]*`, `ix="$b-cloudsqlpitr.index"`, `echo "$ix"`} {
			if !strings.Contains(s, want) {
				t.Errorf("%s's prepare lacks %q:\n%s", v, want, s)
			}
		}
		if strings.Contains(s, "RESET REPLICA") || strings.Contains(s, "RELAY_") {
			t.Errorf("%s's prepare resets the server's replication, or is unfilled:\n%s", v, s)
		}
	}
	s := sqladmin.MySQLDialect("MYSQL_5_6", relayPrepareScript("MYSQL_5_6"))
	for _, want := range []string{"RESET SLAVE ALL", `rm -f "$d/$b".[0-9]*`, "SELECT @@relay_log_index", `ix="$b.index"`} {
		if !strings.Contains(s, want) {
			t.Errorf("MySQL 5.6's prepare lacks %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "cloudsqlpitr") || strings.Contains(s, "RELAY_") {
		t.Errorf("MySQL 5.6's prepare names a channel, or is unfilled:\n%s", s)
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

// fakeBinlog is a binary log of events of the given types and sizes.
func fakeBinlog(events ...[2]int) []byte {
	raw := []byte("\xfebin")
	for _, e := range events {
		ev := make([]byte, e[1])
		ev[4] = byte(e[0])
		binary.LittleEndian.PutUint32(ev[9:13], uint32(e[1]))
		binary.LittleEndian.PutUint32(ev[13:17], uint32(len(raw)+e[1]))
		raw = append(raw, ev...)
	}
	return raw
}

// TestRelayStop (#2550): a stop at a file's first transaction, after only
// its format description and previous GTIDs (MySQL 5.6's offsets: 120,
// 191), moves to the previous file's Rotate event, which MySQL 5.6's
// applier stops before; any other stop stays.
func TestRelayStop(t *testing.T) {
	dir := t.TempDir()
	// 4 FD 116 | 120 prev GTIDs 31 | 151 GTID 48 | 199 query 108 | 307 rotate 47
	first := fakeBinlog([2]int{15, 116}, [2]int{35, 31}, [2]int{33, 48}, [2]int{2, 108}, [2]int{4, 47})
	// 4 FD 116 | 120 prev GTIDs 71 | 191 GTID 48 | 239 query 215 | 454 rotate 47
	second := fakeBinlog([2]int{15, 116}, [2]int{35, 71}, [2]int{33, 48}, [2]int{2, 215}, [2]int{4, 47})
	for n, raw := range map[string][]byte{"mysql-bin.000001": first, "mysql-bin.000002": second} {
		if err := os.WriteFile(filepath.Join(dir, n), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	span := []string{"mysql-bin.000001", "mysql-bin.000002"}
	got, pos, err := relayStop(dir, span, 191)
	if err != nil || !reflect.DeepEqual(got, span[:1]) || pos != 307 {
		t.Errorf("relayStop at the second file's first transaction: %v %d %v, want [mysql-bin.000001] 307", got, pos, err)
	}
	if got, pos, err := relayStop(dir, span, 454); err != nil || !reflect.DeepEqual(got, span) || pos != 454 {
		t.Errorf("relayStop past a transaction: %v %d %v, want it unchanged", got, pos, err)
	}
	if got, pos, err := relayStop(dir, span[:1], 151); err != nil || len(got) != 1 || pos != 151 {
		t.Errorf("relayStop in one file: %v %d %v, want it unchanged", got, pos, err)
	}
	if binlogHeaderOnly(second, 239) || !binlogHeaderOnly(second, 191) || binlogHeaderOnly(second, 150) {
		t.Error("binlogHeaderOnly: wrong")
	}
	if at, ok := binlogRotateAt(second[:len(second)-47]); ok {
		t.Errorf("binlogRotateAt on a file still being written: %d, want none", at)
	}
}
