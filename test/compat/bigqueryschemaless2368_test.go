//go:build compat

package compat

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"cloud.google.com/go/bigquery"
	bq "google.golang.org/api/bigquery/v2"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
)

// A table made with no schema (#2368). On BigQuery a tables.insert without
// a schema makes a table of no columns: it is listed and read, lists no
// rows, counts none, takes a schema later through tables.patch or
// tables.update, and is deleted as any other table
// (https://cloud.google.com/bigquery/docs/reference/rest/v2/tables:
// "schema: Optional. Describes the schema of this table."). CloudBurrow's
// engine made such a table's metadata but no engine table, so tables.get and
// tables.list showed it and tables.delete, DROP TABLE and every query of it
// answered "no such table" or "Table not found" (bigquery-emulator patch
// 0115).

// TestBigQuerySchemalessTable2368 drives a table made with no schema
// through the official Go client and the bigquery/v2 API client: tables.get
// and tables.list show it with no schema, tabledata.list lists no rows,
// COUNT(*) is 0 and SELECT * is refused (its * "would expand to zero
// columns", as GoogleSQL's analyzer says); tables.patch gives it a schema,
// after which rows go in and come out; another takes one through
// tables.update; tables.delete, DROP TABLE and datasets.delete with its
// contents delete a schema-less table. CREATE TABLE with no column list and
// no AS query is refused, as BigQuery documents ("Either the column list,
// the AS query_statement clause, or both must be present").
//
// covers: bigquery.tables.insert, bigquery.tables.get, bigquery.tables.list, bigquery.tables.patch, bigquery.tables.update, bigquery.tables.delete, bigquery.tabledata.list, bigquery.jobs.query, bigquery.datasets.delete
func TestBigQuerySchemalessTable2368(t *testing.T) {
	h := New(t)
	c, project := bigqueryClient(t, h) // skips without CLOUDBURROW_TEST_BIGQUERY
	ctx := h.Context()
	svc, err := bq.NewService(ctx, option.WithEndpoint(h.Endpoint(EnvBigQuery)), option.WithoutAuthentication())
	if err != nil {
		t.Fatalf("bigquery/v2 NewService: %v", err)
	}
	d := "nos_" + strings.ReplaceAll(h.Project(), "-", "_")
	ds := c.Dataset(d)
	if err := ds.Create(ctx, &bigquery.DatasetMetadata{Location: "US"}); err != nil {
		t.Fatalf("create dataset: %v", err)
	}
	t.Cleanup(func() { _ = ds.DeleteWithContents(h.Context()) })
	query := func(sql string) ([][]bigquery.Value, error) {
		t.Helper()
		it, err := c.Query(sql).Read(ctx)
		if err != nil {
			return nil, err
		}
		var rows [][]bigquery.Value
		for {
			var row []bigquery.Value
			err := it.Next(&row)
			if err == iterator.Done {
				return rows, nil
			}
			if err != nil {
				return rows, err
			}
			rows = append(rows, row)
		}
	}
	notFound := func(what string, err error) {
		t.Helper()
		var e *googleapi.Error
		if !errors.As(err, &e) || e.Code != 404 {
			t.Errorf("%s: %v; want 404", what, err)
		}
	}
	path := func(table string) string { return "`" + project + "." + d + "." + table + "`" }

	// Made with no schema: read, listed, empty.
	tbl := ds.Table("bare")
	if err := tbl.Create(ctx, nil); err != nil {
		t.Fatalf("tables.insert with no schema: %v", err)
	}
	md, err := tbl.Metadata(ctx)
	if err != nil {
		t.Fatalf("tables.get: %v", err)
	}
	if md.Type != bigquery.RegularTable || len(md.Schema) != 0 {
		t.Errorf("tables.get: type %q, schema %d fields; want TABLE with none", md.Type, len(md.Schema))
	}
	listed := false
	for it := ds.Tables(ctx); ; {
		lt, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("tables.list: %v", err)
		}
		listed = listed || lt.TableID == "bare"
	}
	if !listed {
		t.Errorf("tables.list does not list the table made with no schema")
	}
	data, err := svc.Tabledata.List(project, d, "bare").Context(ctx).Do()
	if err != nil || data.TotalRows != 0 || len(data.Rows) != 0 {
		t.Errorf("tabledata.list = %+v, %v; want totalRows 0 and no rows", data, err)
	}
	if rows, err := query("SELECT COUNT(*) FROM " + path("bare")); err != nil || len(rows) != 1 || fmt.Sprint(rows[0][0]) != "0" {
		t.Errorf("SELECT COUNT(*) = %v, %v; want 0", rows, err)
	}
	if _, err := query("SELECT * FROM " + path("bare")); err == nil || !strings.Contains(err.Error(), "zero columns") {
		t.Errorf("SELECT * of a table of no columns: %v; want SELECT * would expand to zero columns", err)
	}

	// tables.patch gives it a schema, and rows go in and come out.
	if _, err := tbl.Update(ctx, bigquery.TableMetadataToUpdate{Schema: bigquery.Schema{
		{Name: "id", Type: bigquery.IntegerFieldType}, {Name: "name", Type: bigquery.StringFieldType},
	}}, ""); err != nil {
		t.Fatalf("tables.patch with a schema: %v", err)
	}
	if md, err := tbl.Metadata(ctx); err != nil || len(md.Schema) != 2 || md.Schema[0].Name != "id" || md.Schema[1].Name != "name" {
		t.Errorf("tables.get after tables.patch: %v; want id, name", err)
	}
	if _, err := query("INSERT INTO " + path("bare") + " (id, name) VALUES (1, 'apples'), (2, 'pears')"); err != nil {
		t.Fatalf("INSERT after tables.patch: %v", err)
	}
	if rows, err := query("SELECT name FROM " + path("bare") + " ORDER BY id"); err != nil || fmt.Sprint(rows) != "[[apples] [pears]]" {
		t.Errorf("SELECT after tables.patch = %v, %v; want apples, pears", rows, err)
	}

	// tables.update (PUT) gives another one a schema.
	if err := ds.Table("put").Create(ctx, &bigquery.TableMetadata{Description: "no schema yet"}); err != nil {
		t.Fatalf("tables.insert with no schema: %v", err)
	}
	if _, err := svc.Tables.Update(project, d, "put", &bq.Table{
		TableReference: &bq.TableReference{ProjectId: project, DatasetId: d, TableId: "put"},
		Description:    "now with a schema",
		Schema:         &bq.TableSchema{Fields: []*bq.TableFieldSchema{{Name: "n", Type: "INTEGER", Mode: "NULLABLE"}}},
	}).Context(ctx).Do(); err != nil {
		t.Fatalf("tables.update with a schema: %v", err)
	}
	if md, err := ds.Table("put").Metadata(ctx); err != nil || len(md.Schema) != 1 || md.Schema[0].Name != "n" || md.Description != "now with a schema" {
		t.Errorf("tables.get after tables.update: %+v, %v; want n, the new description", md, err)
	}
	if _, err := query("INSERT INTO " + path("put") + " (n) VALUES (7)"); err != nil {
		t.Fatalf("INSERT after tables.update: %v", err)
	}
	if rows, err := query("SELECT n FROM " + path("put")); err != nil || fmt.Sprint(rows) != "[[7]]" {
		t.Errorf("SELECT after tables.update = %v, %v; want 7", rows, err)
	}

	// Deleted: by tables.delete, by DROP TABLE, and with its dataset.
	if err := ds.Table("gone").Create(ctx, nil); err != nil {
		t.Fatalf("tables.insert with no schema: %v", err)
	}
	if err := ds.Table("gone").Delete(ctx); err != nil {
		t.Fatalf("tables.delete of a table made with no schema: %v", err)
	}
	_, err = ds.Table("gone").Metadata(ctx)
	notFound("tables.get after tables.delete", err)
	if err := ds.Table("dropped").Create(ctx, nil); err != nil {
		t.Fatalf("tables.insert with no schema: %v", err)
	}
	if _, err := query("DROP TABLE " + path("dropped")); err != nil {
		t.Fatalf("DROP TABLE of a table made with no schema: %v", err)
	}
	_, err = ds.Table("dropped").Metadata(ctx)
	notFound("tables.get after DROP TABLE", err)
	if _, err := query("CREATE TABLE " + path("nocols")); err == nil {
		t.Errorf("CREATE TABLE with no column list and no AS query ran; BigQuery refuses it")
	}
	_, err = ds.Table("nocols").Metadata(ctx)
	notFound("tables.get of the refused CREATE TABLE", err)
	if err := ds.Table("left").Create(ctx, nil); err != nil {
		t.Fatalf("tables.insert with no schema: %v", err)
	}
	if err := ds.DeleteWithContents(ctx); err != nil {
		t.Fatalf("datasets.delete with a table made with no schema: %v", err)
	}
	_, err = ds.Metadata(ctx)
	notFound("datasets.get after datasets.delete", err)
}

