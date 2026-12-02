//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	databasepb "cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	instance "cloud.google.com/go/spanner/admin/instance/apiv1"
	instancepb "cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/cloudburrow/cloudburrow/internal/localclient"
)

// namedFinGraphDDL is Google's example of a property graph in a named
// schema, verbatim but for its trailing commas
// (<https://docs.cloud.google.com/spanner/docs/graph/create-update-drop-schema>,
// "Create a property graph in a named schema", re-read 2026-11-29): node
// and edge tables in sch1, a node table and the graph in sch2, its edge's
// REFERENCES naming the element tables (Person, Account) as the graph
// does.
var namedFinGraphDDL = []string{
	`CREATE SCHEMA sch1`,
	`CREATE SCHEMA sch2`,
	`CREATE TABLE sch1.Person (id INT64 NOT NULL, name STRING(MAX), birthday TIMESTAMP, country STRING(MAX), city STRING(MAX)) PRIMARY KEY (id)`,
	`CREATE TABLE sch2.Account (id INT64 NOT NULL, create_time TIMESTAMP, is_blocked BOOL, nick_name STRING(MAX)) PRIMARY KEY (id)`,
	`CREATE TABLE sch1.PersonOwnAccount (id INT64 NOT NULL, account_id INT64 NOT NULL, create_time TIMESTAMP, FOREIGN KEY (account_id) REFERENCES sch2.Account (id)) PRIMARY KEY (id, account_id), INTERLEAVE IN PARENT sch1.Person ON DELETE CASCADE`,
	`CREATE OR REPLACE PROPERTY GRAPH sch2.FinGraph NODE TABLES (sch1.Person, sch2.Account) EDGE TABLES (sch1.PersonOwnAccount SOURCE KEY (id) REFERENCES Person (id) DESTINATION KEY (account_id) REFERENCES Account (id) LABEL Owns)`,
}

