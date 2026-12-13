package main

// A MySQL point-in-time recovery replayed from the backup store (#2478).
// Once an instance's transaction log is switched to Cloud Storage
// (#2422), "Cloud SQL uses transaction logs from Cloud Storage for PITR",
// and the copies it keeps on disk are "for replication purposes", kept
// only for the shorter of transactionLogRetentionDays and the
// expire_logs_days or binlog_expire_logs_seconds flags (configure-pitr,
// "Transaction log storage and configuration after the switch", read
// 2026-12-05). So a recovery into a range whose binary logs are gone from
// the server's disk replays the store's copies alone.
//
// The mysql images have no mysqlbinlog (and it is GPL), so the replay is
// MySQL's own applier reading the store's files as relay logs: they are
// copied into the clone as the relay log of a replication channel of
// their own, which the clone's applier runs from the base's position
// until the stop position (CHANGE REPLICATION SOURCE TO RELAY_LOG_FILE,
// RELAY_LOG_POS, then START REPLICA SQL_THREAD UNTIL RELAY_LOG_FILE,
// RELAY_LOG_POS). A binary log and a relay log share a format, and a copy
// keeps the source's positions, so the stop found in the store's copy is
// where the applier stops. MySQL 5.6 has no replication channels: its
// clone's default channel takes the store's files as its relay log
// instead (#2550), which 5.6's CHANGE MASTER TO RELAY_LOG_FILE and START
// SLAVE SQL_THREAD UNTIL RELAY_LOG_FILE also take.

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// mysqlRelayChannel is the clone's replication channel for the replay.
const mysqlRelayChannel = "cloudsqlpitr"

