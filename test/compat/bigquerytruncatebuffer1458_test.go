//go:build compat

package compat

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"

	"cloud.google.com/go/bigquery"
)

// TestBigQueryPartitionTruncateKeepsStreamingBuffer (#1458): BigQuery
// documents that "the streaming buffer is retained when you perform a load,
// query, or copy job that overwrites a partition by setting the
// writeDisposition property to WRITE_TRUNCATE"
// (https://docs.cloud.google.com/bigquery/docs/streaming-data-into-bigquery,
// read 2026-11-29). So a row streamed by tabledata.insertAll is still read,
// and tables.get still answers streamingBuffer, after a query, load or copy
// job (official Go client) and a `bq query --replace` and `bq cp -f` replace
// its partition: today's partition of an ingestion-time partitioned table,
// whose buffered rows are in __UNPARTITIONED__ (_PARTITIONTIME NULL), and
// of a table partitioned by a DATE column, whose buffered row of today is
// in its own partition; and __UNPARTITIONED__ of the latter, which holds a
// buffered row of 30 days ago. The rows the jobs replace are gone.
// Measured first: the ingestion-time partitioned table's passed; a query
// job into today's partition of the column-partitioned table, while it had
// buffered rows, failed 500 "Unrecognized name: _PARTITION_BUFFERED", as
// the front checked the job's rows by the condition of the partition's
// reads, and would have deleted the buffered row of today.
//
// covers: bigquery.tabledata.insertAll, bigquery.jobs.insert, bigquery.tables.get
func TestBigQueryPartitionTruncateKeepsStreamingBuffer(t *testing.T) {
	h := New(t)
	c, project := bigqueryClient(t, h)
	ctx := h.Context()
	ds := validationDataset(t, h, c)
	d := ds.DatasetID
	now := advanceBigQueryClock(t, h, 0)
	today, todayDec := now.Format("2006-01-02"), now.Format("20060102")
	old := now.AddDate(0, 0, -30).Format("2006-01-02")
	rows := func(table string) []string {
		t.Helper()
		got := queryRows(t, ctx, c, "", "", "SELECT CAST(n AS STRING) FROM `"+d+"."+table+"`")
		sort.Strings(got)
		return got
	}
	buffered := func(table string) {
		t.Helper()
		md, err := ds.Table(table).Metadata(ctx)
		if err != nil || md.StreamingBuffer == nil {
			t.Errorf("tables.get of %s: %v, streamingBuffer %+v; want it buffered", table, err, md)
		}
	}
	wait := func(what string, j *bigquery.Job, err error) {
		t.Helper()
		if err := waitJob(ctx, j, err); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	query := func(sql string, dst *bigquery.Table) {
		t.Helper()
		q := c.Query(sql)
		q.Dst, q.WriteDisposition = dst, bigquery.WriteTruncate
		j, err := q.Run(ctx)
		wait("query into "+dst.TableID, j, err)
	}
	load := func(csv string, dst *bigquery.Table) {
		t.Helper()
		l := dst.LoaderFrom(bigquery.NewReaderSource(strings.NewReader(csv)))
		l.WriteDisposition = bigquery.WriteTruncate
		j, err := l.Run(ctx)
		wait("load into "+dst.TableID, j, err)
	}
	copyTo := func(src, dst *bigquery.Table) {
		t.Helper()
		cp := dst.CopierFrom(src)
		cp.WriteDisposition = bigquery.WriteTruncate
		j, err := cp.Run(ctx)
		wait("copy into "+dst.TableID, j, err)
	}
	want := func(what, table string, w ...string) {
		t.Helper()
		sort.Strings(w)
		if got := rows(table); !reflect.DeepEqual(got, w) {
			t.Errorf("%s: rows of %s %v, want %v", what, table, got, w)
		}
	}

	// An ingestion-time partitioned table: today's partition holds 10,
	// the buffer 1.
	type nrow struct {
		N int64 `bigquery:"n"`
	}
	it := ds.Table("tbit")
	if err := it.Create(ctx, &bigquery.TableMetadata{Schema: bigquery.Schema{{Name: "n", Type: bigquery.IntegerFieldType}},
		TimePartitioning: &bigquery.TimePartitioning{Type: bigquery.DayPartitioningType}}); err != nil {
		t.Fatal(err)
	}
	itDay := ds.Table("tbit$" + todayDec)
	query("SELECT 10 AS n", itDay)
	if err := it.Inserter().Put(ctx, []nrow{{1}}); err != nil {
		t.Fatalf("insertAll into tbit: %v", err)
	}
	query("SELECT 20 AS n", itDay)
	want("query WRITE_TRUNCATE of tbit$"+todayDec, "tbit", "1", "20")
	load("30\n", itDay)
	want("load WRITE_TRUNCATE of tbit$"+todayDec, "tbit", "1", "30")
	src := ds.Table("tbitsrc")
	if err := src.Create(ctx, &bigquery.TableMetadata{Schema: bigquery.Schema{{Name: "n", Type: bigquery.IntegerFieldType}},
		TimePartitioning: &bigquery.TimePartitioning{Type: bigquery.DayPartitioningType}}); err != nil {
		t.Fatal(err)
	}
	query("SELECT 40 AS n", ds.Table("tbitsrc$"+todayDec))
	copyTo(ds.Table("tbitsrc$"+todayDec), itDay)
	want("copy WRITE_TRUNCATE of tbit$"+todayDec, "tbit", "1", "40")
	if got := queryRows(t, ctx, c, "", "", "SELECT CAST(n AS STRING) FROM `"+d+".tbit` WHERE _PARTITIONTIME IS NULL"); !reflect.DeepEqual(got, []string{"1"}) {
		t.Errorf("tbit's buffered rows (_PARTITIONTIME NULL): %v, want [1]", got)
	}
	buffered("tbit")

	// A table partitioned by a DATE column: today's partition holds 10
	// and the buffered 1, __UNPARTITIONED__ the buffered 2 of 30 days ago
	// and 3 of 1900.
	type drow struct {
		N int64  `bigquery:"n"`
		D string `bigquery:"d"`
	}
	schema := bigquery.Schema{{Name: "n", Type: bigquery.IntegerFieldType}, {Name: "d", Type: bigquery.DateFieldType}}
	ct := ds.Table("tbct")
	if err := ct.Create(ctx, &bigquery.TableMetadata{Schema: schema,
		TimePartitioning: &bigquery.TimePartitioning{Type: bigquery.DayPartitioningType, Field: "d"}}); err != nil {
		t.Fatal(err)
	}
	if err := bqRun(ctx, c, "INSERT INTO `"+d+".tbct` VALUES (10, '"+today+"'), (3, '1900-01-01')", false); err != nil {
		t.Fatal(err)
	}
	if err := ct.Inserter().Put(ctx, []drow{{1, today}, {2, old}}); err != nil {
		t.Fatalf("insertAll into tbct: %v", err)
	}
	ctDay := ds.Table("tbct$" + todayDec)
	query("SELECT 20 AS n, DATE '"+today+"' AS d", ctDay)
	want("query WRITE_TRUNCATE of tbct$"+todayDec, "tbct", "1", "2", "3", "20")
	load("30,"+today+"\n", ctDay)
	want("load WRITE_TRUNCATE of tbct$"+todayDec, "tbct", "1", "2", "3", "30")
	csrc := ds.Table("tbctsrc")
	if err := csrc.Create(ctx, &bigquery.TableMetadata{Schema: schema,
		TimePartitioning: &bigquery.TimePartitioning{Type: bigquery.DayPartitioningType, Field: "d"}}); err != nil {
		t.Fatal(err)
	}
	if err := bqRun(ctx, c, "INSERT INTO `"+d+".tbctsrc` VALUES (40, '"+today+"'), (50, '1800-01-01')", false); err != nil {
		t.Fatal(err)
	}
	copyTo(ds.Table("tbctsrc$"+todayDec), ctDay)
	want("copy WRITE_TRUNCATE of tbct$"+todayDec, "tbct", "1", "2", "3", "40")
	query("SELECT 60 AS n, DATE '1901-01-01' AS d", ds.Table("tbct$__UNPARTITIONED__"))
	want("query WRITE_TRUNCATE of tbct$__UNPARTITIONED__", "tbct", "1", "2", "40", "60")
	buffered("tbct")

	// bq: `query --replace` and `cp -f` into today's partition of tbct.
	endpoint := strings.TrimSuffix(h.Endpoint(EnvBigQuery), "/")
	b := newBqSession(t, nil, "--api", endpoint, "--project_id", project, bqToken(t))
	b.must("query", "--use_legacy_sql=false", "--replace", "--destination_table", d+".tbct$"+todayDec,
		fmt.Sprintf("SELECT 70 AS n, DATE '%s' AS d", today))
	want("bq query --replace of tbct$"+todayDec, "tbct", "1", "2", "60", "70")
	b.must("cp", "-f", d+".tbctsrc$"+todayDec, d+".tbct$"+todayDec)
	want("bq cp -f of tbct$"+todayDec, "tbct", "1", "2", "40", "60")
	buffered("tbct")
}
