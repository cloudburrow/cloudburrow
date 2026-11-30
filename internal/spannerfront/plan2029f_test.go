package spannerfront

import (
	"strings"
	"testing"
)

// namedSchema is docsSchema with a named schema, mus, as readPlanSchema
// folds it: its table, its index and the table interleaved in it keyed
// mus.name.
func namedSchema(pg bool) *planSchema {
	s := docsSchema(pg)
	s.tables["mus.artists"] = &planTable{name: qualified(pg, "mus", "Artists"), pk: []keyCol{{name: "ArtistId"}}, cols: []string{"ArtistId", "Name"}}
	s.tables["mus.records"] = &planTable{name: qualified(pg, "mus", "Records"), parent: "mus.Artists",
		pk: []keyCol{{name: "ArtistId"}, {name: "RecordId"}}, cols: []string{"ArtistId", "RecordId", "Title"}}
	s.indexes["mus.artistsbyname"] = &planIndex{name: "mus.ArtistsByName", table: "mus.Artists", keys: []keyCol{{name: "Name"}}}
	s.views["mus.artistnames"] = "SELECT a.ArtistId AS ArtistId, a.Name AS Name FROM mus.Artists AS a"
	return s
}

// TestPlanNamedSchemas (#2029): a named schema's table, index and view plan
// as the default schema's do, named schema.name; a schema the database
// lacks is still refused by name.
func TestPlanNamedSchemas(t *testing.T) {
	for _, c := range []struct{ sql, want string }{
		{"SELECT a.Name FROM mus.Artists AS a WHERE a.ArtistId = 1", "Scan[TableScan mus.Artists]"},
		{"SELECT a.ArtistId FROM mus.Artists@{FORCE_INDEX=mus.ArtistsByName} AS a WHERE a.Name = 'x'", "Scan[IndexScan mus.ArtistsByName]"},
		{"SELECT a.ArtistId FROM mus.Artists@{FORCE_INDEX=ArtistsByName} AS a WHERE a.Name = 'x'", "Scan[IndexScan mus.ArtistsByName]"},
		{"SELECT a.ArtistId FROM mus.Artists@{FORCE_INDEX=`mus.ArtistsByName`} AS a WHERE a.Name = 'x'", "Scan[IndexScan mus.ArtistsByName]"},
		{"SELECT n.Name FROM mus.ArtistNames AS n", "Scan[TableScan mus.Artists full]"},
		{"SELECT a.Name, r.Title FROM mus.Artists AS a JOIN mus.Records AS r ON a.ArtistId = r.ArtistId", "Scan[TableScan mus.Records]"},
	} {
		nodes, _ := planFor(t, namedSchema(false), c.sql)
		if got := planTree(nodes); !strings.Contains(got, c.want) {
			t.Errorf("%s: want %s in\n%s", c.sql, c.want, got)
		}
		if strings.Contains(planTree(nodes), "Distributed Cross Apply") {
			t.Errorf("%s: mus.Records is interleaved in mus.Artists, so no join is distributed:\n%s", c.sql, planTree(nodes))
		}
	}
	// PostgreSQL's public.t is the default schema's t
	nodes, _ := planFor(t, namedSchema(true), "SELECT s.firstname, a.name FROM public.singers AS s JOIN mus.artists AS a ON s.singerid = a.artistid")
	if got := planTree(nodes); !strings.Contains(got, "TableScan Singers") || !strings.Contains(got, "TableScan mus.Artists") {
		t.Errorf("want Table Scans of Singers and mus.Artists:\n%s", got)
	}
	// DML on a named schema's table
	ps, st, err := parseStatementSQL("UPDATE mus.Artists SET Name = 'y' WHERE ArtistId = 1", false)
	if err != nil {
		t.Fatal(err)
	}
	b := &planBuilder{ps: ps, schema: namedSchema(false), ctes: map[string]*sqlCTE{}, cols: map[*sqlExpr]colRef{},
		subPlans: map[*sqlExpr]*planOp{}, orderFor: map[*sqlSelect][]sqlOrder{}}
	root, err := b.buildDML(st.dml)
	if err != nil {
		t.Fatal(err)
	}
	if nodes, _ := planNodes(root); !strings.Contains(planTree(nodes), "Scan[TableScan mus.Artists]") {
		t.Errorf("UPDATE mus.Artists:\n%s", planTree(nodes))
	}
	// a schema the database does not have is still refused by name
	ps, q, err := parseQuerySQL("SELECT x FROM nope.T", false)
	if err != nil {
		t.Fatal(err)
	}
	b = &planBuilder{ps: ps, schema: namedSchema(false), ctes: map[string]*sqlCTE{}, cols: map[*sqlExpr]colRef{},
		subPlans: map[*sqlExpr]*planOp{}, orderFor: map[*sqlSelect][]sqlOrder{}}
	if _, err := b.buildPlan(q); err == nil || !strings.Contains(err.Error(), "nope.T") {
		t.Errorf("nope.T: %v; want a refusal naming it", err)
	}
}

func TestQualified(t *testing.T) {
	for _, c := range []struct {
		pg           bool
		schema, name string
		want         string
	}{
		{false, "", "Singers", "Singers"},
		{false, "mus", "Artists", "mus.Artists"},
		{true, "public", "singers", "singers"},
		{true, "mus", "artists", "mus.artists"},
	} {
		if got := qualified(c.pg, c.schema, c.name); got != c.want {
			t.Errorf("qualified(%v, %q, %q) = %q, want %q", c.pg, c.schema, c.name, got, c.want)
		}
	}
	if s := (&planSchema{pg: true}); s.key("public.Singers") != "singers" || s.key("mus.A") != "mus.a" {
		t.Errorf("key: %q %q", s.key("public.Singers"), s.key("mus.A"))
	}
}
