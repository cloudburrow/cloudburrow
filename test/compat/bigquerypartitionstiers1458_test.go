//go:build compat

package compat

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
)

// TestBigQueryPartitionsUnpartitionedTiers (#1458): BigQuery documents that
// a query of INFORMATION_SCHEMA.PARTITIONS has "one row for each partition.
// The exception is when there is a combination of long-term and active
// storage tier data in the __UNPARTITIONED__ partition. In that case, the
// view returns two rows for the __UNPARTITIONED__ partition, one for each
// storage tier"
// (https://docs.cloud.google.com/bigquery/docs/information-schema-partitions,
// read 2026-11-29). A DATE-partitioned and an integer-range partitioned
// table each get a row of __UNPARTITIONED__ (out of range), another 20 days
// on, then, 91 days after, a third: PARTITIONS (jobs.query, jobs.insert and `bq query`) gives
// __UNPARTITIONED__ a LONG_TERM row of the two old ones and an ACTIVE row
// of the new, each with its rows, logical bytes and last write, and
// TABLE_STORAGE's active and long-term logical bytes split the same way;
// once the old row is deleted, one ACTIVE row. Measured first: one
// __UNPARTITIONED__ row, ACTIVE, of both rows.
//
// covers: bigquery.jobs.query, bigquery.jobs.insert
func TestBigQueryPartitionsUnpartitionedTiers(t *testing.T) {
	h := New(t)
	c, project := bigqueryClient(t, h)
	ctx := h.Context()
	ds := validationDataset(t, h, c)
	d := ds.DatasetID
	exec := func(sql string) {
		t.Helper()
		if err := bqRun(ctx, c, sql, false); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	now := func() time.Time { t.Helper(); return advanceBigQueryClock(t, h, 0) }
	within := func(what string, v bigquery.Value, from, to time.Time) {
		t.Helper()
		got, _ := v.(time.Time)
		if got.IsZero() || got.Before(from) || got.After(to) {
			t.Errorf("%s: %v, want between %v and %v", what, v, from, to)
		}
	}
	// partitions are table's PARTITIONS rows, by partition_id and tier:
	// total_rows, total_logical_bytes, last_modified_time.
	partitions := func(table string, insert bool) map[string][]bigquery.Value {
		t.Helper()
		_, rows, err := infoSchemaRead(ctx, c, "SELECT partition_id, storage_tier, total_rows, total_logical_bytes, last_modified_time FROM "+
			d+".INFORMATION_SCHEMA.PARTITIONS WHERE table_name = '"+table+"'", insert)
		if err != nil {
			t.Fatalf("insert=%v: PARTITIONS of %s: %v", insert, table, err)
		}
		out := map[string][]bigquery.Value{}
		for _, r := range rows {
			k := fmt.Sprint(r[0], " ", r[1])
			if out[k] != nil {
				t.Errorf("insert=%v: PARTITIONS of %s: two rows of %s", insert, table, k)
			}
			out[k] = r[2:]
		}
		return out
	}

	// 16 logical bytes a row of ut (INT64, DATE), 8 of ur (INT64).
	exec("CREATE TABLE `" + d + ".ut` (n INT64, dt DATE) PARTITION BY dt")
	exec("CREATE TABLE `" + d + ".ur` (n INT64) PARTITION BY RANGE_BUCKET(n, GENERATE_ARRAY(0, 100, 10))")
	exec("INSERT INTO `" + d + ".ut` VALUES (1, '1900-01-01'), (2, '2024-01-01')")
	exec("INSERT INTO `" + d + ".ur` VALUES (500), (5)")
	// 20 days on, a second old row: the kept table holds two records of
	// __UNPARTITIONED__ past the time travel window and fail-safe, which it
	// keeps both of, a row's each.
	advanceBigQueryClock(t, h, 20*24*time.Hour)
	w0 := now()
	exec("INSERT INTO `" + d + ".ut` VALUES (4, '1902-01-01')")
	exec("INSERT INTO `" + d + ".ur` VALUES (600)")
	w0end := now()
	advanceBigQueryClock(t, h, 91*24*time.Hour)
	w1 := now()
	exec("INSERT INTO `" + d + ".ut` VALUES (3, '1901-01-01')")
	exec("INSERT INTO `" + d + ".ur` VALUES (-7)")
	w1end := now()

	for _, insert := range []bool{false, true} {
		for _, tc := range []struct {
			table, part string
			bytes       int64
		}{{"ut", "20240101", 16}, {"ur", "0", 8}} {
			got := partitions(tc.table, insert)
			old, cur, other := got["__UNPARTITIONED__ LONG_TERM"], got["__UNPARTITIONED__ ACTIVE"], got[tc.part+" LONG_TERM"]
			if len(got) != 3 || old == nil || cur == nil || other == nil {
				t.Fatalf("insert=%v: PARTITIONS of %s 91 days on: %v, want __UNPARTITIONED__ LONG_TERM and ACTIVE, %s LONG_TERM",
					insert, tc.table, got, tc.part)
			}
			if old[0] != int64(2) || old[1] != 2*tc.bytes || cur[0] != int64(1) || cur[1] != tc.bytes {
				t.Errorf("insert=%v: %s's __UNPARTITIONED__ rows and bytes: LONG_TERM %v, ACTIVE %v, want 2 rows of %d and 1 of %d",
					insert, tc.table, old, cur, 2*tc.bytes, tc.bytes)
			}
			within(tc.table+" __UNPARTITIONED__ LONG_TERM last_modified_time", old[2], w0, w0end)
			within(tc.table+" __UNPARTITIONED__ ACTIVE last_modified_time", cur[2], w1, w1end)
		}
		_, rows, err := infoSchemaRead(ctx, c, "SELECT table_name, total_logical_bytes, active_logical_bytes, long_term_logical_bytes "+
			"FROM `region-us`.INFORMATION_SCHEMA.TABLE_STORAGE WHERE table_schema = '"+d+"' ORDER BY table_name", insert)
		if g, want := fmt.Sprint(rows), "[[ur 32 8 24] [ut 64 16 48]]"; err != nil || g != want {
			t.Errorf("insert=%v: TABLE_STORAGE: %s %v, want %s", insert, g, err, want)
		}
	}

	// bq query reads the same two rows.
	endpoint := strings.TrimSuffix(h.Endpoint(EnvBigQuery), "/")
	b := newBqSession(t, nil, "--api", endpoint, "--project_id", project, bqToken(t))
	out := b.must("query", "--use_legacy_sql=false", "--format=json", "SELECT partition_id, storage_tier, total_rows FROM "+d+
		".INFORMATION_SCHEMA.PARTITIONS WHERE table_name = 'ut' AND partition_id = '__UNPARTITIONED__' ORDER BY storage_tier")
	var bqRows []map[string]string
	if err := json.Unmarshal([]byte(out[strings.Index(out, "["):]), &bqRows); err != nil || len(bqRows) != 2 ||
		bqRows[0]["storage_tier"] != "ACTIVE" || bqRows[1]["storage_tier"] != "LONG_TERM" || bqRows[0]["total_rows"] != "1" || bqRows[1]["total_rows"] != "2" {
		t.Errorf("bq query of ut's __UNPARTITIONED__: %v %v (%s), want ACTIVE of a row and LONG_TERM of two", bqRows, err, out)
	}

	// The old rows deleted, __UNPARTITIONED__ is one row, ACTIVE.
	exec("DELETE FROM `" + d + ".ut` WHERE n IN (1, 4)")
	for _, insert := range []bool{false, true} {
		got := partitions("ut", insert)
		if cur := got["__UNPARTITIONED__ ACTIVE"]; len(got) != 2 || cur == nil || cur[0] != int64(1) || got["__UNPARTITIONED__ LONG_TERM"] != nil {
			t.Errorf("insert=%v: PARTITIONS of ut after the delete: %v, want __UNPARTITIONED__ ACTIVE of one row and 20240101", insert, got)
		}
	}
}
