package main

import (
	"reflect"
	"strings"
	"testing"
)

// TestSpannerQualifiedNames (#2304): a named schema's object is schema.name,
// a default schema's (empty in GoogleSQL, public in PostgreSQL) its bare
// name, and the name splits back and quotes part by part in each dialect.
func TestSpannerQualifiedNames(t *testing.T) {
	for _, c := range []struct {
		pg           bool
		schema, name string
		want         string
		quoted       string
	}{
		{false, "", "Singers", "Singers", "`Singers`"},
		{false, "sch1", "Person", "sch1.Person", "`sch1`.`Person`"},
		{true, "public", "singers", "singers", `"singers"`},
		{true, "sch1", "person", "sch1.person", `"sch1"."person"`},
	} {
		got := spannerQualified(c.pg, c.schema, c.name)
		if got != c.want {
			t.Errorf("spannerQualified(%v, %q, %q) = %q; want %q", c.pg, c.schema, c.name, got, c.want)
		}
		if s, n := spannerSplitName(c.pg, got); s != c.schema || n != c.name {
			t.Errorf("spannerSplitName(%v, %q) = %q, %q; want %q, %q", c.pg, got, s, n, c.schema, c.name)
		}
		if q := (spannerDialect{pg: c.pg}).quoteName(got); q != c.quoted {
			t.Errorf("quoteName(%q) in pg=%v = %s; want %s", got, c.pg, q, c.quoted)
		}
	}
}

