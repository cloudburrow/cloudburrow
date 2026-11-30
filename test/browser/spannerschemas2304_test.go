//go:build browser

package browser

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

// TestSpannerStudioNamedSchemaObjects (#2304), in the emulators shard: a
// database with Google's named schema example
// (<https://docs.cloud.google.com/spanner/docs/named-schemas>: CREATE SCHEMA
// sch1, a table, index and view in it) beside default-schema objects of the
// same names, and a default-schema property graph. Spanner Studio's
// Explorer lists the default schema's objects at the top, its Graphs node
// the graph with its Nodes and Edges, and its Schemas node ("In the Explorer
// pane, click the toggle node to expand the Schemas drop-down list") sch1
// with sch1.Singers, sch1.SingersByName and sch1.SingerNames; Preview data
// on sch1.Singers queries that table. The database's Overview, Indexes and
// Views list the named schema's objects as schema.name, and sch1.Singers's
// page reads its own columns and indexes, and its Data tab inserts, edits
// and deletes its rows.
func TestSpannerStudioNamedSchemaObjects(t *testing.T) {
	needService(t, "spanner")
	project := uniqueProject(t)
	q := "?project=" + project
	inst := fmt.Sprintf("browser-nsch-%d", time.Now().UnixNano()%1e8)
	body, _ := json.Marshal(map[string]string{"displayName": "Named schemas instance", "instance": inst, "edition": "Enterprise",
		"configType": "Regional", "regionalConfig": "regional-us-central1", "unit": "Nodes", "nodes": "1",
		"scaling": "Manual allocation"})
	if code, out := consoleDo(t, http.MethodPost, "/api/resources/spanner"+q, string(body)); code != http.StatusOK {
		t.Fatalf("Create instance through the console API = %d: %s", code, out)
	}
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{inst}, "Action": "dropinstance"})
		consoleDo(t, http.MethodPost, "/api/actions/spanner"+q, string(b))
	})
	ddl := strings.Join([]string{
		"CREATE TABLE Singers (SingerId INT64 NOT NULL, Name STRING(MAX)) PRIMARY KEY (SingerId)",
		"CREATE TABLE Follows (SingerId INT64 NOT NULL, FollowedId INT64 NOT NULL) PRIMARY KEY (SingerId, FollowedId)",
		"CREATE SCHEMA sch1",
		"CREATE TABLE sch1.Singers (SingerId INT64 NOT NULL, FirstName STRING(1024), LastName STRING(1024)) PRIMARY KEY (SingerId)",
		"CREATE INDEX sch1.SingersByName ON sch1.Singers (LastName)",
		"CREATE VIEW sch1.SingerNames SQL SECURITY INVOKER AS SELECT s.SingerId, s.LastName FROM sch1.Singers AS s",
		"CREATE PROPERTY GRAPH MusicGraph NODE TABLES (Singers) EDGE TABLES (Follows SOURCE KEY (SingerId) REFERENCES Singers (SingerId) " +
			"DESTINATION KEY (FollowedId) REFERENCES Singers (SingerId))",
	}, ";\n") + ";"
	mk, _ := json.Marshal(map[string]any{"Path": []string{inst}, "Action": "createdatabase", "Values": map[string]string{"database": "schemas", "ddl": ddl}})
	if code, out := consoleDo(t, http.MethodPost, "/api/actions/spanner"+q, string(mk)); code != http.StatusOK {
		t.Fatalf("Create database with schema sch1 through the console API = %d: %s", code, out)
	}
	ins, _ := json.Marshal(map[string]any{"instance": inst, "database": "schemas", "write": true,
		"sql": "INSERT INTO sch1.Singers (SingerId, FirstName, LastName) VALUES (1, 'Marc', 'Richards')"})
	if code, out := consoleDo(t, http.MethodPost, "/api/studio/spanner"+q+"&call=run", string(ins)); code != http.StatusOK || !strings.Contains(out, "row") {
		t.Fatalf("INSERT INTO sch1.Singers through Spanner Studio = %d: %s", code, out)
	}

	p := open(t)
	p.navigate("/spanner/" + inst + "/schemas" + q)
	p.waitFor(`document.querySelector("#view .side-nav #tab-studio") !== null`)
	p.run(chromedp.Click(chromedp.CSS(`#tab-studio`)))
	p.waitFor(`document.querySelector("#spanner-explorer .spanner-explorer-schema[data-schema=sch1]") !== null`)

	// The Explorer: the default schema's objects at the top, sch1's under
	// Schemas, and the graph under Graphs.
	type group struct {
		Summary string   `json:"summary"`
		Items   []string `json:"items"`
	}
	var top, sch1 []group
	groupsJS := `[...%s.querySelectorAll(":scope > details.spanner-explorer-group")].map((g) => ({
		summary: g.querySelector("summary").textContent,
		items: [...g.querySelectorAll(":scope > ul > li")].map((li) => (li.querySelector("summary .mono") || li).textContent) }))`
	p.eval(fmt.Sprintf(groupsJS, `document.querySelector("#spanner-explorer")`), &top)
	p.eval(fmt.Sprintf(groupsJS, `document.querySelector("#spanner-explorer .spanner-explorer-schema[data-schema=sch1]")`), &sch1)
	find := func(gs []group, prefix string) group {
		for _, g := range gs {
			if strings.HasPrefix(g.Summary, prefix) {
				return g
			}
		}
		return group{}
	}
	for _, c := range []struct {
		where string
		gs    []group
		title string
		want  string
	}{
		{"the Explorer", top, "Tables (2)", "Follows,Singers"},
		{"the Explorer", top, "Views (0)", ""},
		{"the Explorer", top, "Indexes (0)", ""},
		{"the Explorer", top, "Graphs (1)", "MusicGraph"},
		{"the Explorer", top, "Schemas (1)", ""},
		{"sch1", sch1, "Tables (1)", "sch1.Singers"},
		{"sch1", sch1, "Views (1)", "sch1.SingerNames"},
		{"sch1", sch1, "Indexes (1)", "sch1.SingersByName (sch1.Singers)"},
		{"sch1", sch1, "Graphs (0)", ""},
	} {
		g := find(c.gs, strings.SplitN(c.title, " (", 2)[0]+" (")
		if g.Summary != c.title || strings.Join(g.Items, ",") != c.want {
			t.Errorf("%s's %s group is %q with %q; want %q with %q", c.where, strings.SplitN(c.title, " ", 2)[0], g.Summary, g.Items, c.title, c.want)
		}
	}
	var graph []string
	p.eval(`[...document.querySelectorAll("#spanner-explorer .spanner-explorer-graph details.spanner-explorer-group")].map((g) =>
		g.querySelector("summary").textContent + ": " + [...g.querySelectorAll("li")].map((li) => li.textContent).join(","))`, &graph)
	if strings.Join(graph, " | ") != "Nodes (1): Singers | Edges (1): Follows" {
		t.Errorf("MusicGraph's Explorer node reads %q; want Nodes (1): Singers and Edges (1): Follows", graph)
	}

	// Preview data on sch1.Singers queries the named schema's table, once
	// its toggle node is expanded.
	p.run(chromedp.Click(chromedp.CSS(`#spanner-explorer .spanner-explorer-schema[data-schema=sch1] > summary`)))
	p.waitFor(`document.querySelector("#spanner-explorer .spanner-explorer-schema[data-schema=sch1]").open`)
	p.run(chromedp.Click(chromedp.CSS(`#spanner-explorer .spanner-explorer-schema[data-schema=sch1] button[aria-label="View actions for sch1.Singers"]`)))
	p.waitFor(`document.querySelector(".bq-menu:not([hidden])") !== null`)
	p.clickText(`.bq-menu:not([hidden]) [role="menuitem"]`, "Preview data")
	p.waitFor(`(document.querySelector("#spanner-results") || {}).textContent?.includes("Richards")`)
	var sql string
	p.eval(`document.querySelector("#spanner-editor").value`, &sql)
	if sql != "SELECT * FROM `sch1`.`Singers` LIMIT 100;" {
		t.Errorf("Preview data on sch1.Singers wrote %q; want SELECT * FROM `sch1`.`Singers` LIMIT 100;", sql)
	}

	// The database's Overview, Indexes and Views.
	tables := readDataPage(t, "spanner", project, inst, "schemas").rows("tables")
	if tables["sch1.Singers"]["Columns"] != "3" || tables["sch1.Singers"]["Indexes"] != "1" || tables["Singers"]["Columns"] != "2" {
		t.Errorf("the database's Overview tables are %v; want sch1.Singers (3 columns, 1 index) beside Singers (2 columns)", tables)
	}
	if ix := readDataPage(t, "spanner", project, inst, "schemas").rows("indexes"); ix["sch1.SingersByName"]["Table"] != "sch1.Singers" {
		t.Errorf("the database's Indexes are %v; want sch1.SingersByName on sch1.Singers", ix)
	}
	if v := readDataPage(t, "spanner", project, inst, "schemas").rows("views"); v["sch1.SingerNames"] == nil {
		t.Errorf("the database's Views are %v; want sch1.SingerNames", v)
	}
	p.navigate("/spanner/" + inst + "/schemas" + q)
	p.waitFor(`[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes("sch1.Singers"))`)

	// sch1.Singers's own page: its columns and index, and its Data tab.
	cols := readDataPage(t, "spanner", project, inst, "schemas", "sch1.Singers").rows("columns")
	if cols["FirstName"] == nil || cols["SingerId"]["Key"] != "PK 1" || cols["Name"] != nil {
		t.Errorf("sch1.Singers's Schema tab is %v; want its own columns (FirstName, LastName, SingerId PK 1), not Singers's", cols)
	}
	if ix := readDataPage(t, "spanner", project, inst, "schemas", "sch1.Singers").rows("indexes"); ix["SingersByName"]["Columns"] != "LastName" {
		t.Errorf("sch1.Singers's Indexes tab is %v; want SingersByName on LastName", ix)
	}
	p.navigate("/spanner/" + inst + "/schemas/sch1.Singers" + q + "&tab=data")
	p.waitFor(`[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes("Richards"))`)
	p.waitFor(`document.querySelector(".modal") === null`)
	p.clickText("#view .page-actions button", "Insert row")
	p.waitFor(`document.querySelector(".modal.is-open #f-col_SingerId") !== null`)
	setField(p, ".modal.is-open", "f-col_SingerId", "2")
	setField(p, ".modal.is-open", "f-col_FirstName", "Catalina")
	setField(p, ".modal.is-open", "f-col_LastName", "Smith")
	p.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
	p.waitFor(`document.querySelector(".modal") === null`)
	rows := func() map[string]map[string]string {
		return readDataPage(t, "spanner", project, inst, "schemas", "sch1.Singers").rows("data")
	}
	if r := rows(); r["2"]["FirstName"] != "Catalina" {
		t.Fatalf("after Insert row sch1.Singers's rows are %v; want 2 Catalina", r)
	}
	p.navigate("/spanner/" + inst + "/schemas/sch1.Singers" + q + "&tab=data")
	p.waitFor(`document.querySelector('button[aria-label="Actions for 2"]') !== null`)
	p.run(chromedp.Click(chromedp.CSS(`button[aria-label="Actions for 2"]`)))
	p.clickText(`.overflow-menu:not([hidden]) [role="menuitem"]`, "Edit row")
	p.waitFor(`document.querySelector(".modal.is-open #f-col_FirstName") !== null`)
	setField(p, ".modal.is-open", "f-col_FirstName", "Cat")
	p.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
	p.waitFor(`document.querySelector(".modal") === null`)
	if r := rows(); r["2"]["FirstName"] != "Cat" || r["2"]["LastName"] != "Smith" {
		t.Fatalf("after Edit row sch1.Singers's rows are %v; want 2 Cat Smith", r)
	}
	p.navigate("/spanner/" + inst + "/schemas/sch1.Singers" + q + "&tab=data")
	p.waitFor(`document.querySelector('button[aria-label="Actions for 2"]') !== null`)
	p.run(chromedp.Click(chromedp.CSS(`button[aria-label="Actions for 2"]`)))
	p.clickText(`.overflow-menu:not([hidden]) [role="menuitem"]`, "Delete row")
	p.confirmByName("2")
	p.waitFor(`document.querySelector(".modal") === null`)
	if r := rows(); r["2"] != nil || r["1"] == nil {
		t.Errorf("after Delete row sch1.Singers's rows are %v; want 1 alone", r)
	}
	if r := readDataPage(t, "spanner", project, inst, "schemas", "Singers").rows("data"); len(r) != 0 {
		t.Errorf("the default schema's Singers holds %v; want none of sch1.Singers's rows", r)
	}

	p.navigate("/spanner/" + inst + "/schemas" + q)
	p.waitFor(`document.querySelector("#view .side-nav #tab-studio") !== null`)
	p.run(chromedp.Click(chromedp.CSS(`#tab-studio`)))
	p.waitFor(`document.querySelector("#spanner-explorer .spanner-explorer-schema[data-schema=sch1]") !== null`)
	t.Run("WCAG", func(t *testing.T) {
		for _, u := range p.unnamedControls() {
			t.Errorf("Spanner Studio's Explorer with a named schema: an unnamed %s", u)
		}
		for _, c := range p.contrastFailures() {
			t.Errorf("Spanner Studio's Explorer with a named schema: %s", c)
		}
	})
}