// TestBigQuerySchemalessViewAndExternalTable2368: the related tables made
// with no schema in the request. A view's schema is its query's, so a view
// made with none reads its columns back and drops; an external table over
// a CSV object with no schema and autodetect takes its columns from the
// object, reads its rows and is deleted; one with neither a schema nor
// autodetect is refused 400, as BigQuery's reference requires one.
//
// covers: bigquery.tables.insert, bigquery.tables.get, bigquery.tables.delete, bigquery.jobs.query
func TestBigQuerySchemalessViewAndExternalTable2368(t *testing.T) {
	h := New(t)
	c, project := bigqueryClient(t, h)
	bucket := loadBucket(t, h, "bq-nos-ext", map[string]string{"rows.csv": "id,name\n1,apples\n2,pears\n"})
	ctx := h.Context()
	d := "nosv_" + strings.ReplaceAll(h.Project(), "-", "_")
	ds := c.Dataset(d)
	if err := ds.Create(ctx, &bigquery.DatasetMetadata{Location: "US"}); err != nil {
		t.Fatalf("create dataset: %v", err)
	}
	t.Cleanup(func() { _ = ds.DeleteWithContents(h.Context()) })

	view := ds.Table("v")
	if err := view.Create(ctx, &bigquery.TableMetadata{ViewQuery: "SELECT 1 AS one, 'x' AS letter"}); err != nil {
		t.Fatalf("create the view: %v", err)
	}
	if md, err := view.Metadata(ctx); err != nil || md.Type != bigquery.ViewTable || len(md.Schema) != 2 {
		t.Errorf("tables.get of the view: %+v, %v; want a VIEW of two columns", md, err)
	}
	if err := view.Delete(ctx); err != nil {
		t.Fatalf("tables.delete of the view: %v", err)
	}

	ext := ds.Table("ext")
	uri := "gs://" + bucket.BucketName() + "/rows.csv"
	if err := ext.Create(ctx, &bigquery.TableMetadata{ExternalDataConfig: &bigquery.ExternalDataConfig{
		SourceFormat: bigquery.CSV, SourceURIs: []string{uri}, AutoDetect: true,
		Options: &bigquery.CSVOptions{SkipLeadingRows: 1},
	}}); err != nil {
		t.Fatalf("create the external table with no schema: %v", err)
	}
	md, err := ext.Metadata(ctx)
	if err != nil || md.Type != bigquery.ExternalTable || len(md.Schema) != 2 {
		t.Fatalf("tables.get of the external table: %+v, %v; want EXTERNAL with two detected columns", md, err)
	}
	it, err := c.Query("SELECT COUNT(*) FROM `" + project + "." + d + ".ext`").Read(ctx)
	if err != nil {
		t.Fatalf("query the external table: %v", err)
	}
	if got := strings.Join(readRows(t, it, "external table"), ";"); got != "2" {
		t.Errorf("the external table counts %q; want 2", got)
	}
	if err := ext.Delete(ctx); err != nil {
		t.Fatalf("tables.delete of the external table: %v", err)
	}
	_, err = ext.Metadata(ctx)
	var e *googleapi.Error
	if !errors.As(err, &e) || e.Code != 404 {
		t.Errorf("tables.get after tables.delete: %v; want 404", err)
	}

	// One with neither a schema nor autodetect is refused: "Schema is
	// required for CSV and JSON formats if autodetect is not on." Before,
	// the engine failed 500 and the client retried to its deadline.
	err = ds.Table("noschema").Create(ctx, &bigquery.TableMetadata{ExternalDataConfig: &bigquery.ExternalDataConfig{
		SourceFormat: bigquery.CSV, SourceURIs: []string{uri},
	}})
	if !errors.As(err, &e) || e.Code != 400 {
		t.Errorf("an external CSV table with no schema and no autodetect: %v; want 400", err)
	}
	_, err = ds.Table("noschema").Metadata(ctx)
	if !errors.As(err, &e) || e.Code != 404 {
		t.Errorf("tables.get of the refused external table: %v; want 404", err)
	}
}