// TestSpannerGraphsFromRows (#2304): INFORMATION_SCHEMA.PROPERTY_GRAPHS rows
// become the Explorer's Graphs, the default schema's first, each with its
// node and edge tables' element names, by name; a graph in a named schema is
// schema.name.
func TestSpannerGraphsFromRows(t *testing.T) {
	rows := [][]string{
		{"sch2", "FinGraph", `{"name":"FinGraph","nodeTables":[{"name":"Person","baseSchemaName":"sch1","baseTableName":"Person"},` +
			`{"name":"Account","baseSchemaName":"sch2","baseTableName":"Account"}],` +
			`"edgeTables":[{"name":"PersonOwnAccount","baseSchemaName":"sch1","baseTableName":"PersonOwnAccount"}]}`},
		{"", "MusicGraph", `{"name":"MusicGraph","nodeTables":[{"name":"Singers"}],"edgeTables":[]}`},
	}
	got, err := spannerGraphsFromRows(rows)
	if err != nil {
		t.Fatalf("spannerGraphsFromRows: %v", err)
	}
	want := []spannerGraph{
		{Name: "MusicGraph", Nodes: []string{"Singers"}, Edges: []string{}},
		{Name: "sch2.FinGraph", Nodes: []string{"Account", "Person"}, Edges: []string{"PersonOwnAccount"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("spannerGraphsFromRows = %+v; want %+v", got, want)
	}
	if _, err := spannerGraphsFromRows([][]string{{"sch1", "Bad", "{"}}); err == nil || !strings.Contains(err.Error(), "sch1.Bad") {
		t.Errorf("a graph whose metadata is not JSON: err = %v; want one naming sch1.Bad", err)
	}
}

// TestSpannerCatalogSQLNamedSchemas (#2304): the catalogue reads every user
// schema's tables, columns, indexes and views, each with its schema, and
// leaves out Spanner's own schemas; it reads the named schemas and, in
// GoogleSQL, the property graphs.
func TestSpannerCatalogSQLNamedSchemas(t *testing.T) {
	for dialect, system := range map[string]string{"GOOGLE_STANDARD_SQL": spannerSystemSchemasSQL, "POSTGRESQL": spannerSystemSchemasPG} {
		q := spannerCatalogSQL[dialect]
		for _, key := range []string{"tables", "columns", "indexes", "views"} {
			sql := strings.ToLower(q[key])
			if !strings.HasPrefix(sql, "select table_schema, ") || !strings.Contains(sql, "not in "+strings.ToLower(system)) {
				t.Errorf("%s %s = %q; want the schema first and the system schemas left out", dialect, key, q[key])
			}
			if strings.Contains(sql, "table_schema = ''") || strings.Contains(sql, "table_schema = 'public'") {
				t.Errorf("%s %s = %q still reads the default schema only", dialect, key, q[key])
			}
		}
		if !strings.Contains(strings.ToLower(q["schemas"]), "schemata") {
			t.Errorf("%s schemas = %q; want INFORMATION_SCHEMA.SCHEMATA", dialect, q["schemas"])
		}
	}
	if !strings.Contains(spannerCatalogSQL["GOOGLE_STANDARD_SQL"]["graphs"], "PROPERTY_GRAPHS") {
		t.Errorf("GoogleSQL graphs = %q; want INFORMATION_SCHEMA.PROPERTY_GRAPHS", spannerCatalogSQL["GOOGLE_STANDARD_SQL"]["graphs"])
	}
}

// TestSpannerCatalogFromRowsNamedSchemaObjects (#2304): every object a
// schema holds is schema.name in a named schema and its bare name in the
// default one (empty in GoogleSQL, public in PostgreSQL), the default
// schema's first: tables, indexes, views, sequences, change streams and
// GoogleSQL's models. PostgreSQL has no models or graphs.
func TestSpannerCatalogFromRowsNamedSchemaObjects(t *testing.T) {
	gsql := spannerCatalogFromRows("GOOGLE_STANDARD_SQL", map[string][][]string{
		"tables":        {{"", "Singers", ""}, {"sch1", "Singers", ""}},
		"columns":       {{"sch1", "Singers", "SingerId", "INT64"}, {"", "Singers", "SingerId", "INT64"}},
		"indexes":       {{"sch1", "Singers", "SingersByName", "false", "READ_WRITE"}},
		"views":         {{"sch1", "SingerNames", "SELECT 1"}, {"", "AllSingers", "SELECT 2"}},
		"sequences":     {{"sch1", "Seq1", "INT64"}, {"", "Seq0", "INT64"}},
		"changeStreams": {{"", "EverythingStream", "true"}},
		"models":        {{"", "Embeddings", "true"}},
		"schemas":       {{"sch1"}},
		"graphs":        {},
	}, nil)
	if got, want := gsql.Sequences, [][2]string{{"Seq0", "INT64"}, {"sch1.Seq1", "INT64"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("GoogleSQL sequences = %v; want %v", got, want)
	}
	if got, want := gsql.Views, [][2]string{{"AllSingers", "SELECT 2"}, {"sch1.SingerNames", "SELECT 1"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("GoogleSQL views = %v; want %v", got, want)
	}
	if got, want := gsql.ChangeStreams, [][2]string{{"EverythingStream", "Yes"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("GoogleSQL change streams = %v; want %v", got, want)
	}
	if got, want := gsql.Models, [][2]string{{"Embeddings", "Yes"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("GoogleSQL models = %v; want %v", got, want)
	}
	if got, want := gsql.Indexes, [][4]string{{"sch1.Singers", "sch1.SingersByName", "No", "READ_WRITE"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("GoogleSQL indexes = %v; want %v", got, want)
	}
	if len(gsql.Tables) != 2 || gsql.Tables[0].Name != "Singers" || gsql.Tables[1].Name != "sch1.Singers" || len(gsql.Tables[1].Columns) != 1 {
		t.Errorf("GoogleSQL tables = %+v; want Singers then sch1.Singers, each with its column", gsql.Tables)
	}
	if gsql.Errors != nil {
		t.Errorf("GoogleSQL errors = %v; want none", gsql.Errors)
	}

	pg := spannerCatalogFromRows("POSTGRESQL", map[string][][]string{
		"sequences":     {{"sch1", "seq1", "INT64"}, {"public", "seq0", "INT64"}},
		"changeStreams": {{"public", "everything", "YES"}},
		"schemas":       {{"sch1"}},
		"models":        {{"public", "ignored", "true"}},
	}, map[string]string{"views": "boom"})
	if got, want := pg.Sequences, [][2]string{{"seq0", "INT64"}, {"sch1.seq1", "INT64"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("PostgreSQL sequences = %v; want %v", got, want)
	}
	if got, want := pg.ChangeStreams, [][2]string{{"everything", "Yes"}}; !reflect.DeepEqual(got, want) {
		t.Errorf("PostgreSQL change streams = %v; want %v", got, want)
	}
	if len(pg.Models) != 0 || len(pg.Graphs) != 0 {
		t.Errorf("PostgreSQL models = %v, graphs = %v; want none (GoogleSQL's only)", pg.Models, pg.Graphs)
	}
	if pg.Errors["views"] != "boom" {
		t.Errorf("PostgreSQL errors = %v; want views: boom kept", pg.Errors)
	}
}

// TestSpannerCatalogSQLSchemaColumns (#2304): sequences, change streams and
// models are read with their schema, by each dialect's column names
// (GoogleSQL's SEQUENCES.SCHEMA, PostgreSQL's sequences.sequence_schema and
// sequence_name, <https://docs.cloud.google.com/spanner/docs/information-schema-pg>).
func TestSpannerCatalogSQLSchemaColumns(t *testing.T) {
	for _, c := range []struct{ dialect, key, prefix string }{
		{"GOOGLE_STANDARD_SQL", "sequences", "SELECT `SCHEMA`, NAME, DATA_TYPE FROM INFORMATION_SCHEMA.SEQUENCES"},
		{"GOOGLE_STANDARD_SQL", "changeStreams", "SELECT CHANGE_STREAM_SCHEMA, CHANGE_STREAM_NAME, `ALL`"},
		{"GOOGLE_STANDARD_SQL", "models", "SELECT MODEL_SCHEMA, MODEL_NAME, IS_REMOTE FROM INFORMATION_SCHEMA.MODELS"},
		{"POSTGRESQL", "sequences", "SELECT sequence_schema, sequence_name, data_type FROM information_schema.sequences"},
		{"POSTGRESQL", "changeStreams", `SELECT change_stream_schema, change_stream_name, "all"`},
	} {
		if got := spannerCatalogSQL[c.dialect][c.key]; !strings.HasPrefix(got, c.prefix) {
			t.Errorf("%s %s = %q; want it to start %q", c.dialect, c.key, got, c.prefix)
		}
	}
	if _, ok := spannerCatalogSQL["POSTGRESQL"]["models"]; ok {
		t.Errorf("PostgreSQL reads models; Spanner's PostgreSQL dialect has none")
	}
}

// TestSpannerSortRoles (#2304): the Explorer's Roles lists the roles CREATE
// ROLE made, then the system roles, each by name.
func TestSpannerSortRoles(t *testing.T) {
	got := spannerSortRoles([]string{"spanner_sys_reader", "public", "writer", "analyst", "spanner_info_reader"})
	want := []string{"analyst", "writer", "public", "spanner_info_reader", "spanner_sys_reader"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("spannerSortRoles = %v; want %v", got, want)
	}
	if got := spannerSortRoles(nil); got == nil || len(got) != 0 {
		t.Errorf("spannerSortRoles(nil) = %#v; want an empty list", got)
	}
}
