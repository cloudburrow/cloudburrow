package bigqueryfront

import (
	"encoding/json"
	"strings"
	"testing"
)

// #1273: a query into a partition that is not one query is refused as
// BigQuery refuses a destination for it.
func TestNotOneQuery(t *testing.T) {
	for sql, want := range map[string]string{
		"SELECT 1":                              "",
		"WITH a AS (SELECT 1) SELECT * FROM a;": "",
		"SELECT 1; SELECT 2":                    "scripts",
		"INSERT INTO d.t (n) VALUES (1)":        "DML",
		"DELETE FROM d.t WHERE TRUE":            "DML",
		"CREATE TABLE d.t (n INT64)":            "DDL",
	} {
		got := notOneQuery(sql)
		if want == "" && got != "" || want != "" && !strings.Contains(got, want) {
			t.Errorf("notOneQuery(%q) = %q, want %q", sql, got, want)
		}
	}
}

// #1273: a column retyped through a partition fails, invalid.
func TestPartitionSchemaRetyped(t *testing.T) {
	old := []field{{Name: "n", Type: "INTEGER"}}
	_, _, invalid, notBuilt := partitionSchema(old, []field{{Name: "n", Type: "STRING"}}, nil, "p:d.t$20240101")
	if notBuilt != "" || !strings.Contains(invalid, "changed type from INT64 to STRING") {
		t.Errorf("retyped: invalid %q, notBuilt %q", invalid, notBuilt)
	}
}

// #1273: addColumns of an ingestion-time partitioned table keeps the
// rows' times in one more scratch column.
func TestIngestionTimeColumn(t *testing.T) {
	if u := ingestionUnitOf(map[string]any{"timePartitioning": map[string]any{"type": "HOUR"}}); u != "HOUR" {
		t.Errorf("hourly: %q", u)
	}
	if u := ingestionUnitOf(map[string]any{"timePartitioning": map[string]any{"type": "DAY", "field": "d"}}); u != "" {
		t.Errorf("by a column: %q", u)
	}
	raw, err := withIngestionTimeColumn(json.RawMessage(`{"fields":[{"name":"n","type":"INTEGER"}]}`))
	if err != nil || !strings.Contains(string(raw), ingestionTimeColumn) {
		t.Errorf("withIngestionTimeColumn: %s, %v", raw, err)
	}
}

// #1273, #1458: a column left out through a partition: relaxed with
// ALLOW_FIELD_RELAXATION, invalid without it when REQUIRED, NULL when
// NULLABLE or the partitioning column; columns in another order are the
// table's by name; a RECORD's fields by name too, but a field added
// inside it with ALLOW_FIELD_ADDITION stays 501 and one added without it
// is invalid.
func TestPartitionSchemaLeftOut(t *testing.T) {
	old := []field{{Name: "d", Type: "DATE"}, {Name: "a", Type: "STRING", Mode: "REQUIRED"}, {Name: "b", Type: "INTEGER"}}
	relax := []string{"ALLOW_FIELD_RELAXATION"}
	target, changed, invalid, notBuilt := partitionSchema(old, []field{{Name: "d", Type: "DATE"}, {Name: "b", Type: "INTEGER"}}, relax, "t")
	if invalid != "" || notBuilt != "" || !changed || len(target) != 3 || target[1].Mode != "NULLABLE" {
		t.Errorf("a left out, relaxed: %v %v %q %q", target, changed, invalid, notBuilt)
	}
	if _, _, invalid, _ := partitionSchema(old, []field{{Name: "d", Type: "DATE"}, {Name: "b", Type: "INTEGER"}}, nil, "t"); !strings.Contains(invalid, "Field a is missing") {
		t.Errorf("REQUIRED a left out without the option: %q", invalid)
	}
	if target, changed, invalid, notBuilt := partitionSchema(old, old[:2], nil, "t"); invalid != "" || notBuilt != "" || changed || !sameSchema(target, old) {
		t.Errorf("NULLABLE b left out without the option: %v %v %q %q", target, changed, invalid, notBuilt)
	}
	if target, _, invalid, notBuilt := partitionSchema(old, old[1:], relax, "t"); invalid != "" || notBuilt != "" || len(target) != 3 || target[0].Name != "d" {
		t.Errorf("the partitioning column left out: %v %q %q", target, invalid, notBuilt)
	}
	if target, changed, invalid, notBuilt := partitionSchema(old, []field{old[0], old[2], old[1]}, nil, "t"); invalid != "" || notBuilt != "" || changed || !sameSchema(target, old) {
		t.Errorf("reordered: %v %v %q %q", target, changed, invalid, notBuilt)
	}
	rec := []field{{Name: "r", Type: "RECORD", Fields: []field{{Name: "x", Type: "INTEGER"}, {Name: "z", Type: "STRING"}}}}
	if _, _, invalid, notBuilt := partitionSchema(rec, []field{{Name: "r", Type: "RECORD", Fields: []field{{Name: "z", Type: "STRING"}}}}, nil, "t"); invalid != "" || notBuilt != "" {
		t.Errorf("a RECORD's NULLABLE field left out: %q %q", invalid, notBuilt)
	}
	added := []field{{Name: "r", Type: "RECORD", Fields: []field{{Name: "x", Type: "INTEGER"}, {Name: "y", Type: "INTEGER"}}}}
	if _, _, _, notBuilt := partitionSchema(rec, added, []string{"ALLOW_FIELD_ADDITION"}, "t"); !strings.Contains(notBuilt, "r.y") {
		t.Errorf("a RECORD's field added with ALLOW_FIELD_ADDITION: %q, want 501", notBuilt)
	}
	if _, _, invalid, _ := partitionSchema(rec, added, nil, "t"); !strings.Contains(invalid, "Cannot add fields (field: r.y)") {
		t.Errorf("a RECORD's field added without the option: %q", invalid)
	}
	req := []field{{Name: "r", Type: "RECORD", Fields: []field{{Name: "x", Type: "INTEGER", Mode: "REQUIRED"}}}}
	if _, _, invalid, _ := partitionSchema(req, []field{{Name: "r", Type: "RECORD", Fields: []field{{Name: "x", Type: "INTEGER"}}}}, nil, "t"); !strings.Contains(invalid, "Field r.x has changed mode") {
		t.Errorf("a RECORD's REQUIRED field given NULLABLE: %q", invalid)
	}
}

// #1458: a partition's rows are written by name: the INSERT names the
// table's columns, and each is read from the scratch table's of its name,
// NULL where it has none.
func TestPartitionColumns(t *testing.T) {
	table := []field{{Name: "d", Type: "DATE"}, {Name: "n", Type: "INTEGER"}, {Name: "s", Type: "STRING", Mode: "REPEATED"}}
	cols, exprs, why := partitionColumns([]field{{Name: "n", Type: "INTEGER"}, {Name: "d", Type: "DATE"}}, table)
	if why != "" || cols != "`d`, `n`, `s`" || exprs != "`d` AS `d`, `n` AS `n`, ARRAY<STRING>[] AS `s`" {
		t.Errorf("partitionColumns: %q, %q, %q", cols, exprs, why)
	}
}
