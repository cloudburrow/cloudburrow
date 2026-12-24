//go:build browser

package browser

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	instance "cloud.google.com/go/spanner/admin/instance/apiv1"
	"cloud.google.com/go/spanner/admin/instance/apiv1/instancepb"
	cdppage "github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/kb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/cloudburrow/cloudburrow/internal/localclient"
)

// The Explorer's named schemas through the official admin client (#2304).
// Google's Spanner Studio Explorer lists a database's Tables, Indexes,
// Views, Change streams, ML models, Roles and Graphs (with their Nodes and
// Edges) (<https://docs.cloud.google.com/spanner/docs/manage-data-using-console>),
// and a named schema's objects under the Schemas node ("In the Explorer
// pane, click the toggle node to expand the Schemas drop-down list",
// <https://docs.cloud.google.com/spanner/docs/named-schemas>). These tests
// make each kind of object, in the default schema and in a named one, with
// the official Go admin clients, and read the Explorer and the database's
// Overview back in the browser.

// spannerExplorerFixture is an instance made through the official instance
// admin client, and the clients the test makes its database with.
type spannerExplorerFixture struct {
	project, inst string
	opts          []option.ClientOption
	db            *database.DatabaseAdminClient
	ia            *instance.InstanceAdminClient
}

func newSpannerExplorerFixture(t *testing.T, prefix string) spannerExplorerFixture {
	t.Helper()
	// Spanner Graph requires the Enterprise edition or higher.
	return newSpannerExplorerFixtureEdition(t, prefix, instancepb.Instance_ENTERPRISE)
}

// newSpannerExplorerFixtureEdition is newSpannerExplorerFixture with an
// instance of edition (#2342: geo-partitioning placements need Enterprise
// Plus).
func newSpannerExplorerFixtureEdition(t *testing.T, prefix string, edition instancepb.Instance_Edition) spannerExplorerFixture {
	t.Helper()
	needService(t, "spanner")
	addr := strings.TrimSpace(os.Getenv(envSpanner))
	if addr == "" {
		t.Skipf("%s is not set: the database is made with the official admin client", envSpanner)
	}
	ctx := context.Background()
	f := spannerExplorerFixture{project: uniqueProject(t), inst: fmt.Sprintf("%s-%d", prefix, time.Now().UnixNano()%1e8),
		opts: []option.ClientOption{option.WithEndpoint(addr), option.WithoutAuthentication(), instanceGRPC(),
			option.WithGRPCDialOption(grpc.WithTransportCredentials(insecure.NewCredentials()))}}
	ia, err := instance.NewInstanceAdminClient(ctx, f.opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ia.Close() })
	f.ia = ia
	op, err := ia.CreateInstance(ctx, &instancepb.CreateInstanceRequest{Parent: "projects/" + f.project, InstanceId: f.inst,
		Instance: &instancepb.Instance{Config: "projects/" + f.project + "/instanceConfigs/emulator-config",
			DisplayName: "Explorer named schemas", NodeCount: 1, Edition: edition}})
	if err == nil {
		_, err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	t.Cleanup(func() {
		_ = ia.DeleteInstance(context.Background(), &instancepb.DeleteInstanceRequest{Name: "projects/" + f.project + "/instances/" + f.inst})
	})
	f.db, err = database.NewDatabaseAdminClient(ctx, f.opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.db.Close() })
	return f
}

