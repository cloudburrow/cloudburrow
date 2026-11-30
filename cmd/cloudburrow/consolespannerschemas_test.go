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