// TestBqSchemalessTable2368: bq mk --table with no schema makes the table;
// bq show and bq ls show it, bq head lists no rows, bq update gives it a
// schema, a row goes in through bq query, and bq rm deletes it.
//
// covers: bigquery.tables.insert, bigquery.tables.get, bigquery.tables.list, bigquery.tabledata.list, bigquery.tables.patch, bigquery.tables.delete
func TestBqSchemalessTable2368(t *testing.T) {
	h := New(t)
	vars := bqEnv(t, h)
	c, project := bigqueryClient(t, h)
	ctx := h.Context()
	d := "bqnos_" + strings.ReplaceAll(h.Project(), "-", "_")
	ds := c.Dataset(d)
	if err := ds.Create(ctx, &bigquery.DatasetMetadata{Location: "US"}); err != nil {
		t.Fatalf("create dataset: %v", err)
	}
	t.Cleanup(func() { _ = ds.DeleteWithContents(h.Context()) })
	b := newBqSession(t, vars, "--nouse_google_auth", bqToken)
	ref := project + ":" + d + ".t"

	b.must("mk", "--table", ref)
	if out := b.must("show", "--format=json", ref); !strings.Contains(out, `"tableId":"t"`) || strings.Contains(out, `"fields"`) {
		t.Errorf("bq show printed %q; want the table with no fields", out)
	}
	if out := b.must("ls", "--format=json", project+":"+d); !strings.Contains(out, `"tableId":"t"`) {
		t.Errorf("bq ls printed %q; want t", out)
	}
	if out := strings.TrimSpace(b.must("head", "--format=json", ref)); out != "[]" {
		t.Errorf("bq head printed %q; want []", out)
	}
	b.must("update", ref, "id:INTEGER,name:STRING")
	if md, err := ds.Table("t").Metadata(ctx); err != nil || len(md.Schema) != 2 {
		t.Fatalf("tables.get after bq update: %v; want two columns", err)
	}
	b.must("query", "--nouse_legacy_sql", "INSERT INTO `"+project+"."+d+".t` (id, name) VALUES (1, 'apples')")
	if out := b.must("head", "--format=json", ref); !strings.Contains(out, `"name":"apples"`) {
		t.Errorf("bq head after the insert printed %q; want apples", out)
	}
	b.must("mk", "--table", project+":"+d+".empty")
	b.must("rm", "-f", "-t", project+":"+d+".empty")
	b.must("rm", "-f", "-t", ref)
	for _, id := range []string{"t", "empty"} {
		_, err := ds.Table(id).Metadata(ctx)
		var e *googleapi.Error
		if !errors.As(err, &e) || e.Code != 404 {
			t.Errorf("tables.get of %s after bq rm: %v; want 404", id, err)
		}
	}
}