// storeBinlogs are the binary logs shipped into the store dir, in order.
func storeBinlogs(dir string) ([]string, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var names []string
	for _, e := range ents {
		if !e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// mergeLogs is the sorted union of two lists of binary log names: the
// store's and the server's, either of which may have dropped the oldest.
func mergeLogs(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range append(append([]string{}, a...), b...) {
		if l != "" && !seen[l] {
			seen[l] = true
			out = append(out, l)
		}
	}
	sort.Strings(out)
	return out
}

// relaySpan is the binary logs from first to last of logs, in order, and
// whether the store holds every one of them.
func relaySpan(logs, store []string, first, last string) ([]string, bool) {
	in := map[string]bool{}
	for _, s := range store {
		in[s] = true
	}
	var span []string
	for _, l := range logs {
		if l < first || l > last {
			continue
		}
		if !in[l] {
			return nil, false
		}
		span = append(span, l)
	}
	if len(span) == 0 || span[0] != first || span[len(span)-1] != last {
		return nil, false
	}
	return span, true
}

// relaySuffix is what the replay's relay log adds to the server's relay
// log basename: the channel's name, or nothing on MySQL 5.6, which has no
// channels and replays through its one default channel (#2550).
func relaySuffix(version string) string {
	if version == "MYSQL_5_6" {
		return ""
	}
	return "-" + mysqlRelayChannel
}

// relayStop moves a stop that is a file's first transaction, with only
// the file's header events (its format description and previous GTIDs)
// before it, to the previous file's closing Rotate event, and drops that
// file from span: the same point in the log. MySQL 5.6's applier checks
// START SLAVE UNTIL RELAY_LOG_POS only once it has passed the header of a
// file it opened, so it would apply the first transaction before stopping
// (seen in TestCloudSQLPITRFromStoreLegacy2550, #2550); before a Rotate
// event every version stops.
func relayStop(dir string, span []string, stopPos int64) ([]string, int64, error) {
	if len(span) < 2 {
		return span, stopPos, nil
	}
	last, err := os.ReadFile(filepath.Join(dir, span[len(span)-1]))
	if err != nil {
		return nil, 0, err
	}
	if !binlogHeaderOnly(last, stopPos) {
		return span, stopPos, nil
	}
	prev, err := os.ReadFile(filepath.Join(dir, span[len(span)-2]))
	if err != nil {
		return nil, 0, err
	}
	at, ok := binlogRotateAt(prev)
	if !ok {
		return span, stopPos, nil
	}
	return span[:len(span)-1], at, nil
}

// Binary log event types a file starts with, before any transaction.
const (
	binlogRotateEvent            = 4
	binlogFormatDescriptionEvent = 15
	binlogPreviousGTIDsEvent     = 35
)

// binlogHeaderOnly is whether every event of the binary log raw before pos
// is a header event, and pos is an event's start.
func binlogHeaderOnly(raw []byte, pos int64) bool {
	if len(raw) < 4 || string(raw[:4]) != "\xfebin" {
		return false
	}
	off := int64(4)
	for off < pos && off+binlogHeaderLen <= int64(len(raw)) {
		typ := raw[off+4]
		size := int64(binary.LittleEndian.Uint32(raw[off+9 : off+13]))
		if size < binlogHeaderLen || (typ != binlogFormatDescriptionEvent && typ != binlogPreviousGTIDsEvent) {
			return false
		}
		off += size
	}
	return off == pos
}

// binlogRotateAt is the offset of the Rotate event that closes the binary
// log raw, its last event.
func binlogRotateAt(raw []byte) (int64, bool) {
	if len(raw) < 4 || string(raw[:4]) != "\xfebin" {
		return 0, false
	}
	off, lastOff, lastTyp := int64(4), int64(-1), byte(0)
	for off+binlogHeaderLen <= int64(len(raw)) {
		size := int64(binary.LittleEndian.Uint32(raw[off+9 : off+13]))
		if size < binlogHeaderLen || off+size > int64(len(raw)) {
			break
		}
		lastOff, lastTyp = off, raw[off+4]
		off += size
	}
	if lastTyp != binlogRotateEvent || off != int64(len(raw)) {
		return 0, false
	}
	return lastOff, true
}

// relayName is the clone's name for the i'th (from 1) file of the replay:
// the channel's relay log, whose basename is the server's relay log
// basename and the channel's name (on 5.6, the server's own relay log).
func relayName(base, version string, i int) string {
	return fmt.Sprintf("%s%s.%06d", base, relaySuffix(version), i)
}

// mysqlRelayPrepare prints the clone's relay log directory, basename and
// the replay's index file, and clears any relay log of the replay left
// there. RELAY_SUFFIX is relaySuffix's; RELAY_INDEX prints the index's
// name; RELAY_RESET readies 5.6's default channel.
const mysqlRelayPrepare = `set -e
` + mysqlRootEnv + `q() { mysql $MYSQL_LOCAL -N -B -e "$1"; }
RELAY_RESET
rb=$(q 'SELECT @@relay_log_basename')
d=$(dirname "$rb"); b=$(basename "$rb")
rm -f "$d/$b"RELAY_SUFFIX.[0-9]*
ix=RELAY_INDEX
rm -f "$d/$ix"
echo "$d"; echo "$b"; echo "$ix"`

// relayPrepareScript is mysqlRelayPrepare as version runs it. A MySQL 5.6
// clone replays through its default channel: whatever replication it has
// is reset, and the index is the server's relay_log_index.
func relayPrepareScript(version string) string {
	reset, index := "", `"$b`+relaySuffix(version)+`.index"`
	if version == "MYSQL_5_6" {
		reset = `q "STOP REPLICA" 2>/dev/null || true; q "RESET REPLICA ALL" 2>/dev/null || true`
		index = `$(basename "$(q 'SELECT @@relay_log_index')"); case "$ix" in ""|NULL|.) ix="$b.index";; esac`
	}
	return strings.NewReplacer("RELAY_RESET", reset, "RELAY_SUFFIX", relaySuffix(version), "RELAY_INDEX", index).Replace(mysqlRelayPrepare)
}

// mysqlRelayReplay applies the relay log the files were copied into:
// $1 the directory, $2 the channel's index, $3 the first file and $4 the
// base's position in it, $5 the last file and $6 the stop position in it,
// $7 the clone's server_id; the files follow, in order. It waits for the
// applier to stop at the stop position.
const mysqlRelayReplay = `set -e
` + mysqlRootEnv + `q() { mysql $MYSQL_LOCAL -N -B -e "$1"; }
d=$1; idx=$2; first=$3; pos=$4; last=$5; until=$6; sid=$7; shift 7
: > "$d/$idx"
for f in "$@"; do chown mysql:mysql "$d/$f" 2>/dev/null || true; echo "./$f" >> "$d/$idx"; done
chown mysql:mysql "$d/$idx" 2>/dev/null || true
ch="CHANNEL_CLAUSE"
done_() { q "STOP REPLICA SQL_THREAD $ch" 2>/dev/null || true; q "RESET REPLICA ALL $ch" 2>/dev/null || true; }
q "SET GLOBAL server_id = $sid"
LEGACY_REPOSITORIES
q "CHANGE REPLICATION SOURCE TO SOURCE_HOST = 'cloudsql-pitr-store', RELAY_LOG_FILE = '$first', RELAY_LOG_POS = $pos $ch"
q "START REPLICA SQL_THREAD UNTIL RELAY_LOG_FILE = '$last', RELAY_LOG_POS = $until $ch"
i=0
while :; do
  st=$(mysql $MYSQL_LOCAL -e "SHOW REPLICA STATUS $ch\G")
  sql=$(echo "$st" | sed -n 's/^ *Replica_SQL_Running: //p')
  err=$(echo "$st" | sed -n 's/^ *Last_SQL_Error: //p')
  [ -z "$err" ] || { done_; echo "replay: $err" >&2; exit 1; }
  if [ "$sql" = No ]; then
    file=$(echo "$st" | sed -n 's/^ *Relay_Log_File: //p'); at=$(echo "$st" | sed -n 's/^ *Relay_Log_Pos: //p')
    done_
    [ "$file" = "$last" ] && [ "$at" = "$until" ] || { echo "replay stopped at $file:$at, not $last:$until" >&2; exit 1; }
    exit 0
  fi
  i=$((i+1)); [ $i -lt 600 ] || { done_; echo "replay did not reach $last:$until" >&2; exit 1; }
  sleep 0.5
done`

// mysqlLegacyRepositories readies a MySQL 5.7 clone for a channel: 5.7
// keeps the replication repositories in files by default, and allows a
// channel other than the default only with them in tables.
const mysqlLegacyRepositories = `q "SET GLOBAL master_info_repository = 'TABLE'"; q "SET GLOBAL relay_log_info_repository = 'TABLE'"`

// relayReplayScript is mysqlRelayReplay as version runs it: on the
// channel, or on MySQL 5.6 the default channel, which has no FOR CHANNEL.
func relayReplayScript(version string) string {
	legacy, ch := "", "FOR CHANNEL '"+mysqlRelayChannel+"'"
	switch version {
	case "MYSQL_5_7":
		legacy = mysqlLegacyRepositories
	case "MYSQL_5_6":
		ch = ""
	}
	return strings.NewReplacer("LEGACY_REPOSITORIES", legacy, "CHANNEL_CLAUSE", ch).Replace(mysqlRelayReplay)
}

// relayReplay copies the store's files span, which run from the base's
// file to the stop's, into dst as its replay channel's relay log, and
// applies them from basePos to stopPos.
func (d *sqlDumper) relayReplay(ctx context.Context, src, dst sqladmin.DumpTarget, span []string, basePos, stopPos int64, serverID uint32) error {
	var out bytes.Buffer
	if err := d.sh(ctx, dst, nil, &out, relayPrepareScript(dst.Version)); err != nil {
		return fmt.Errorf("ready %s's relay log: %w", dst.Instance, err)
	}
	f := strings.Fields(out.String())
	if len(f) != 3 {
		return fmt.Errorf("ready %s's relay log: %q", dst.Instance, out.String())
	}
	dir, base, index := f[0], f[1], f[2]
	names := make([]string, len(span))
	for i, l := range span {
		names[i] = relayName(base, dst.Version, i+1)
		if err := d.pushFile(ctx, dst, filepath.Join(src.LogStore, l), dir, names[i]); err != nil {
			return fmt.Errorf("copy %s from the store into %s: %w", l, dst.Instance, err)
		}
	}
	args := append([]string{dir, index, names[0], strconv.FormatInt(basePos, 10),
		names[len(names)-1], strconv.FormatInt(stopPos, 10), fmt.Sprint(serverID)}, names...)
	if err := d.sh(ctx, dst, nil, io.Discard, relayReplayScript(dst.Version), args...); err != nil {
		return fmt.Errorf("replay the store's binary log into %s: %w", dst.Instance, err)
	}
	return nil
}
