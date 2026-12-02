package bigqueryfront

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// A partition's last write, however long ago (#1458).
//
// BigQuery: PARTITIONS' last_modified_time is "the most recent time that
// data was written to the partition", TABLE_STORAGE's
// storage_last_modified_time "the most recent time that data was written
// to the table", and a partition (or a table that is not partitioned) "not
// modified for 90 consecutive days" is long-term storage
// (https://cloud.google.com/bigquery/docs/information-schema-partitions,
// https://cloud.google.com/bigquery/docs/information-schema-table-storage,
// https://cloud.google.com/bigquery/pricing#storage). The engine records
// every write to a table (DML, MERGE, TRUNCATE TABLE, tabledata.insertAll,
// loads, copies, query destinations, a partition's delete) in the table's
// change table (googlesqlite patch 0036), seven days of them, and since
// googlesqlite patch 0090 moves each record the change table lets go of
// (its own seven days, or the front's time travel window,
// changehistoryretention.go) to the table's kept table, in the database,
// so it is there after a restart. A partition's last write is the latest
// record of the two whose row is in it. The kept table is compacted, when
// read, to the latest record of each partition but those still in the
// fail-safe period, which TABLE_STORAGE's fail_safe_physical_bytes counts
// (keptCompact). A table whose change table let go of records before patch
// 0090 has lost them: where no record of a partition is left, its last
// write is unknown (NULL).

// keptTableSuffix ends the name of a table's kept table in the engine
// (googlesqlite patch 0090).
const keptTableSuffix = "$kept" + changeTableSuffix

// failSafeHours is BigQuery's fail-safe period, after the time travel
// window: "BigQuery retains deleted data for an additional seven days"
// (https://cloud.google.com/bigquery/docs/time-travel#fail-safe).
const failSafeHours = 7 * 24

// keptWrites is the subquery of the records of table's kept table, as
// changeWrites is of its change table, or "" when it has none (a table with
// no change table, or an engine before googlesqlite patch 0090).
func (f front) keptWrites(r *http.Request, project, dataset, table string, partitionTime bool) string {
	path := quotePath([]string{project, dataset, table + keptTableSuffix})
	if _, msg := f.scalar(r, writesProbe(path, partitionTime)); msg != "" {
		return ""
	}
	return "(SELECT " + writesColumns(partitionTime) + " FROM " + path + ")"
}

// allWrites is the subquery (pid, t, k) of every write record of table the
// engine holds, its change table's and its kept table's: the partition of
// the row written (pid, an expression of the table's columns), the time
// and the _CHANGE_TYPE; or "" when it holds none.
func (f front) allWrites(r *http.Request, project, dataset, table string, pm partitionMeta, pid string) string {
	return f.allWritesWith(r, project, dataset, table, pm, pid, "")
}

