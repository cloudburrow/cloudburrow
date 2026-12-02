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

// TestSpannerStudioGraphInNamedSchema (#2029), in the emulators shard: on
// an Enterprise instance with Google's property graph in a named schema
// (sch2.FinGraph over sch1.Person, sch2.Account and sch1.PersonOwnAccount,
// <https://docs.cloud.google.com/spanner/docs/graph/create-update-drop-schema>,
// "Create a property graph in a named schema"), Spanner Studio runs GRAPH
// sch2.FinGraph and shows its rows, and its Explanation draws the plan: a
// Table scan on each element table, named by its schema. Explain of a
// GRAPH_TABLE over it draws its Table scan on sch1.Person. The Explorer
// (#2304) lists the graph under Schemas > sch2 > Graphs, with its Nodes
// and Edges, and each schema's tables as schema.name. It needs
// CloudBurrow's patched emulator (third_party/spanner-emulator patch 0004).
func TestSpannerStudioGraphInNamedSchema(t *testing.T) {
	needService(t, "spanner")
	project := uniqueProject(t)
	q := "?project=" + project
	inst := fmt.Sprintf("browser-sgraph-%d", time.Now().UnixNano()%1e8)
	body, _ := json.Marshal(map[string]string{"displayName": "Schema graph instance", "instance": inst, "edition": "Enterprise",
		"configType": "Regional", "regionalConfig": "regional-us-central1", "unit": "Nodes", "nodes": "1",
		"scaling": "Manual allocation"})
	if code, out := consoleDo(t, http.MethodPost, "/api/resources/spanner"+q, string(body)); code != http.StatusOK {
		t.Fatalf("Create instance (Enterprise) through the console API = %d: %s", code, out)
	}
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{inst}, "Action": "dropinstance"})
		consoleDo(t, http.MethodPost, "/api/actions/spanner"+q, string(b))
	})
	ddl := strings.Join([]string{
		"CREATE SCHEMA sch1",
		"CREATE SCHEMA sch2",
		"CREATE TABLE sch1.Person (id INT64 NOT NULL, name STRING(MAX)) PRIMARY KEY (id)",
		"CREATE TABLE sch2.Account (id INT64 NOT NULL, is_blocked BOOL, nick_name STRING(MAX)) PRIMARY KEY (id)",
		"CREATE TABLE sch1.PersonOwnAccount (id INT64 NOT NULL, account_id INT64 NOT NULL, FOREIGN KEY (account_id) REFERENCES sch2.Account (id)) PRIMARY KEY (id, account_id), INTERLEAVE IN PARENT sch1.Person ON DELETE CASCADE",
		"CREATE OR REPLACE PROPERTY GRAPH sch2.FinGraph NODE TABLES (sch1.Person, sch2.Account) EDGE TABLES (" +
			"sch1.PersonOwnAccount SOURCE KEY (id) REFERENCES Person (id) DESTINATION KEY (account_id) REFERENCES Account (id) LABEL Owns)",
	}, ";\n") + ";"
	mk, _ := json.Marshal(map[string]any{"Path": []string{inst}, "Action": "createdatabase", "Values": map[string]string{"database": "schemagraph", "ddl": ddl}})
	if code, out := consoleDo(t, http.MethodPost, "/api/actions/spanner"+q, string(mk)); code != http.StatusOK {
		t.Fatalf("Create database with sch2.FinGraph through the console API = %d: %s", code, out)
	}
	for _, sql := range []string{
		"INSERT INTO sch2.Account (id, is_blocked, nick_name) VALUES (7, false, 'Vacation Fund'), (16, true, 'Vacation Fund'), (20, false, 'Rainy Day Fund')",
		"INSERT INTO sch1.Person (id, name) VALUES (1, 'Alex'), (2, 'Dana'), (3, 'Lee')",
		"INSERT INTO sch1.PersonOwnAccount (id, account_id) VALUES (1, 7), (2, 20), (3, 16)",
	} {
		ins, _ := json.Marshal(map[string]any{"instance": inst, "database": "schemagraph", "write": true, "sql": sql})
		if code, out := consoleDo(t, http.MethodPost, "/api/studio/spanner"+q+"&call=run", string(ins)); code != http.StatusOK || !strings.Contains(out, "row") {
			t.Fatalf("%s through Spanner Studio = %d: %s", sql, code, out)
		}
	}

	p := open(t)
	p.navigate("/spanner/" + inst + "/schemagraph" + q)
	p.waitFor(`document.querySelector("#view .side-nav #tab-studio") !== null`)
	p.run(chromedp.Click(chromedp.CSS(`#tab-studio`)))
	// the Explorer (#2304): sch2's Graphs holds sch2.FinGraph with its
	// element tables, and each schema its own tables, named schema.name
	sch := func(s string) string { return `#spanner-explorer .spanner-explorer-schema[data-schema=` + s + `]` }
	p.waitFor(fmt.Sprintf(`document.querySelector(%q) !== null && document.querySelector("#spanner-editor") !== null`, sch("sch2")+" .spanner-explorer-graph"))
	var explorer struct {
		Sch1, Sch2, Graph []string
		Top               string
	}
	p.eval(fmt.Sprintf(`(() => {
		const names = (s) => [...document.querySelectorAll(s + " .spanner-explorer-table summary .mono")].map((n) => n.textContent);
		const g = document.querySelector(%q);
		return { sch1: names(%q), sch2: names(%q),
			graph: [g.querySelector("summary .mono").textContent,
				...[...g.querySelectorAll("details.spanner-explorer-group")].map((d) => d.querySelector("summary").textContent + ": " +
					[...d.querySelectorAll("li")].map((li) => li.textContent).join(","))],
			top: [...document.querySelectorAll("#spanner-explorer > details.spanner-explorer-group > summary")].map((s) => s.textContent).join(", ") };
	})()`, sch("sch2")+" .spanner-explorer-graph", sch("sch1"), sch("sch2")), &explorer)
	if strings.Join(explorer.Sch1, ",") != "sch1.Person,sch1.PersonOwnAccount" || strings.Join(explorer.Sch2, ",") != "sch2.Account" {
		t.Errorf("the Explorer's Schemas list sch1 %q and sch2 %q; want sch1.Person, sch1.PersonOwnAccount and sch2.Account", explorer.Sch1, explorer.Sch2)
	}
	if got := strings.Join(explorer.Graph, " | "); got != "sch2.FinGraph | Nodes (2): Account,Person | Edges (1): PersonOwnAccount" {
		t.Errorf("sch2's Graphs read %q; want sch2.FinGraph with Nodes Account, Person and Edges PersonOwnAccount", got)
	}
	// Models and Roles too (#2304): the database's system roles; and
	// Placements and Queries (#2342), none here.
	if want := "Tables (0), Views (0), Indexes (0), Change streams (0), Sequences (0), Models (0), Graphs (0), Roles (3), Placements (0), Schemas (2), Queries (0)"; explorer.Top != want {
		t.Errorf("the Explorer's top level is %q; want %q", explorer.Top, want)
	}
	setSQL := func(sql string) {
		p.eval(fmt.Sprintf(`(() => { const e = document.querySelector("#spanner-editor"); e.value = %q;
			e.dispatchEvent(new Event("input", { bubbles: true })); return true; })()`, sql), nil)
	}
	scanCards := `[...document.querySelectorAll(".spanner-plan-card")].filter((c) => c.textContent.includes("Table scan")).map((c) => c.textContent)`

	// Run: the graph's rows, and a Table scan on each element table
	setSQL("GRAPH sch2.FinGraph MATCH (p:Person)-[:Owns]->(a:Account) RETURN p.name AS name, a.nick_name AS nick_name")
	p.run(chromedp.Click(chromedp.CSS(`#spanner-run`)))
	p.waitFor(`(() => { const r = (document.querySelector("#spanner-results") || {}).textContent || "";
		return r.includes("Dana") && r.includes("Rainy Day Fund") && r.includes("Lee") })()`)
	p.run(chromedp.Click(chromedp.CSS(`#spanner-tab-explanation`)))
	p.waitFor(`document.querySelectorAll(".spanner-plan-card").length > 0`)
	var scans []string
	p.eval(scanCards, &scans)
	for _, want := range []string{"on sch1.Person", "on sch1.PersonOwnAccount", "on sch2.Account"} {
		if !strings.Contains(strings.Join(scans, " | "), want) {
			t.Errorf("the Table scan cards read %q; want one %s", scans, want)
		}
	}

	// Explain: GRAPH_TABLE over the named schema's graph
	setSQL("SELECT gt.name FROM GRAPH_TABLE(sch2.FinGraph MATCH (p:Person) COLUMNS (p.name)) AS gt")
	p.run(chromedp.Click(chromedp.CSS(`#spanner-explain`)))
	p.waitFor(fmt.Sprintf(`%s.some((c) => c.includes("on sch1.Person"))`, scanCards))

	t.Run("WCAG", func(t *testing.T) {
		for _, u := range p.unnamedControls() {
			t.Errorf("Spanner Studio's plan of a named schema's graph: an unnamed %s", u)
		}
		for _, c := range p.contrastFailures() {
			t.Errorf("Spanner Studio's plan of a named schema's graph: %s", c)
		}
	})
}