// TestSpannerGraphsInNamedSchemas (#2029) drives the official Go client
// over Google's property graph in a named schema, sch2.FinGraph. Spanner
// Graph documents it ("Spanner Graph supports creating property graphs
// within a named schema", page above) and INFORMATION_SCHEMA.PROPERTY_GRAPHS
// reports its schema (PROPERTY_GRAPH_SCHEMA, "An empty string if unnamed",
// <https://docs.cloud.google.com/spanner/docs/information-schema>). Google's
// emulator refused it (its DDL: "GetPropertyGraph is not implemented yet.";
// a graph over a named schema's table aborted the emulator), and
// CloudBurrow's patched build serves it (third_party/spanner-emulator patch
// 0004). The test checks:
//   - GRAPH sch2.FinGraph and GRAPH_TABLE(sch2.FinGraph ...) return the
//     graph's rows in NORMAL and PROFILE modes, and PLAN (AnalyzeQuery) and
//     PROFILE (QueryWithStats) plan them: Table Scans of sch1.Person,
//     sch1.PersonOwnAccount and sch2.Account;
//   - INFORMATION_SCHEMA.PROPERTY_GRAPHS has it as schema sch2, name
//     FinGraph, its metadata naming each element table's base schema;
//   - GetDatabaseDdl writes it back as created;
//   - it is sch2's: GRAPH FinGraph is not found; a graph in a schema the
//     database lacks is refused; DROP SCHEMA sch2 is refused while the graph
//     is in it; DROP PROPERTY GRAPH sch2.FinGraph drops it.
//
// An instance that runs Google's emulator image skips, naming why, unless
// CLOUDBURROW_REQUIRE_PATCHED_SPANNER is set (ci.yml's compat job, #2263).
//
// covers: google.spanner.v1.Spanner/ExecuteSql, google.spanner.v1.Spanner/ExecuteStreamingSql, google.spanner.admin.database.v1.DatabaseAdmin/UpdateDatabaseDdl, google.spanner.admin.database.v1.DatabaseAdmin/GetDatabaseDdl
func TestSpannerGraphsInNamedSchemas(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvSpanner)
	t.Setenv("SPANNER_EMULATOR_HOST", addr)
	ctx := h.Context()
	ia, err := instance.NewInstanceAdminClient(ctx, spannerOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ia.Close() })
	instName := "projects/" + h.Project() + "/instances/cb-graph-schemas"
	op, err := ia.CreateInstance(ctx, &instancepb.CreateInstanceRequest{Parent: "projects/" + h.Project(), InstanceId: "cb-graph-schemas",
		Instance: &instancepb.Instance{Config: fmt.Sprintf("projects/%s/instanceConfigs/emulator-config", h.Project()), DisplayName: "Named-schema graphs",
			NodeCount: 1, Edition: instancepb.Instance_ENTERPRISE}})
	if err == nil {
		_, err = op.Wait(ctx)
	}
	if err != nil && status.Code(err) != codes.AlreadyExists {
		t.Fatalf("CreateInstance (ENTERPRISE): %v", err)
	}
	t.Cleanup(func() { _ = ia.DeleteInstance(context.Background(), &instancepb.DeleteInstanceRequest{Name: instName}) })
	da, err := database.NewDatabaseAdminClient(ctx, spannerOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { da.Close() })
	db := instName + "/databases/schemagraph"
	dop, err := da.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{Parent: instName, CreateStatement: "CREATE DATABASE schemagraph"})
	if err == nil {
		_, err = dop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("CreateDatabase: %v", err)
	}
	t.Cleanup(func() { _ = da.DropDatabase(context.Background(), &databasepb.DropDatabaseRequest{Database: db}) })
	ddl := func(stmts ...string) error {
		op, err := da.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: db, Statements: stmts})
		if err == nil {
			err = op.Wait(ctx)
		}
		return err
	}
	if err := ddl(namedFinGraphDDL...); err != nil {
		if strings.Contains(fmt.Sprint(err), "GetPropertyGraph is not implemented") {
			if os.Getenv("CLOUDBURROW_REQUIRE_PATCHED_SPANNER") != "" {
				t.Fatal("the instance runs an emulator without CloudBurrow's patch 0004 (graphs in named schemas): this CLI embeds no current build. " +
					"In CI, third_party/spanner-emulator/prebuilt.json pins no build of these patches: run spanner-emulator-publish.yml and commit its release's prebuilt.json, which ci.yml's build job fetches and embeds (#2263, #2336, docs/ci.md)")
			}
			t.Skip("the instance runs an emulator without CloudBurrow's patch 0004, graphs in named schemas (make spanner-binaries, #2029): " + err.Error())
		}
		t.Fatalf("Google's named-schema FinGraph DDL: %v", err)
	}
	client, err := localclient.Spanner(ctx, db, spannerOpts(addr)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	if _, err := client.Apply(ctx, []*spanner.Mutation{
		spanner.Insert("sch1.Person", []string{"id", "name"}, []any{1, "Alex"}),
		spanner.Insert("sch1.Person", []string{"id", "name"}, []any{2, "Dana"}),
		spanner.Insert("sch1.Person", []string{"id", "name"}, []any{3, "Lee"}),
		spanner.Insert("sch2.Account", []string{"id", "is_blocked", "nick_name"}, []any{7, false, "Vacation Fund"}),
		spanner.Insert("sch2.Account", []string{"id", "is_blocked", "nick_name"}, []any{16, true, "Vacation Fund"}),
		spanner.Insert("sch2.Account", []string{"id", "is_blocked", "nick_name"}, []any{20, false, "Rainy Day Fund"}),
		spanner.Insert("sch1.PersonOwnAccount", []string{"id", "account_id"}, []any{1, 7}),
		spanner.Insert("sch1.PersonOwnAccount", []string{"id", "account_id"}, []any{2, 20}),
		spanner.Insert("sch1.PersonOwnAccount", []string{"id", "account_id"}, []any{3, 16}),
	}); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// the graph's rows, in NORMAL and PROFILE modes
	owns := []string{"Alex Vacation Fund", "Dana Rainy Day Fund", "Lee Vacation Fund"}
	for _, c := range []struct {
		sql  string
		want []string
	}{
		{`GRAPH sch2.FinGraph MATCH (p:Person)-[:Owns]->(a:Account) RETURN p.name, a.nick_name`, owns},
		{"GRAPH sch2.`FinGraph` MATCH (p:Person)-[o:Owns]->(a:Account {is_blocked: true}) RETURN p.name", []string{"Lee"}},
		{`SELECT gt.name, gt.nick_name FROM GRAPH_TABLE(sch2.FinGraph MATCH (p:Person)-[:Owns]->(a:Account) COLUMNS (p.name, a.nick_name)) AS gt`, owns},
		{`GRAPH sch2.FinGraph MATCH (n:Account) RETURN n.id ORDER BY n.id`, []string{"16", "20", "7"}},
	} {
		for _, mode := range []string{"NORMAL", "PROFILE"} {
			var it *spanner.RowIterator
			if mode == "NORMAL" {
				it = client.Single().Query(ctx, spanner.Statement{SQL: c.sql})
			} else {
				it = client.Single().QueryWithStats(ctx, spanner.Statement{SQL: c.sql})
			}
			got, err := rowValues(it)
			sort.Strings(got)
			if err != nil || strings.Join(got, "; ") != strings.Join(c.want, "; ") {
				t.Errorf("%s in %s mode: %v (%v); want %v", c.sql, mode, got, err, c.want)
			}
		}
	}

	// PLAN and PROFILE: the element tables' Table Scans, by schema
	target := func(n *sppb.PlanNode) string { return strings.ToLower(md(n, "scan_target")) }
	scansOf := func(want ...string) func(t *testing.T, p planView) {
		return func(t *testing.T, p planView) {
			t.Helper()
			got := map[string]bool{}
			for _, n := range p.scans("TableScan") {
				got[target(n)] = true
			}
			for _, w := range want {
				if !got[w] {
					t.Errorf("want a Table Scan of %s:\n%s", w, p)
				}
			}
		}
	}
	for _, s := range []planShape{
		{name: "edge pattern", sql: `GRAPH sch2.FinGraph MATCH (p:Person)-[:Owns]->(a:Account) RETURN p.name, a.nick_name`, rows: 3,
			check: scansOf("sch1.person", "sch1.personownaccount", "sch2.account")},
		{name: "node pattern", sql: `GRAPH sch2.FinGraph MATCH (n:Account) RETURN n.id ORDER BY n.id`, rows: 3, check: scansOf("sch2.account")},
		{name: "GRAPH_TABLE", sql: `SELECT gt.name FROM GRAPH_TABLE(sch2.FinGraph MATCH (p:Person) COLUMNS (p.name)) AS gt`, rows: 3, check: scansOf("sch1.person")},
	} {
		runPlanShape(t, ctx, client, s)
	}

	// INFORMATION_SCHEMA.PROPERTY_GRAPHS: schema sch2, name FinGraph
	rows, err := rowValues(client.Single().Query(ctx, spanner.Statement{SQL: `SELECT PROPERTY_GRAPH_CATALOG, PROPERTY_GRAPH_SCHEMA, PROPERTY_GRAPH_NAME FROM INFORMATION_SCHEMA.PROPERTY_GRAPHS`}))
	if err != nil || strings.Join(rows, "; ") != " sch2 FinGraph" {
		t.Errorf("INFORMATION_SCHEMA.PROPERTY_GRAPHS = %q (%v); want catalog '', schema sch2, name FinGraph", rows, err)
	}
	var js string
	if err := client.Single().Query(ctx, spanner.Statement{SQL: `SELECT TO_JSON_STRING(PROPERTY_GRAPH_METADATA_JSON) FROM INFORMATION_SCHEMA.PROPERTY_GRAPHS WHERE PROPERTY_GRAPH_SCHEMA = 'sch2' AND PROPERTY_GRAPH_NAME = 'FinGraph'`}).Do(func(r *spanner.Row) error {
		return r.Column(0, &js)
	}); err != nil {
		t.Fatalf("PROPERTY_GRAPH_METADATA_JSON: %v", err)
	}
	var meta struct {
		Schema, Name string
		NodeTables   []struct{ Name, BaseSchemaName, BaseTableName string }
		EdgeTables   []struct {
			Name, BaseSchemaName, BaseTableName string
			SourceNodeTable                     struct{ NodeTableName string }
			DestinationNodeTable                struct{ NodeTableName string }
		}
	}
	if err := json.Unmarshal([]byte(js), &meta); err != nil {
		t.Fatalf("PROPERTY_GRAPH_METADATA_JSON %s: %v", js, err)
	}
	var elems []string
	for _, n := range meta.NodeTables {
		elems = append(elems, n.Name+"="+n.BaseSchemaName+"."+n.BaseTableName)
	}
	for _, e := range meta.EdgeTables {
		elems = append(elems, e.Name+"="+e.BaseSchemaName+"."+e.BaseTableName+" "+e.SourceNodeTable.NodeTableName+"->"+e.DestinationNodeTable.NodeTableName)
	}
	sort.Strings(elems)
	if want := "Account=sch2.Account, Person=sch1.Person, PersonOwnAccount=sch1.PersonOwnAccount Person->Account"; meta.Schema != "sch2" || meta.Name != "FinGraph" || strings.Join(elems, ", ") != want {
		t.Errorf("PROPERTY_GRAPH_METADATA_JSON: schema %q, name %q, elements %q; want sch2, FinGraph, %q\n%s", meta.Schema, meta.Name, strings.Join(elems, ", "), want, js)
	}

	// GetDatabaseDdl writes it back as created
	got, err := da.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: db})
	if err != nil {
		t.Fatal(err)
	}
	var graphDDL string
	for _, s := range got.GetStatements() {
		if strings.Contains(s, "PROPERTY GRAPH") {
			graphDDL = s
		}
	}
	if !strings.Contains(graphDDL, "PROPERTY GRAPH sch2.FinGraph") || !strings.Contains(graphDDL, "sch1.Person") ||
		!strings.Contains(graphDDL, "sch1.PersonOwnAccount") || strings.Contains(graphDDL, " AS Person") {
		t.Errorf("GetDatabaseDdl's graph = %q; want sch2.FinGraph over sch1.Person, sch2.Account and sch1.PersonOwnAccount, as created", graphDDL)
	}

	// the graph is sch2's
	if _, err := rowValues(client.Single().Query(ctx, spanner.Statement{SQL: `GRAPH FinGraph MATCH (p:Person) RETURN p.name`})); status.Code(err) != codes.InvalidArgument ||
		!strings.Contains(fmt.Sprint(err), "FinGraph") {
		t.Errorf("GRAPH FinGraph (the default schema has none) = %v; want INVALID_ARGUMENT naming it", err)
	}
	if err := ddl(`CREATE PROPERTY GRAPH nosuch.G NODE TABLES (sch1.Person)`); status.Code(err) != codes.NotFound || !strings.Contains(fmt.Sprint(err), "nosuch") {
		t.Errorf("CREATE PROPERTY GRAPH nosuch.G = %v; want NOT_FOUND naming the schema", err)
	}
	// "You must drop database objects that use the named schema before
	// dropping the schema" (<https://docs.cloud.google.com/spanner/docs/named-schemas>)
	if err := ddl(`DROP SCHEMA sch2`); status.Code(err) != codes.FailedPrecondition || !strings.Contains(fmt.Sprint(err), "FinGraph") {
		t.Errorf("DROP SCHEMA sch2 with sch2.FinGraph in it = %v; want FAILED_PRECONDITION naming the graph", err)
	}
	if err := ddl(`DROP PROPERTY GRAPH sch2.FinGraph`); err != nil {
		t.Fatalf("DROP PROPERTY GRAPH sch2.FinGraph: %v", err)
	}
	if rows, err := rowValues(client.Single().Query(ctx, spanner.Statement{SQL: `SELECT PROPERTY_GRAPH_NAME FROM INFORMATION_SCHEMA.PROPERTY_GRAPHS`})); err != nil || len(rows) != 0 {
		t.Errorf("INFORMATION_SCHEMA.PROPERTY_GRAPHS after DROP PROPERTY GRAPH = %v (%v); want none", rows, err)
	}
	// a graph in the default schema over a named schema's tables
	if err := ddl(`CREATE PROPERTY GRAPH PeopleGraph NODE TABLES (sch1.Person)`); err != nil {
		t.Fatalf("CREATE PROPERTY GRAPH PeopleGraph NODE TABLES (sch1.Person): %v", err)
	}
	if got, err := rowValues(client.Single().Query(ctx, spanner.Statement{SQL: `GRAPH PeopleGraph MATCH (p:Person) RETURN p.name ORDER BY p.name`})); err != nil ||
		strings.Join(got, "; ") != "Alex; Dana; Lee" {
		t.Errorf("GRAPH PeopleGraph = %v (%v); want Alex; Dana; Lee", got, err)
	}
}
