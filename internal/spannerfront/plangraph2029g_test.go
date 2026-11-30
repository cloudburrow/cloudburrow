package spannerfront

import (
	"strings"
	"testing"
)

// namedFinGraphJSON is PROPERTY_GRAPH_METADATA_JSON as the patched engine
// reports Google's named-schema example
// (<https://docs.cloud.google.com/spanner/docs/graph/create-update-drop-schema>,
// "Create a property graph in a named schema"): sch2.FinGraph over
// sch1.Person, sch2.Account and sch1.PersonOwnAccount, each element table
// named by its alias, its base table by schema and name.
const namedFinGraphJSON = `{"catalog":"","schema":"sch2","name":"FinGraph",` +
	`"nodeTables":[` +
	`{"name":"Person","kind":"NODE","baseCatalogName":"","baseSchemaName":"sch1","baseTableName":"Person","keyColumns":["id"],"labelNames":["Person"],` +
	`"propertyDefinitions":[{"propertyDeclarationName":"id","valueExpressionSql":"id"},{"propertyDeclarationName":"name","valueExpressionSql":"name"}]},` +
	`{"name":"Account","kind":"NODE","baseCatalogName":"","baseSchemaName":"sch2","baseTableName":"Account","keyColumns":["id"],"labelNames":["Account"],` +
	`"propertyDefinitions":[{"propertyDeclarationName":"id","valueExpressionSql":"id"},{"propertyDeclarationName":"nick_name","valueExpressionSql":"nick_name"}]}],` +
	`"edgeTables":[` +
	`{"name":"PersonOwnAccount","kind":"EDGE","baseCatalogName":"","baseSchemaName":"sch1","baseTableName":"PersonOwnAccount","keyColumns":["id","account_id"],"labelNames":["Owns"],` +
	`"propertyDefinitions":[{"propertyDeclarationName":"id","valueExpressionSql":"id"},{"propertyDeclarationName":"account_id","valueExpressionSql":"account_id"}],` +
	`"sourceNodeTable":{"edgeTableColumns":["id"],"nodeTableColumns":["id"],"nodeTableName":"Person"},` +
	`"destinationNodeTable":{"edgeTableColumns":["account_id"],"nodeTableColumns":["id"],"nodeTableName":"Account"}}]}`

// finSchemas is the planner's schema of that example, keyed as
// readPlanSchema keys a named schema's tables.
func finSchemas() *planSchema {
	s := docsSchema(false)
	s.tables["sch1.person"] = &planTable{name: "sch1.Person", pk: []keyCol{{name: "id"}}, cols: []string{"id", "name"}}
	s.tables["sch2.account"] = &planTable{name: "sch2.Account", pk: []keyCol{{name: "id"}}, cols: []string{"id", "nick_name"}}
	s.tables["sch1.personownaccount"] = &planTable{name: "sch1.PersonOwnAccount", parent: "sch1.Person",
		pk: []keyCol{{name: "id"}, {name: "account_id"}}, cols: []string{"id", "account_id"}}
	return s
}

// TestGraphsInNamedSchemas (#2029): a property graph created in a named
// schema is read with its schema from INFORMATION_SCHEMA.PROPERTY_GRAPHS,
// keyed sch2.FinGraph, and GRAPH sch2.FinGraph and GRAPH_TABLE(sch2.FinGraph
// ...) translate to SQL of its element tables' schema-qualified base tables,
// which plan as a named schema's tables do. A default-schema graph of the
// same name is another graph.
func TestGraphsInNamedSchemas(t *testing.T) {
	graphs, err := graphsFromRows([][]string{{"sch2", "FinGraph", namedFinGraphJSON}, {"", "MusicGraph", musicGraphJSON}})
	if err != nil {
		t.Fatal(err)
	}
	if graphs["sch2.fingraph"] == nil || graphs["musicgraph"] == nil || graphs["fingraph"] != nil {
		t.Fatalf("graphs keyed %v; want sch2.fingraph and musicgraph", keysOf(graphs))
	}
	if got := graphs["musicgraph"].NodeTables[0].BaseTableName; got != "Albums" {
		t.Errorf("a default-schema graph's base table = %q, want Albums", got)
	}
	for _, c := range []struct{ gql, want string }{
		{"GRAPH sch2.FinGraph MATCH (p:Person)-[:Owns]->(a:Account) RETURN p.name, a.nick_name",
			"SELECT p.name AS name, a.nick_name AS nick_name FROM sch1.Person AS p, sch1.PersonOwnAccount AS cb_g0, sch2.Account AS a WHERE cb_g0.id = p.id AND cb_g0.account_id = a.id"},
		{"GRAPH sch2.`FinGraph` MATCH (p:Person {id: 1}) RETURN p.name",
			"SELECT p.name AS name FROM sch1.Person AS p WHERE p.id = (1)"},
		{"SELECT x.name FROM GRAPH_TABLE(sch2.FinGraph MATCH (p:Person) COLUMNS (p.name)) AS x",
			"SELECT x.name FROM (SELECT p.name AS name FROM sch1.Person AS p) AS x"},
	} {
		got, err := graphToSQL(c.gql, graphs)
		if err != nil || got != c.want {
			t.Errorf("%s:\ngot  %s (%v)\nwant %s", c.gql, got, err, c.want)
			continue
		}
		nodes, _ := planFor(t, finSchemas(), got)
		if tree := planTree(nodes); !strings.Contains(tree, "TableScan sch1.Person") {
			t.Errorf("%s: want a Table scan of sch1.Person in\n%s", c.gql, tree)
		}
	}
	// the graph is sch2's: unqualified, or in another schema, it is not found
	for _, gql := range []string{"GRAPH FinGraph MATCH (p:Person) RETURN p.name", "GRAPH sch1.FinGraph MATCH (p:Person) RETURN p.name"} {
		if _, err := graphToSQL(gql, graphs); err == nil || !strings.Contains(err.Error(), "FinGraph") {
			t.Errorf("%s: %v; want a refusal naming the graph", gql, err)
		}
	}
}

func keysOf(m map[string]*graphMeta) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
