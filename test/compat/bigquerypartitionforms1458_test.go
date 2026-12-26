//go:build compat

package compat

import (
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"cloud.google.com/go/bigquery"
)

// TestBigQueryPartitionDecoratorRefusals (#1458): two partition decorator
// forms BigQuery documents no write for, refused 400 before anything is
// written (both UNVERIFIED: docs re-read 2026-11-30). tabledata.insertAll
// into a partition of a table partitioned by a DATE column or an integer
// range: "Streaming using a partition decorator is only supported for
// daily partitioned tables", where it overrides an ingestion-time
// partitioned table's "date inference"
// (https://docs.cloud.google.com/bigquery/docs/streaming-data-into-bigquery);
// the message is the one users report BigQuery answering. A load, query
// or copy job into `$__UNPARTITIONED__` of an ingestion-time partitioned
// table, which holds only rows "in the streaming buffer" (same page),
// where no job's rows are. Through the official Go client and bq (`bq
// insert`, `bq query --destination_table`, `bq load`). Measured first:
// each was 501.
//
// covers: bigquery.tabledata.insertAll, bigquery.jobs.insert, bigquery.tables.get
func TestBigQueryPartitionDecoratorRefusals(t *testing.T) {
	h := New(t)
	c, project := bigqueryClient(t, h)
	ctx := h.Context()
	ds := validationDataset(t, h, c)
	d := ds.DatasetID
	p := func(table string) string { return "`" + d + "." + table + "`" }
	exec := func(sql string) {
		t.Helper()
		if err := bqRun(ctx, c, sql, false); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	count := func(table string) []string {
		t.Helper()
		return queryRows(t, ctx, c, "", "", "SELECT CAST(COUNT(*) AS STRING) FROM "+p(table))
	}
	type row struct {
		N int64  `bigquery:"n"`
		D string `bigquery:"d"`
	}

	exec("CREATE TABLE " + p("fd") + " (n INT64, d DATE) PARTITION BY d")
	exec("CREATE TABLE " + p("fr") + " (n INT64, d DATE) PARTITION BY RANGE_BUCKET(n, GENERATE_ARRAY(0, 100, 10))")
	for _, dec := range []string{"fd$20240101", "fd$__NULL__", "fd$__UNPARTITIONED__", "fr$10"} {
		err := ds.Table(dec).Inserter().Put(ctx, []row{{11, "2024-01-01"}})
		wantAPIError(t, "insertAll into "+dec, err, http.StatusBadRequest,
			"Streaming to metadata partition of column based partitioning table "+project+":"+d+"."+dec+" is disallowed")
	}
	// A decorator that names no partition is refused as before.
	wantAPIError(t, "insertAll into fd$2024013", ds.Table("fd$2024013").Inserter().Put(ctx, []row{{1, "2024-01-01"}}),
		http.StatusBadRequest, "")
	for _, tbl := range []string{"fd", "fr"} {
		if got := count(tbl); !reflect.DeepEqual(got, []string{"0"}) {
			t.Errorf("%s after the refused inserts: %v rows, want 0", tbl, got)
		}
	}
	// Without the decorator the row streams in.
	if err := ds.Table("fd").Inserter().Put(ctx, []row{{1, "2024-01-01"}}); err != nil {
		t.Fatalf("insertAll into fd: %v", err)
	}

	exec("CREATE TABLE " + p("fi") + " (n INT64) PARTITION BY _PARTITIONDATE")
	exec("INSERT INTO " + p("fi") + " (_PARTITIONTIME, n) VALUES (TIMESTAMP '2024-03-01', 1)")
	const unpart = "Cannot write to the __UNPARTITIONED__ partition"
	q := c.Query("SELECT 2 AS n")
	q.Dst, q.WriteDisposition = ds.Table("fi$__UNPARTITIONED__"), bigquery.WriteAppend
	_, err := q.Run(ctx)
	wantAPIError(t, "query into fi$__UNPARTITIONED__", err, http.StatusBadRequest, unpart)
	q.WriteDisposition = bigquery.WriteTruncate
	_, err = q.Run(ctx)
	wantAPIError(t, "query WRITE_TRUNCATE into fi$__UNPARTITIONED__", err, http.StatusBadRequest, unpart)
	l := ds.Table("fi$__UNPARTITIONED__").LoaderFrom(bigquery.NewReaderSource(strings.NewReader("3\n")))
	_, err = l.Run(ctx)
	wantAPIError(t, "load into fi$__UNPARTITIONED__", err, http.StatusBadRequest, unpart)
	exec("CREATE TABLE " + p("fisrc") + " (n INT64) PARTITION BY _PARTITIONDATE")
	exec("INSERT INTO " + p("fisrc") + " (_PARTITIONTIME, n) VALUES (TIMESTAMP '2024-03-02', 4)")
	cp := ds.Table("fi$__UNPARTITIONED__").CopierFrom(ds.Table("fisrc$20240302"))
	cp.WriteDisposition = bigquery.WriteAppend
	_, err = cp.Run(ctx)
	wantAPIError(t, "copy into fi$__UNPARTITIONED__", err, http.StatusBadRequest, unpart)
	if got := count("fi"); !reflect.DeepEqual(got, []string{"1"}) {
		t.Errorf("fi after the refused jobs: %v rows, want 1", got)
	}
	// Reading it is still allowed.
	if got := count("fi$__UNPARTITIONED__"); !reflect.DeepEqual(got, []string{"0"}) {
		t.Errorf("fi$__UNPARTITIONED__: %v rows, want 0", got)
	}

	endpoint := strings.TrimSuffix(h.Endpoint(EnvBigQuery), "/")
	b := newBqSession(t, nil, "--api", endpoint, "--project_id", project, bqToken(t))
	fail := func(want string, args ...string) {
		t.Helper()
		out, errOut, err := b.run(nil, args...)
		// bq wraps its message at 80 columns.
		if err == nil || !strings.Contains(strings.Join(strings.Fields(out+errOut), " "), want) {
			t.Errorf("bq %s: %v\nstdout:\n%s\nstderr:\n%s\nwant it to fail with %q", strings.Join(args, " "), err, out, errOut, want)
		}
	}
	rows := filepath.Join(t.TempDir(), "rows.json")
	if err := os.WriteFile(rows, []byte(`{"n": 12, "d": "2024-01-01"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fail("is disallowed", "insert", d+".fd$20240101", rows)
	fail(unpart, "query", "--use_legacy_sql=false", "--append_table", "--destination_table", d+".fi$__UNPARTITIONED__", "SELECT 5 AS n")
	csv := filepath.Join(t.TempDir(), "rows.csv")
	if err := os.WriteFile(csv, []byte("6\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fail(unpart, "load", "--source_format=CSV", d+".fi$__UNPARTITIONED__", csv, "n:INTEGER")
	if got := count("fd"); !reflect.DeepEqual(got, []string{"1"}) {
		t.Errorf("fd after bq: %v rows, want 1", got)
	}
	if got := count("fi"); !reflect.DeepEqual(got, []string{"1"}) {
		t.Errorf("fi after bq: %v rows, want 1", got)
	}
}

// TestBigQueryPartitionWriteByName (#1458): a load or query job into a
// partition writes its columns into the table's by name, as a query's
// result is written into a table it appends to (BigQuery's samples in
// https://docs.cloud.google.com/bigquery/docs/managing-table-schemas,
// "Add columns in a query append job"): columns in another order, a
// NULLABLE or REPEATED column left out (NULL, an empty array), a RECORD's
// fields in another order or one left out, and the partitioning column
// left out (NULL, so only `$__NULL__` takes the rows; any other partition
// fails as rows of another partition do). A field added inside a RECORD
// fails without ALLOW_FIELD_ADDITION and stays 501 with it. UNVERIFIED
// (docs re-read 2026-11-30: no page describes such a write). Through the
// official Go client (jobs.insert of query and load jobs) and bq (`bq
// query --append_table`, `bq load`, whose resumable upload of a local
// file is now sent to the emulator's upload path). Measured first: each
// was 501, and every `bq load` of a local file failed.
//
// covers: bigquery.jobs.insert, bigquery.jobs.get, bigquery.tables.get
func TestBigQueryPartitionWriteByName(t *testing.T) {
	h := New(t)
	c, project := bigqueryClient(t, h)
	ctx := h.Context()
	ds := validationDataset(t, h, c)
	d := ds.DatasetID
	p := func(table string) string { return "`" + d + "." + table + "`" }
	if err := bqRun(ctx, c, "CREATE TABLE "+p("wn")+" (n INT64, d DATE, s STRING, tags ARRAY<STRING>, "+
		"r STRUCT<x INT64, y STRING>) PARTITION BY d", false); err != nil {
		t.Fatal(err)
	}
	rows := func() []string {
		t.Helper()
		got := queryRows(t, ctx, c, "", "", "SELECT CONCAT(CAST(n AS STRING), ' ', IFNULL(CAST(d AS STRING), 'null'), ' ', "+
			"IFNULL(s, 'null'), ' ', CAST(ARRAY_LENGTH(tags) AS STRING), ' ', IFNULL(CAST(r.x AS STRING), 'null'), "+
			"' ', IFNULL(r.y, 'null')) FROM "+p("wn"))
		sort.Strings(got)
		return got
	}
	query := func(sql, dst string, opts ...string) error {
		q := c.Query(sql)
		q.Dst, q.WriteDisposition, q.SchemaUpdateOptions = ds.Table(dst), bigquery.WriteAppend, opts
		j, err := q.Run(ctx)
		return waitJob(ctx, j, err)
	}
	must := func(what string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	must("columns in another order", query("SELECT STRUCT('a' AS y, 1 AS x) AS r, ['t'] AS tags, 's1' AS s, "+
		"DATE '2024-01-01' AS d, 1 AS n", "wn$20240101"))
	must("s, tags and r.x left out", query("SELECT DATE '2024-01-01' AS d, 2 AS n, STRUCT('b' AS y) AS r", "wn$20240101"))
	if err := query("SELECT 3 AS n, 's3' AS s", "wn$20240101"); err == nil || !strings.Contains(err.Error(), "different partitions") {
		t.Errorf("the partitioning column left out, into wn$20240101: %v, want the job to fail", err)
	}
	must("the partitioning column left out, into wn$__NULL__", query("SELECT 's4' AS s, 4 AS n", "wn$__NULL__"))
	want := []string{"1 2024-01-01 s1 1 1 a", "2 2024-01-01 null 0 null b", "4 null s4 0 null null"}
	if got := rows(); !reflect.DeepEqual(got, want) {
		t.Errorf("rows: %v, want %v", got, want)
	}
	if err := query("SELECT DATE '2024-01-01' AS d, 5 AS n, STRUCT(5 AS x, 'e' AS y, 5 AS z) AS r", "wn$20240101"); err == nil ||
		!strings.Contains(err.Error(), "Cannot add fields (field: r.z)") {
		t.Errorf("a RECORD field added without ALLOW_FIELD_ADDITION: %v, want the job to fail", err)
	}
	if err := query("SELECT DATE '2024-01-01' AS d, 5 AS n, STRUCT(5 AS x, 'e' AS y, 5 AS z) AS r", "wn$20240101",
		"ALLOW_FIELD_ADDITION"); err == nil || !strings.Contains(err.Error(), "r.z") {
		t.Errorf("a RECORD field added with ALLOW_FIELD_ADDITION: %v, want 501", err)
	}
	if got := rows(); !reflect.DeepEqual(got, want) {
		t.Errorf("rows after the failed jobs: %v, want %v", got, want)
	}

	// A load whose schema gives the columns in another order and leaves
	// some out.
	src := bigquery.NewReaderSource(strings.NewReader(`{"r": {"y": "f", "x": 6}, "d": "2024-01-02", "n": 6}` + "\n"))
	src.SourceFormat = bigquery.JSON
	src.Schema = bigquery.Schema{
		{Name: "r", Type: bigquery.RecordFieldType, Schema: bigquery.Schema{{Name: "y", Type: bigquery.StringFieldType},
			{Name: "x", Type: bigquery.IntegerFieldType}}},
		{Name: "d", Type: bigquery.DateFieldType}, {Name: "n", Type: bigquery.IntegerFieldType}}
	l := ds.Table("wn$20240102").LoaderFrom(src)
	l.WriteDisposition = bigquery.WriteAppend
	j, err := l.Run(ctx)
	must("load in another order", waitJob(ctx, j, err))
	want = append(want, "6 2024-01-02 null 0 6 f")
	sort.Strings(want)
	if got := rows(); !reflect.DeepEqual(got, want) {
		t.Errorf("rows after the load: %v, want %v", got, want)
	}
	md, err := ds.Table("wn").Metadata(ctx)
	if err != nil || len(md.Schema) != 5 || md.Schema[0].Name != "n" || md.Schema[4].Name != "r" ||
		md.Schema[4].Schema[0].Name != "x" {
		t.Errorf("wn's schema: %v, %+v; want n, d, s, tags, r<x, y> as made", err, md)
	}

	// bq.
	endpoint := strings.TrimSuffix(h.Endpoint(EnvBigQuery), "/")
	b := newBqSession(t, nil, "--api", endpoint, "--project_id", project, bqToken(t))
	b.must("query", "--use_legacy_sql=false", "--append_table", "--destination_table", d+".wn$20240103",
		"SELECT 's7' AS s, DATE '2024-01-03' AS d, 7 AS n")
	csv := filepath.Join(t.TempDir(), "rows.csv")
	if err := os.WriteFile(csv, []byte("s8,2024-01-04,8\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	b.must("load", "--source_format=CSV", d+".wn$20240104", csv, "s:STRING,d:DATE,n:INTEGER")
	want = append(want, "7 2024-01-03 s7 0 null null", "8 2024-01-04 s8 0 null null")
	sort.Strings(want)
	if got := rows(); !reflect.DeepEqual(got, want) {
		t.Errorf("rows after bq: %v, want %v", got, want)
	}
	// bq load of a local file into a whole table, which bq uploads to
	// /upload/projects/... (measured first: it failed "unexpected request
	// path", every bq load of a local file did).
	b.must("load", "--source_format=CSV", d+".wplain", csv, "s:STRING,d:DATE,n:INTEGER")
	if got := queryRows(t, ctx, c, "", "", "SELECT CONCAT(s, ' ', CAST(n AS STRING)) FROM "+p("wplain")); !reflect.DeepEqual(got, []string{"s8 8"}) {
		t.Errorf("wplain after bq load: %v, want [s8 8]", got)
	}
}