// allWritesWith is allWrites with the columns extra (", expr AS name"),
// expressions of the row written, after k.
func (f front) allWritesWith(r *http.Request, project, dataset, table string, pm partitionMeta, pid, extra string) string {
	var parts []string
	for _, src := range []string{f.changeWrites(r, project, dataset, table, pm.ingestion()), f.keptWrites(r, project, dataset, table, pm.ingestion())} {
		if src != "" {
			parts = append(parts, "SELECT "+pid+" AS pid, _CHANGE_TIMESTAMP AS t, _CHANGE_TYPE AS k"+extra+" FROM "+src)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	q := parts[0]
	for _, p := range parts[1:] {
		q += " UNION ALL " + p
	}
	return "(" + q + ")"
}

// lastWrites is the subquery (pid, t) of each partition's last write of
// table (above), pid NULL for a table that is not partitioned, or "" when
// the engine holds no record of its writes. It compacts the kept table
// first (keptCompact).
func (f front) lastWrites(r *http.Request, project, dataset, table string, pm partitionMeta, pid string, hours int64) string {
	f.keptCompact(r, project, dataset, table, pm, pid, hours)
	all := f.allWrites(r, project, dataset, table, pm, pid)
	if all == "" {
		return ""
	}
	return "(SELECT pid, MAX(t) AS t FROM " + all + " GROUP BY 1)"
}

// keptCompact deletes, of table's kept table, every record but the latest
// of each partition (by pid) and those within the time travel window and
// the fail-safe period after it (hours of the window, then
// failSafeHours), whose deleted rows TABLE_STORAGE counts. It runs only
// when there is such a record, and a failure leaves the table as it is:
// the reads are the same either way.
func (f front) keptCompact(r *http.Request, project, dataset, table string, pm partitionMeta, pid string, hours int64) {
	kept := f.keptWrites(r, project, dataset, table, pm.ingestion())
	if kept == "" {
		return
	}
	path, ranked, count, before := f.keptCompactQuery(r, project, dataset, table, pm, pid, hours)
	if n, ok := f.scalarInt(r, count); !ok || n == 0 {
		return
	}
	old := fmt.Sprintf("googlesqlite_change_micros < %d", before)
	_ = f.runDML(r, "DELETE FROM "+path+" WHERE "+old+" AND rowid IN (SELECT cloudburrow_order FROM "+ranked+" WHERE cloudburrow_rank > 1)")
}

// keptCompactQuery is, of keptCompact, the kept table's path, its records
// ranked, the query counting those it deletes, and the time before which
// they are (microseconds), by the front's clock (nowOf).
func (f front) keptCompactQuery(r *http.Request, project, dataset, table string, pm partitionMeta, pid string, hours int64) (path, ranked, count string, before int64) {
	path = quotePath([]string{project, dataset, table + keptTableSuffix})
	before = f.nowOf(r).Add(-time.Duration(hours+failSafeHours) * time.Hour).UnixMicro()
	// __UNPARTITIONED__ keeps the latest record of each row it held
	// (unpartitionedTiers, below).
	by := pid
	if key := rowKeyExpr(pm); key != "" {
		by += ", IF(" + pid + " = '__UNPARTITIONED__', " + key + ", NULL)"
	}
	ranked = "(SELECT rowid AS cloudburrow_order, googlesqlite_change_micros AS cloudburrow_micros, ROW_NUMBER() OVER (PARTITION BY " + by +
		" ORDER BY googlesqlite_change_micros DESC, rowid DESC) AS cloudburrow_rank FROM " + path + ")"
	count = "SELECT COUNT(*) FROM " + ranked + " WHERE cloudburrow_rank > 1 AND cloudburrow_micros < " + strconv.FormatInt(before, 10)
	return path, ranked, count, before
}

// tierBytes are TABLE_STORAGE's active_logical_bytes and
// long_term_logical_bytes of a table made 90 days ago or more, as SQL: the
// logical bytes (bytes, an expression of a row's columns) of its
// partitions written in the last 90 days, and of those not, by each
// partition's last write (lastWrites); both NULL when a partition holding
// rows has no write the engine still holds (above).
func (f front) tierBytes(r *http.Request, project, dataset, table string, pm partitionMeta, bytes string, hours int64) (active, long string) {
	id, ok := partitionIDExpr(pm)
	if !ok || bytes == "" {
		return "NULL", "NULL"
	}
	pid := id
	if pid == "" {
		pid = "CAST(NULL AS STRING)"
	}
	last := f.lastWrites(r, project, dataset, table, pm, pid, hours)
	if last == "" {
		return "NULL", "NULL"
	}
	path := quotePath([]string{project, dataset, table})
	cut := "TIMESTAMP_MICROS(" + strconv.FormatInt(f.now().Add(-90*24*time.Hour).UnixMicro(), 10) + ")"
	got, msg := f.scalars(r, "SELECT IFNULL(SUM(IF(w.t > "+cut+", p.b, 0)), 0), IFNULL(SUM(IF(w.t <= "+cut+", p.b, 0)), 0), COUNTIF(w.t IS NULL) FROM "+
		"(SELECT "+pid+" AS pid, IFNULL(SUM("+bytes+"), 0) AS b FROM "+path+" GROUP BY 1) AS p LEFT JOIN "+last+
		" AS w ON p.pid = w.pid OR p.pid IS NULL AND w.pid IS NULL", 3)
	if msg != "" || got[2] > 0 {
		return "NULL", "NULL"
	}
	// __UNPARTITIONED__'s rows by their own last writes, when it holds
	// both tiers (unpartitionedTiers): its partition's last write made all
	// of it active.
	if tiers, ok := f.unpartitionedTiers(r, project, dataset, table, pm, pid, bytes); ok {
		got[0] -= tiers[1].bytes
		got[1] += tiers[1].bytes
	}
	return strconv.FormatInt(got[0], 10), strconv.FormatInt(got[1], 10)
}

// The __UNPARTITIONED__ partition of a table partitioned by a column or an
// integer range when it holds both active and long-term data (#1458).
//
// BigQuery: a query of PARTITIONS has "one row for each partition. The
// exception is when there is a combination of long-term and active storage
// tier data in the __UNPARTITIONED__ partition. In that case, the view
// returns two rows for the __UNPARTITIONED__ partition, one for each
// storage tier"; a partition "not modified for 90 consecutive days" is
// long-term storage
// (https://docs.cloud.google.com/bigquery/docs/information-schema-partitions,
// read 2026-11-29). Which of __UNPARTITIONED__'s rows are long-term the
// page does not say; CloudBurrow takes each row's own last write, the
// latest insert or update record the engine holds of a row of its values
// (the n-th of identical rows the n-th latest), long-term when 90 days
// old (UNVERIFIED, docs re-read 2026-11-29: the page names no rule for
// the rows of one partition). Each tier's row has its rows, logical bytes
// and latest write. A row with no record left (one let go of before
// googlesqlite patch 0090, or the older of identical rows the kept table
// compacted) leaves the partition one row, as before. An ingestion-time
// partitioned table's __UNPARTITIONED__ is its streaming buffer, minutes
// old.

// tierPart is one storage tier's part of __UNPARTITIONED__.
type tierPart struct {
	tier              string
	rows, bytes, last int64 // last: the latest write, in microseconds
}

// rowKeyExpr is the SQL of a row's values as one STRING, of a table with
// pm partitioned by a column or an integer range, or "" for another.
func rowKeyExpr(pm partitionMeta) string {
	if pm.ingestion() || pm.TimePartitioning == nil && pm.RangePartitioning == nil || len(pm.Schema.Fields) == 0 {
		return ""
	}
	cols := make([]string, len(pm.Schema.Fields))
	for i, fl := range pm.Schema.Fields {
		cols[i] = quoteName(fl.Name)
	}
	return "TO_JSON_STRING(STRUCT(" + strings.Join(cols, ", ") + "))"
}

// unpartitionedTiers returns the ACTIVE and LONG_TERM parts of table's
// __UNPARTITIONED__ (above), pid its partition_id expression and bytes a
// row's logical bytes, when it holds rows of both whose writes the engine
// holds every one of.
func (f front) unpartitionedTiers(r *http.Request, project, dataset, table string, pm partitionMeta, pid, bytes string) ([2]tierPart, bool) {
	var out [2]tierPart
	key := rowKeyExpr(pm)
	if key == "" || bytes == "" {
		return out, false
	}
	all := f.allWritesWith(r, project, dataset, table, pm, pid, ", "+key+" AS cloudburrow_key")
	if all == "" {
		return out, false
	}
	path := quotePath([]string{project, dataset, table})
	cut := "TIMESTAMP_MICROS(" + strconv.FormatInt(f.now().Add(-90*24*time.Hour).UnixMicro(), 10) + ")"
	rows := "(SELECT cloudburrow_key, cloudburrow_b, ROW_NUMBER() OVER (PARTITION BY cloudburrow_key ORDER BY cloudburrow_b) AS cloudburrow_n FROM " +
		"(SELECT " + key + " AS cloudburrow_key, " + bytes + " AS cloudburrow_b FROM " + path + " WHERE " + pid + " = '__UNPARTITIONED__'))"
	writes := "(SELECT cloudburrow_key, t, ROW_NUMBER() OVER (PARTITION BY cloudburrow_key ORDER BY t DESC) AS cloudburrow_n FROM " + all +
		" WHERE pid = '__UNPARTITIONED__' AND k != 'DELETE')"
	got, msg := f.scalars(r, "SELECT COUNTIF(w.t > "+cut+"), IFNULL(SUM(IF(w.t > "+cut+", p.cloudburrow_b, 0)), 0), "+
		"IFNULL(UNIX_MICROS(MAX(IF(w.t > "+cut+", w.t, NULL))), 0), COUNTIF(w.t <= "+cut+"), "+
		"IFNULL(SUM(IF(w.t <= "+cut+", p.cloudburrow_b, 0)), 0), IFNULL(UNIX_MICROS(MAX(IF(w.t <= "+cut+", w.t, NULL))), 0), "+
		"COUNTIF(w.t IS NULL) FROM "+rows+" AS p LEFT JOIN "+writes+" AS w ON p.cloudburrow_key = w.cloudburrow_key AND "+
		"p.cloudburrow_n = w.cloudburrow_n", 7)
	if msg != "" || got[6] > 0 || got[0] == 0 || got[3] == 0 {
		return out, false
	}
	out[0] = tierPart{tier: "ACTIVE", rows: got[0], bytes: got[1], last: got[2]}
	out[1] = tierPart{tier: "LONG_TERM", rows: got[3], bytes: got[4], last: got[5]}
	return out, true
}

// failSafeBytesExpr is the SQL, over allWrites, of the logical bytes of a
// table's rows deleted or replaced after the time travel window's last
// hours and within the fail-safe period before it: "deleted or changed
// data retained after the time-travel window"
// (https://cloud.google.com/bigquery/docs/information-schema-table-storage).
func failSafeBytesExpr(bytes string, hours int64) string {
	h := strconv.FormatInt(hours, 10)
	return "IFNULL(SUM(IF(_CHANGE_TYPE = 'DELETE' AND _CHANGE_TIMESTAMP < TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL " + h +
		" HOUR) AND _CHANGE_TIMESTAMP >= TIMESTAMP_SUB(CURRENT_TIMESTAMP(), INTERVAL " + strconv.FormatInt(hours+failSafeHours, 10) +
		" HOUR), " + bytes + ", 0)), 0)"
}