// TestSpannerNamedSchemaPostgreSQL (#2304): a PostgreSQL database's named
// schema (CREATE SCHEMA sch1, <https://docs.cloud.google.com/spanner/docs/named-schemas>)
// is under the Explorer's Schemas node with sch1.singers, the public
// schema's tables at the top, and sch1.singers's page reads its own columns
// and rows.
func TestSpannerNamedSchemaPostgreSQL(t *testing.T) {
	needService(t, "spanner")
	project := uniqueProject(t)
	q := "?project=" + project
	inst := fmt.Sprintf("browser-nspg-%d", time.Now().UnixNano()%1e8)
	body, _ := json.Marshal(map[string]string{"displayName": "PG named schemas", "instance": inst, "edition": "Standard",
		"configType": "Regional", "regionalConfig": "regional-us-central1", "unit": "Nodes", "nodes": "1",
		"scaling": "Manual allocation"})
	if code, out := consoleDo(t, http.MethodPost, "/api/resources/spanner"+q, string(body)); code != http.StatusOK {
		t.Fatalf("Create instance through the console API = %d: %s", code, out)
	}
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{inst}, "Action": "dropinstance"})
		consoleDo(t, http.MethodPost, "/api/actions/spanner"+q, string(b))
	})
	ddl := "CREATE TABLE singers (id bigint PRIMARY KEY, name varchar);\nCREATE SCHEMA sch1;\n" +
		"CREATE TABLE sch1.singers (id bigint PRIMARY KEY, first_name varchar, last_name varchar);\n" +
		"CREATE INDEX singers_by_last ON sch1.singers (last_name);"
	mk, _ := json.Marshal(map[string]any{"Path": []string{inst}, "Action": "createdatabase",
		"Values": map[string]string{"database": "pgschemas", "dialect": "PostgreSQL", "ddl": ddl}})
	if code, out := consoleDo(t, http.MethodPost, "/api/actions/spanner"+q, string(mk)); code != http.StatusOK {
		t.Fatalf("Create PostgreSQL database with schema sch1 through the console API = %d: %s", code, out)
	}
	ins, _ := json.Marshal(map[string]any{"instance": inst, "database": "pgschemas", "write": true,
		"sql": "INSERT INTO sch1.singers (id, first_name, last_name) VALUES (1, 'Marc', 'Richards')"})
	if code, out := consoleDo(t, http.MethodPost, "/api/studio/spanner"+q+"&call=run", string(ins)); code != http.StatusOK || !strings.Contains(out, "row") {
		t.Fatalf("INSERT INTO sch1.singers through Spanner Studio = %d: %s", code, out)
	}
	if tables := readDataPage(t, "spanner", project, inst, "pgschemas").rows("tables"); tables["sch1.singers"]["Columns"] != "3" || tables["singers"]["Columns"] != "2" {
		t.Errorf("the PostgreSQL database's Overview tables are %v; want sch1.singers (3 columns) beside singers (2)", tables)
	}
	if ix := readDataPage(t, "spanner", project, inst, "pgschemas").rows("indexes"); ix["sch1.singers_by_last"]["Table"] != "sch1.singers" {
		t.Errorf("the PostgreSQL database's Indexes are %v; want sch1.singers_by_last on sch1.singers", ix)
	}
	if cols := readDataPage(t, "spanner", project, inst, "pgschemas", "sch1.singers").rows("columns"); cols["first_name"] == nil || cols["name"] != nil {
		t.Errorf("sch1.singers's Schema tab is %v; want its own columns", cols)
	}
	if r := readDataPage(t, "spanner", project, inst, "pgschemas", "sch1.singers").rows("data"); r["1"]["last_name"] != "Richards" {
		t.Errorf("sch1.singers's Data tab is %v; want 1 Richards", r)
	}

	p := open(t)
	p.navigate("/spanner/" + inst + "/pgschemas" + q + "&tab=studio")
	p.waitFor(`document.querySelector("#spanner-explorer .spanner-explorer-schema[data-schema=sch1]") !== null`)
	var names struct{ Top, Sch1 []string }
	p.eval(`({ top: [...document.querySelectorAll("#spanner-explorer > details.spanner-explorer-group > ul > .spanner-explorer-table summary .mono")].map((n) => n.textContent),
		sch1: [...document.querySelectorAll("#spanner-explorer .spanner-explorer-schema[data-schema=sch1] .spanner-explorer-table summary .mono")].map((n) => n.textContent) })`, &names)
	if strings.Join(names.Top, ",") != "singers" || strings.Join(names.Sch1, ",") != "sch1.singers" {
		t.Errorf("the PostgreSQL Explorer lists %q at the top and %q under sch1; want singers and sch1.singers", names.Top, names.Sch1)
	}
}