// create makes the database with CreateDatabase and then its schema with
// UpdateDatabaseDdl: a PostgreSQL database takes no extra statements on
// CreateDatabase.
func (f spannerExplorerFixture) create(t *testing.T, id string, dialect databasepb.DatabaseDialect, ddl []string) string {
	t.Helper()
	ctx := context.Background()
	create := "CREATE DATABASE `" + id + "`"
	if dialect == databasepb.DatabaseDialect_POSTGRESQL {
		create = `CREATE DATABASE "` + id + `"`
	}
	op, err := f.db.CreateDatabase(ctx, &databasepb.CreateDatabaseRequest{Parent: "projects/" + f.project + "/instances/" + f.inst,
		CreateStatement: create, DatabaseDialect: dialect})
	if err == nil {
		_, err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("CreateDatabase %s: %v", id, err)
	}
	name := "projects/" + f.project + "/instances/" + f.inst + "/databases/" + id
	for _, st := range ddl {
		uop, err := f.db.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: name, Statements: []string{st}})
		if err == nil {
			err = uop.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("UpdateDatabaseDdl on %s, %s: %v", id, st, err)
		}
	}
	return name
}

// explorerGroup is one of the Explorer's groups: its summary, "Tables (2)",
// and its items' names.
type explorerGroup struct {
	Summary string   `json:"summary"`
	Items   []string `json:"items"`
}

// explorerGroups reads the groups directly under the element root selects.
func explorerGroups(p *tab, root string) []explorerGroup {
	var gs []explorerGroup
	p.eval(fmt.Sprintf(`[...document.querySelector(%q).querySelectorAll(":scope > details.spanner-explorer-group")].map((g) => ({
		summary: g.querySelector("summary").textContent,
		items: [...g.querySelectorAll(":scope > ul > li")].map((li) => (li.querySelector("summary .mono") || li).textContent) }))`, root), &gs)
	return gs
}

// checkGroups compares the groups to want, each "Title (n): a,b", in order.
func checkGroups(t *testing.T, where string, got []explorerGroup, want []string) {
	t.Helper()
	var have []string
	for _, g := range got {
		have = append(have, g.Summary+": "+strings.Join(g.Items, ","))
	}
	if strings.Join(have, " | ") != strings.Join(want, " | ") {
		t.Errorf("%s's Explorer groups are\n  %s\nwant\n  %s", where, strings.Join(have, " | "), strings.Join(want, " | "))
	}
}

