//go:build compat

package compat

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
	"google.golang.org/api/googleapi"
)

// TestBigQueryPartitionsTableCap (#2306, #1458): BigQuery documents that
// "Querying the INFORMATION_SCHEMA.PARTITIONS view is limited to 1000
// tables", with the error "INFORMATION_SCHEMA.PARTITIONS query attempted to
// read too many tables. Please add more restrictive filters."
// (https://docs.cloud.google.com/bigquery/docs/information-schema-partitions,
// read 2026-11-29). With 1,000 tables in a dataset (tables.insert) a query
// of its PARTITIONS (jobs.query) answers a row of each; with a 1,001st,
// jobs.query and jobs.insert fail 400 invalidQuery with Google's message,
// and a query that names one table_name, a more restrictive filter,
// answers. Then datasets.delete with deleteContents deletes the dataset
// and its tables.
//
// Measured first (#1458, by hand): the 1,001 tables.insert took 23 s,
// over 60 s once the instance held 1,700 deleted tables' copies; the
// PARTITIONS query of 1,000 tables failed "too many terms in compound
// SELECT" after 27 s; and the dataset's deletion ran 10 minutes and ended
// 502.
//
// covers: bigquery.tables.insert, bigquery.jobs.query, bigquery.jobs.insert, bigquery.datasets.delete
func TestBigQueryPartitionsTableCap(t *testing.T) {
	h := New(t)
	c, _ := bigqueryClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	ds := validationDataset(t, h, c)
	d := ds.DatasetID
	start := time.Now()
	phase := func(what string) {
		t.Logf("%s: %v", what, time.Since(start).Round(time.Millisecond))
		start = time.Now()
	}
	create := func(from, to int) {
		t.Helper()
		var wg sync.WaitGroup
		errs := make(chan error, to-from)
		next := make(chan int)
		for w := 0; w < 8; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range next {
					if err := ds.Table(fmt.Sprintf("t%04d", i)).Create(ctx, &bigquery.TableMetadata{
						Schema: bigquery.Schema{{Name: "n", Type: bigquery.IntegerFieldType}},
					}); err != nil {
						errs <- fmt.Errorf("tables.insert t%04d: %w", i, err)
					}
				}
			}()
		}
		for i := from; i < to; i++ {
			next <- i
		}
		close(next)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
	}
	const view = "SELECT table_name, partition_id, total_rows FROM `%s`.INFORMATION_SCHEMA.PARTITIONS"

	create(0, 1000)
	phase("1,000 tables.insert")
	_, rows, err := infoSchemaRead(ctx, c, fmt.Sprintf(view, d), false)
	if err != nil {
		t.Fatalf("PARTITIONS of 1,000 tables: %v", err)
	}
	if len(rows) != 1000 {
		t.Errorf("PARTITIONS of 1,000 tables: %d rows, want 1,000 (one of each table)", len(rows))
	}
	for _, r := range rows {
		if name, _ := r[0].(string); !strings.HasPrefix(name, "t") || r[1] != nil || r[2] != int64(0) {
			t.Errorf("PARTITIONS row %v, want a table t*, partition_id NULL and total_rows 0", r)
			break
		}
	}
	phase("PARTITIONS of 1,000 tables")

	create(1000, 1001)
	const want = "INFORMATION_SCHEMA.PARTITIONS query attempted to read too many tables. Please add more restrictive filters."
	for _, insert := range []bool{false, true} {
		_, _, err := infoSchemaRead(ctx, c, fmt.Sprintf(view, d), insert)
		var e *googleapi.Error
		if !errors.As(err, &e) || e.Code != http.StatusBadRequest || len(e.Errors) == 0 || e.Errors[0].Reason != "invalidQuery" ||
			!strings.Contains(e.Message, want) {
			t.Errorf("insert=%v: PARTITIONS of 1,001 tables: %v, want 400 invalidQuery %q", insert, err, want)
		}
	}
	_, rows, err = infoSchemaRead(ctx, c, fmt.Sprintf(view, d)+" WHERE table_name = 't1000'", false)
	if err != nil || len(rows) != 1 || rows[0][0] != "t1000" {
		t.Errorf("PARTITIONS of 1,001 tables WHERE table_name = 't1000': %v, %v; want its one row", rows, err)
	}
	phase("PARTITIONS of 1,001 tables")

	if err := ds.DeleteWithContents(ctx); err != nil {
		t.Fatalf("datasets.delete with deleteContents of 1,001 tables: %v", err)
	}
	phase("datasets.delete with deleteContents of 1,001 tables")
	var e *googleapi.Error
	if _, err := ds.Metadata(ctx); !errors.As(err, &e) || e.Code != http.StatusNotFound {
		t.Errorf("datasets.get of the deleted dataset: %v, want 404", err)
	}
}
