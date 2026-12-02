//go:build compat

package compat

import (
	"context"
	"fmt"
	"testing"
	"time"

	"cloud.google.com/go/bigquery"
)

// covers: bigquery.jobs.insert
//
// TestBigQueryDryRunResultSchema (#2266 round 4): a GoogleSQL query job's
// dry run gives the result's schema in statistics.query.schema ("The
// schema of the results. Present only for successful dry run of
// non-legacy SQL queries", JobStatistics2, read 2026-12-01), names, types
// and modes, which Beam's BigQueryIO reads before a query's pipeline runs;
// a DDL statement's dry run has none.
func TestBigQueryDryRunResultSchema(t *testing.T) {
	h := New(t)
	c, project := bigqueryClient(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	ds := fmt.Sprintf("dryschema_%d", time.Now().UnixNano()%1e6)
	if err := c.Dataset(ds).Create(ctx, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Dataset(ds).DeleteWithContents(context.Background()) })
	if err := c.Dataset(ds).Table("people").Create(ctx, &bigquery.TableMetadata{Schema: bigquery.Schema{
		{Name: "name", Type: bigquery.StringFieldType, Required: true}, {Name: "age", Type: bigquery.IntegerFieldType},
		{Name: "tags", Type: bigquery.StringFieldType, Repeated: true}}}); err != nil {
		t.Fatal(err)
	}
	dry := func(sql string) *bigquery.QueryStatistics {
		t.Helper()
		q := c.Query(sql)
		q.DryRun = true
		job, err := q.Run(ctx)
		if err != nil {
			t.Fatalf("the dry run of %q: %v", sql, err)
		}
		st := job.LastStatus()
		if st == nil || st.Statistics == nil {
			t.Fatalf("the dry run's status: %+v", st)
		}
		qs, ok := st.Statistics.Details.(*bigquery.QueryStatistics)
		if !ok {
			t.Fatalf("the dry run's statistics: %+v", st.Statistics.Details)
		}
		return qs
	}
	qs := dry(fmt.Sprintf("SELECT name, age * 2 AS twice, tags FROM `%s.%s.people`", project, ds))
	got := ""
	for _, f := range qs.Schema {
		got += fmt.Sprintf("%s:%s:%v:%v,", f.Name, f.Type, f.Required, f.Repeated)
	}
	if want := "name:STRING:false:false,twice:INTEGER:false:false,tags:STRING:false:true,"; got != want && got != "name:STRING:true:false,twice:INTEGER:false:false,tags:STRING:false:true," {
		t.Errorf("the SELECT's dry run schema is %s; want %s", got, want)
	}
	if qs := dry(fmt.Sprintf("CREATE TABLE `%s.%s.other` (a INT64)", project, ds)); len(qs.Schema) != 0 {
		t.Errorf("a CREATE TABLE's dry run has the schema %v; want none", qs.Schema)
	}
}