// TestSpannerExplorerNamedSchemaObjectsThroughTheAdminClient (#2304), in
// the emulators shard: a GoogleSQL database made through the official admin
// client with, in the default schema, two tables, a sequence, a change
// stream, a remote model, a role and a property graph, and in schema sch1
// (Google's named-schema example) a table, an index, a view, a sequence and
// a property graph. Spanner Studio's Explorer lists the default schema's
// objects at the top, each kind in its group, the database's Roles, and
// under Schemas > sch1 that schema's Tables, Views, Indexes, Sequences and
// Graphs as schema.name (no Change streams or Models there: Google keeps
// both in the default schema). The database's Overview lists sch1.Seq1
// among its Sequences. The keyboard alone opens sch1 and runs Preview data
// on sch1.Singers; the Studio with sch1 open meets the WCAG audit.
func TestSpannerExplorerNamedSchemaObjectsThroughTheAdminClient(t *testing.T) {
	f := newSpannerExplorerFixture(t, "browser-nsx")
	q := "?project=" + f.project
	name := f.create(t, "explorer", databasepb.DatabaseDialect_GOOGLE_STANDARD_SQL, []string{
		"CREATE TABLE Singers (SingerId INT64 NOT NULL, Name STRING(MAX)) PRIMARY KEY (SingerId)",
		"CREATE TABLE Follows (SingerId INT64 NOT NULL, FollowedId INT64 NOT NULL) PRIMARY KEY (SingerId, FollowedId)",
		"CREATE SEQUENCE Seq0 OPTIONS (sequence_kind = 'bit_reversed_positive')",
		"CREATE CHANGE STREAM EverythingStream FOR ALL",
		// A remote model is DDL only: nothing calls its endpoint until
		// ML.PREDICT, which this test never runs.
		"CREATE MODEL Embeddings INPUT (content STRING(MAX)) OUTPUT (embeddings ARRAY<FLOAT64>) " +
			"REMOTE OPTIONS (endpoint = '//aiplatform.googleapis.com/projects/" + f.project +
			"/locations/us-central1/publishers/google/models/text-embedding-005')",
		"CREATE ROLE analyst",
		"CREATE PROPERTY GRAPH MusicGraph NODE TABLES (Singers) EDGE TABLES (Follows SOURCE KEY (SingerId) REFERENCES Singers (SingerId) " +
			"DESTINATION KEY (FollowedId) REFERENCES Singers (SingerId))",
		"CREATE SCHEMA sch1",
		"CREATE SEQUENCE sch1.Seq1 OPTIONS (sequence_kind = 'bit_reversed_positive')",
		"CREATE TABLE sch1.Singers (SingerId INT64 NOT NULL, FirstName STRING(1024), LastName STRING(1024)) PRIMARY KEY (SingerId)",
		"CREATE INDEX sch1.SingersByName ON sch1.Singers (LastName)",
		"CREATE VIEW sch1.SingerNames SQL SECURITY INVOKER AS SELECT s.SingerId, s.LastName FROM sch1.Singers AS s",
		"CREATE PROPERTY GRAPH sch1.SingerGraph NODE TABLES (sch1.Singers)",
	})
	ctx := context.Background()
	dc, err := localclient.Spanner(ctx, name, f.opts...)
	if err != nil {
		t.Fatal(err)
	}
	defer dc.Close()
	if _, err := dc.Apply(ctx, []*spanner.Mutation{spanner.Insert("sch1.Singers", []string{"SingerId", "FirstName", "LastName"},
		[]any{int64(1), "Marc", "Richards"})}); err != nil {
		t.Fatalf("insert into sch1.Singers through the official client: %v", err)
	}

	studio := "/spanner/" + f.inst + "/explorer" + q + "&tab=studio"
	sch1 := `#spanner-explorer .spanner-explorer-schema[data-schema=sch1]`
	ready := `document.querySelector("` + sch1 + `") !== null`
	p := open(t)
	p.navigate(studio)
	p.waitFor(ready)
	checkGroups(t, "the default schema", explorerGroups(p, "#spanner-explorer"), []string{
		"Tables (2): Follows,Singers",
		"Views (0): ",
		"Indexes (0): ",
		"Change streams (1): EverythingStream",
		"Sequences (1): Seq0",
		"Models (1): Embeddings",
		"Graphs (1): MusicGraph",
		"Roles (4): analyst,public,spanner_info_reader,spanner_sys_reader",
		"Placements (0): ",
		"Schemas (1): ",
		"Queries (0): ",
	})
	checkGroups(t, "sch1", explorerGroups(p, sch1), []string{
		"Tables (1): sch1.Singers",
		"Views (1): sch1.SingerNames",
		"Indexes (1): sch1.SingersByName (sch1.Singers)",
		"Sequences (1): sch1.Seq1",
		"Graphs (1): sch1.SingerGraph",
	})
	var graph []string
	p.eval(`[...document.querySelectorAll("`+sch1+` .spanner-explorer-graph details.spanner-explorer-group")].map((g) =>
		g.querySelector("summary").textContent + ": " + [...g.querySelectorAll("li")].map((li) => li.textContent).join(","))`, &graph)
	if strings.Join(graph, " | ") != "Nodes (1): Singers | Edges (0): " {
		t.Errorf("sch1.SingerGraph's Explorer node reads %q; want Nodes (1): Singers and Edges (0)", graph)
	}

	// The Overview's Sequences and Change streams.
	page := readDataPage(t, "spanner", f.project, f.inst, "explorer")
	if seqs := page.rows("sequences"); seqs["sch1.Seq1"]["Data type"] != "INT64" || seqs["Seq0"] == nil || len(seqs) != 2 {
		t.Errorf("the database's Sequences are %v; want Seq0 and sch1.Seq1 (INT64)", seqs)
	}
	if cs := page.rows("change-streams"); cs["EverythingStream"]["Watches all tables"] != "Yes" {
		t.Errorf("the database's Change streams are %v; want EverythingStream watching all tables", cs)
	}

	t.Run("keyboard/explorer", func(t *testing.T) {
		k := open(t)
		k.navigate(studio)
		k.waitFor(ready)
		// sch1's toggle node, then its table's View actions, then Preview
		// data, by the keyboard alone.
		k.tabTo(`a.tagName === "SUMMARY" && a.parentElement.dataset.schema === "sch1"`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(`document.querySelector("` + sch1 + `").open`)
		k.tabTo(`a.getAttribute("aria-label") === "View actions for sch1.Singers"`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(`document.querySelector(".bq-menu:not([hidden])") !== null`)
		k.tabTo(`a.getAttribute("role") === "menuitem" && a.textContent.trim() === "Preview data"`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(`(document.querySelector("#spanner-results") || {}).textContent?.includes("Richards")`)
		var sql string
		k.eval(`document.querySelector("#spanner-editor").value`, &sql)
		if sql != "SELECT * FROM `sch1`.`Singers` LIMIT 100;" {
			t.Errorf("Preview data on sch1.Singers by the keyboard wrote %q; want SELECT * FROM `sch1`.`Singers` LIMIT 100;", sql)
		}
	})

	// The Explorer draws its tree, then loads the saved queries into its
	// Queries section: a node the user opens in between stays open when
	// they arrive (#3305: main run 50741630034 found sch1 closed again, so
	// its View actions was out of the tab order). The saved queries are
	// held back two seconds so that the node is opened before they arrive.
	t.Run("keyboard/explorer-open-while-saved-queries-load", func(t *testing.T) {
		k := open(t)
		k.run(cmd(cdppage.AddScriptToEvaluateOnNewDocument, cdppage.AddScriptToEvaluateOnNewDocumentParams{Source: `(() => {
			const fetch0 = window.fetch;
			window.fetch = (...args) => {
				const url = String(args[0] && args[0].url || args[0]);
				if (!url.includes("call=savedqueries")) return fetch0(...args);
				return new Promise((r) => setTimeout(r, 2000)).then(() => fetch0(...args))
					.then((res) => { setTimeout(() => { window.cbSavedQueriesLoaded = true; }, 500); return res; });
			};
		})()`}))
		k.navigate(studio)
		k.waitFor(ready)
		k.tabTo(`a.tagName === "SUMMARY" && a.parentElement.dataset.schema === "sch1"`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(`document.querySelector("` + sch1 + `").open`)
		var loadedFirst bool
		k.eval(`window.cbSavedQueriesLoaded === true`, &loadedFirst)
		if loadedFirst {
			t.Fatal("the saved queries arrived before sch1 was opened: the test did not open it in between")
		}
		k.waitFor(`window.cbSavedQueriesLoaded === true && document.querySelector("#spanner-explorer-queries") !== null`)
		var stillOpen bool
		k.eval(`document.querySelector("`+sch1+`").open`, &stillOpen)
		if !stillOpen {
			t.Fatal("sch1, opened by the keyboard while the saved queries loaded, closed again when they arrived")
		}
		k.tabTo(`a.getAttribute("aria-label") === "View actions for sch1.Singers"`)
	})

	auditScreens(t, []a11yPage{
		{"Spanner Studio's Explorer with schema sch1 open", studio, settled + " && " + ready,
			`document.querySelector("` + sch1 + `").open = true`},
	})
}

// TestSpannerExplorerNamedSchemaPostgreSQLThroughTheAdminClient (#2304), in
// the emulators shard: a PostgreSQL database made through the official
// admin client with, in the public schema, a table, a sequence and a change
// stream, and in schema sch1 a table, an index, a view and a
// sequence (Google's PostgreSQL named-schema example: CREATE SEQUENCE
// sch1.sequence BIT_REVERSED_POSITIVE). The Explorer lists the public
// schema's objects at the top, the system Roles, no Models or Graphs
// (Spanner Graph and models are GoogleSQL's), and sch1's as schema.name under Schemas; the
// Overview lists sch1.seq1 among its Sequences. The keyboard opens sch1;
// the Studio with sch1 open meets the WCAG audit.
func TestSpannerExplorerNamedSchemaPostgreSQLThroughTheAdminClient(t *testing.T) {
	f := newSpannerExplorerFixture(t, "browser-nsxpg")
	q := "?project=" + f.project
	f.create(t, "pgexplorer", databasepb.DatabaseDialect_POSTGRESQL, []string{
		"CREATE TABLE singers (id bigint PRIMARY KEY, name varchar)",
		"CREATE SEQUENCE seq0 BIT_REVERSED_POSITIVE",
		"CREATE CHANGE STREAM everything FOR ALL",
		"CREATE SCHEMA sch1",
		"CREATE SEQUENCE sch1.seq1 BIT_REVERSED_POSITIVE",
		"CREATE TABLE sch1.singers (id bigint PRIMARY KEY, first_name varchar, last_name varchar)",
		"CREATE INDEX singers_by_last ON sch1.singers (last_name)",
		"CREATE VIEW sch1.singer_names SQL SECURITY INVOKER AS SELECT s.id, s.last_name FROM sch1.singers AS s",
	})

	studio := "/spanner/" + f.inst + "/pgexplorer" + q + "&tab=studio"
	sch1 := `#spanner-explorer .spanner-explorer-schema[data-schema=sch1]`
	ready := `document.querySelector("` + sch1 + `") !== null`
	p := open(t)
	p.navigate(studio)
	p.waitFor(ready)
	checkGroups(t, "the public schema", explorerGroups(p, "#spanner-explorer"), []string{
		"Tables (1): singers",
		"Views (0): ",
		"Indexes (0): ",
		"Change streams (1): everything",
		"Sequences (1): seq0",
		"Roles (3): public,spanner_info_reader,spanner_sys_reader",
		"Placements (0): ",
		"Schemas (1): ",
		"Queries (0): ",
	})
	checkGroups(t, "sch1", explorerGroups(p, sch1), []string{
		"Tables (1): sch1.singers",
		"Views (1): sch1.singer_names",
		"Indexes (1): sch1.singers_by_last (sch1.singers)",
		"Sequences (1): sch1.seq1",
	})
	if seqs := readDataPage(t, "spanner", f.project, f.inst, "pgexplorer").rows("sequences"); seqs["sch1.seq1"] == nil || seqs["seq0"] == nil || len(seqs) != 2 {
		t.Errorf("the PostgreSQL database's Sequences are %v; want seq0 and sch1.seq1", seqs)
	}

	t.Run("keyboard/explorer", func(t *testing.T) {
		k := open(t)
		k.navigate(studio)
		k.waitFor(ready)
		k.tabTo(`a.tagName === "SUMMARY" && a.parentElement.dataset.schema === "sch1"`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(`document.querySelector("` + sch1 + `").open`)
		k.tabTo(`a.getAttribute("aria-label") === "View actions for sch1.singers"`)
		k.run(chromedp.KeyEvent(kb.Enter))
		k.waitFor(`document.querySelector(".bq-menu:not([hidden])") !== null`)
		k.tabTo(`a.getAttribute("role") === "menuitem" && a.textContent.trim() === "Insert data"`)
		k.run(chromedp.KeyEvent(kb.Enter))
		var sql string
		k.eval(`document.querySelector("#spanner-editor").value`, &sql)
		if !strings.HasPrefix(sql, `INSERT INTO "sch1"."singers" ("id", "first_name", "last_name")`) {
			t.Errorf("Insert data on sch1.singers by the keyboard wrote %q; want INSERT INTO \"sch1\".\"singers\" with its three columns", sql)
		}
	})

	auditScreens(t, []a11yPage{
		{"PostgreSQL Spanner Studio's Explorer with schema sch1 open", studio, settled + " && " + ready,
			`document.querySelector("` + sch1 + `").open = true`},
	})
}