// TestTerraformBigQuerySchemalessTable2368: a google_bigquery_table with
// no schema applies with the official hashicorp/google provider and plans
// clean. Given a schema, the provider plans the table's replacement (its
// schema diff "forces replacement" from none, the provider's own rule), so
// the schema-less table is destroyed, which failed "no such table" before,
// and made again with the schema; destroy removes it and the dataset.
//
// covers: bigquery.datasets.insert, bigquery.tables.insert, bigquery.tables.get, bigquery.tables.update, bigquery.tables.delete, bigquery.datasets.delete
func TestTerraformBigQuerySchemalessTable2368(t *testing.T) {
	h := New(t)
	c, project := bigqueryClient(t, h) // skips without CLOUDBURROW_TEST_BIGQUERY
	m := newTFModule(t)
	ds := "tfnos_" + strings.ReplaceAll(h.Project(), "-", "_")
	module := func(schema string) string {
		return fmt.Sprintf(`
resource "google_bigquery_dataset" "d" {
  project    = %[1]q
  dataset_id = %[2]q
  location   = "US"
}
resource "google_bigquery_table" "t" {
  project             = %[1]q
  dataset_id          = google_bigquery_dataset.d.dataset_id
  table_id            = "t"
  deletion_protection = false
  %[3]s
}
`, project, ds, schema)
	}

	m.write(module(""))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	md, err := c.Dataset(ds).Table("t").Metadata(h.Context())
	if err != nil || len(md.Schema) != 0 {
		t.Fatalf("after apply, tables.get: %v, %d fields; want the table with none", err, len(md.Schema))
	}
	m.planClean()

	m.write(module(`schema = jsonencode([{ name = "id", type = "INTEGER", mode = "NULLABLE" }, { name = "name", type = "STRING", mode = "NULLABLE" }])`))
	if out := m.must("apply", "-auto-approve", "-input=false", "-no-color"); !strings.Contains(out, "1 added, 0 changed, 1 destroyed") {
		t.Errorf("setting the schema was not the table's replacement:\n%s", lastLines(out, 20))
	}
	md, err = c.Dataset(ds).Table("t").Metadata(h.Context())
	if err != nil || len(md.Schema) != 2 || md.Schema[0].Name != "id" {
		t.Fatalf("after the schema change, tables.get: %v; want id, name", err)
	}
	m.planClean()

	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	_, err = c.Dataset(ds).Metadata(h.Context())
	var e *googleapi.Error
	if !errors.As(err, &e) || e.Code != 404 {
		t.Errorf("dataset %s after destroy: %v; want 404", ds, err)
	}
}
