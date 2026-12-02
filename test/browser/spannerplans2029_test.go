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

// TestSpannerQueryPlanView (#2029), in the emulators shard, whose instance
// serves Spanner. Spanner Studio's Explanation tab draws a query's plan as
// Google's query plan visualizer does
// (https://docs.cloud.google.com/spanner/docs/tune-query-with-visualizer):
// after Run (PROFILE mode), a card per operator, top-down from the
// Distributed union through Serialize result and the Filter scan to the
// Table scan "on Singers" marked "Full scan" with its warning, the local
// distributed union hidden (Google's Filter scan figure); each card's Rows
// returned, and but for the Filter scan, coupled with its scan, Latency
// and CPU time; the Highest row count chip; the Query summary (Total
// elapsed time, CPU time, Rows returned, Rows scanned, Remote calls) and
// Prominent operators, and "Query optimizer version: 8"; a card's Iterator information with the execution
// statistics Google's operator pages list (Scanned rows, a seek's Seek
// count, Latency,
// Cumulative latency, CPU time, Cumulative CPU time, Rows returned, Number
// of executions; a Distributed union's Remote calls); Expanded and
// Compact; and Download JSON. Explain (PLAN mode) of a query through an
// index draws its Index scan, and selecting it shows its Iterator
// information, with the Seek condition. An INTERSECT and a TABLESAMPLE
// query draw their operators too, and so does a query of a named schema's
// table (CREATE SCHEMA), its Table scan on schema.table.
func TestSpannerQueryPlanView(t *testing.T) {
	needService(t, "spanner")
	project := uniqueProject(t)
	q := "?project=" + project
	inst := fmt.Sprintf("browser-plan-%d", time.Now().UnixNano()%1e8)
	body, _ := json.Marshal(map[string]string{"displayName": "Plan instance", "instance": inst, "edition": "Standard",
		"configType": "Regional", "regionalConfig": "regional-us-central1", "unit": "Nodes", "nodes": "1",
		"scaling": "Manual allocation"})
	if code, out := consoleDo(t, http.MethodPost, "/api/resources/spanner"+q, string(body)); code != http.StatusOK {
		t.Fatalf("Create instance through the console API = %d: %s", code, out)
	}
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{inst}, "Action": "dropinstance"})
		consoleDo(t, http.MethodPost, "/api/actions/spanner"+q, string(b))
	})
	mk, _ := json.Marshal(map[string]any{"Path": []string{inst}, "Action": "createdatabase", "Values": map[string]string{"database": "plandb",
		"ddl": "CREATE TABLE Singers (SingerId INT64 NOT NULL, FirstName STRING(1024), LastName STRING(1024)) PRIMARY KEY (SingerId);\nCREATE INDEX SingersByLastName ON Singers(LastName);\n" +
			"CREATE SCHEMA mus;\nCREATE TABLE mus.Artists (ArtistId INT64 NOT NULL, Name STRING(MAX)) PRIMARY KEY (ArtistId);"}})
	if code, out := consoleDo(t, http.MethodPost, "/api/actions/spanner"+q, string(mk)); code != http.StatusOK {
		t.Fatalf("Create database through the console API = %d: %s", code, out)
	}
	ins, _ := json.Marshal(map[string]any{"instance": inst, "database": "plandb", "write": true,
		"sql": "INSERT INTO Singers (SingerId, FirstName, LastName) VALUES (1, 'Marc', 'Richards'), (2, 'Catalina', 'Smith'), (3, 'Alice', 'Trentor')"})
	if code, out := consoleDo(t, http.MethodPost, "/api/studio/spanner"+q+"&call=run", string(ins)); code != http.StatusOK || !strings.Contains(out, "3 row") {
		t.Fatalf("insert through Spanner Studio = %d: %s", code, out)
	}

	ins, _ = json.Marshal(map[string]any{"instance": inst, "database": "plandb", "write": true,
		"sql": "INSERT INTO mus.Artists (ArtistId, Name) VALUES (1, 'Lea'), (2, 'David')"})
	if code, out := consoleDo(t, http.MethodPost, "/api/studio/spanner"+q+"&call=run", string(ins)); code != http.StatusOK || !strings.Contains(out, "2 row") {
		t.Fatalf("insert into the named schema through Spanner Studio = %d: %s", code, out)
	}

	p := open(t)
	p.navigate("/spanner/" + inst + "/plandb" + q)
	p.waitFor(`document.querySelector("#view .side-nav #tab-studio") !== null`)
	p.run(chromedp.Click(chromedp.CSS(`#tab-studio`)))
	p.waitFor(`document.querySelector("#spanner-explorer").textContent.includes("Singers")`)
	setSQL := func(sql string) {
		p.eval(fmt.Sprintf(`(() => { const e = document.querySelector("#spanner-editor"); e.value = %q;
			e.dispatchEvent(new Event("input", { bubbles: true })); return true; })()`, sql), nil)
	}
	setSQL("SELECT SingerId, FirstName FROM Singers")
	p.run(chromedp.Click(chromedp.CSS(`#spanner-run`)))
	p.waitFor(`(document.querySelector("#spanner-results") || {}).textContent?.includes("Catalina")`)
	p.run(chromedp.Click(chromedp.CSS(`#spanner-tab-explanation`)))
	p.waitFor(`document.querySelectorAll(".spanner-plan-card").length > 0`)

	var cards []struct {
		Name, Text string
		Depth      int
	}
	p.eval(`[...document.querySelectorAll(".spanner-plan-card")].map((c) => {
		let d = 0; for (let x = c.parentElement; x && !x.classList.contains("spanner-plan-graph"); x = x.parentElement) if (x.tagName === "UL") d++;
		return { Name: c.querySelector(".spanner-plan-name").textContent, Text: c.textContent, Depth: d } })`, &cards)
	var names []string
	for _, c := range cards {
		names = append(names, c.Name)
	}
	if strings.Join(names, ",") != "Distributed union,Serialize result,Filter scan,Table scan" {
		t.Fatalf("the plan's cards are %v; want Distributed union, Serialize result, Filter scan, Table scan, top-down (the local distributed union hidden)", names)
	}
	if !(cards[0].Depth < cards[1].Depth && cards[1].Depth < cards[2].Depth && cards[2].Depth < cards[3].Depth) {
		t.Errorf("the cards' depths are %+v; want each below the one before", cards)
	}
	if f := cards[2].Text; !strings.Contains(f, "Rows returned: 3") || strings.Contains(f, "Latency:") {
		t.Errorf("the Filter scan card reads %q; want its rows and no times", f)
	}
	scan := cards[3].Text
	for _, w := range []string{"on Singers", "Full scan", "Rows returned: 3", "Latency:", "CPU time:", "Highest row count"} {
		if !strings.Contains(scan, w) {
			t.Errorf("the Table scan card reads %q; want %q", scan, w)
		}
	}
	p.waitFor(`document.querySelector(".spanner-plan-card .spanner-plan-warning") !== null`)
	var summary map[string]string
	p.eval(`Object.fromEntries([...document.querySelectorAll("#spanner-query-summary dt")].map((d) => [d.textContent, d.nextElementSibling.textContent]))`, &summary)
	for _, k := range []string{"Total elapsed time", "CPU time", "Rows returned", "Rows scanned"} {
		if summary[k] == "" {
			t.Errorf("the Query summary is %v; want %s", summary, k)
		}
	}
	if summary["Rows returned"] != "3" || summary["Rows scanned"] != "3" || summary["Remote calls"] != "0" {
		t.Errorf("the Query summary is %v; want 3 rows returned, 3 scanned and 0 remote calls", summary)
	}
	// Manage the query optimizer (read 2026-12-01): the Explanation tab
	// shows "Query optimizer version: 9"; a query that sets none runs with
	// the default, 8
	p.waitFor(`(document.querySelector("#spanner-optimizer-version") || {}).textContent === "Query optimizer version: 8"`)
	// a card's Iterator information: the Table scan's, then the
	// Distributed union's
	iterStats := func(card string) map[string]string {
		p.eval(fmt.Sprintf(`(() => { [...document.querySelectorAll(".spanner-plan-card")].find((c) => c.querySelector(".spanner-plan-name").textContent === %q).click(); return true })()`, card), nil)
		p.waitFor(`document.querySelector("#spanner-iterator-info") !== null`)
		var m map[string]string
		p.eval(`Object.fromEntries([...document.querySelectorAll("#spanner-iterator-info dt")].map((d) => [d.textContent, d.nextElementSibling.textContent]))`, &m)
		return m
	}
	ts := iterStats("Table scan")
	for _, k := range []string{"Latency", "Cumulative latency", "CPU time", "Cumulative CPU time", "Execution method", "Scan method"} {
		if ts[k] == "" {
			t.Errorf("the Table scan's Iterator information is %v; want %s", ts, k)
		}
	}
	if ts["Scanned rows"] != "3" || ts["Rows returned"] != "3" || ts["Number of executions"] != "1" {
		t.Errorf("the Table scan's Iterator information is %v; want 3 scanned, 3 returned, 1 execution", ts)
	}
	if _, ok := ts["Seek count"]; ok {
		t.Errorf("the full Table scan's Iterator information is %v; want no Seek count", ts)
	}
	if du := iterStats("Distributed union"); du["Remote calls"] != "0" || du["Cumulative latency"] == "" {
		t.Errorf("the Distributed union's Iterator information is %v; want Remote calls 0 and its Cumulative latency", du)
	}
	p.run(chromedp.Click(chromedp.CSS(`#spanner-iterator-info .link-button`)))
	p.waitFor(`document.querySelector("#spanner-query-summary") !== null`)
	p.waitFor(`document.querySelector("#spanner-prominent") !== null && document.querySelector("#spanner-prominent").textContent.includes("Highest row count")`)
	p.waitFor(`document.querySelector("#spanner-plan-download") !== null`)

	// Compact hides the chips and the times.
	p.run(chromedp.Click(chromedp.CSS(`#spanner-plan-compact`)))
	p.waitFor(`document.querySelector(".spanner-plan-tree.is-compact") !== null && document.querySelector(".spanner-plan-card .spanner-plan-times") === null`)
	p.run(chromedp.Click(chromedp.CSS(`#spanner-plan-expanded`)))
	p.waitFor(`document.querySelector(".spanner-plan-card .spanner-plan-times") !== null`)

	// Explain through the index: its Index scan, and the Iterator information.
	setSQL("SELECT LastName FROM Singers@{FORCE_INDEX=SingersByLastName} WHERE LastName = 'Smith'")
	p.run(chromedp.Click(chromedp.CSS(`#spanner-explain`)))
	p.waitFor(`[...document.querySelectorAll(".spanner-plan-card")].some((c) => c.textContent.includes("Index scan") && c.textContent.includes("on SingersByLastName"))`)
	p.waitFor(`![...document.querySelectorAll(".spanner-plan-card")].some((c) => c.textContent.includes("Full scan") || c.textContent.includes("Rows returned"))`)
	p.eval(`(() => { [...document.querySelectorAll(".spanner-plan-card")].find((c) => c.textContent.includes("Index scan")).click(); return true })()`, nil)
	p.waitFor(`(document.querySelector("#spanner-iterator-info") || {}).textContent?.includes("Seek condition")`)
	p.waitFor(`document.querySelector("#spanner-iterator-info").textContent.includes("$LastName = 'Smith'")`)

	// Run a seek on the key: its Table scan's Seek count (query-operators-leaf:
	// "The number of look-ups or seeks performed by this Scan Operator").
	setSQL("SELECT LastName FROM Singers WHERE SingerId = 1")
	p.run(chromedp.Click(chromedp.CSS(`#spanner-run`)))
	p.run(chromedp.Click(chromedp.CSS(`#spanner-tab-explanation`)))
	p.waitFor(`[...document.querySelectorAll(".spanner-plan-card")].some((c) => c.textContent.includes("Table scan") && c.textContent.includes("Rows returned: 1"))`)
	if sk := iterStats("Table scan"); sk["Seek count"] != "1" || sk["Scanned rows"] != "1" {
		t.Errorf("the seeking Table scan's Iterator information is %v; want Seek count 1 and 1 scanned", sk)
	}

	// A set operation and a sample, which the first planner refused:
	// INTERSECT's Union all of Union inputs under a Hash aggregate and a
	// Filter, and TABLESAMPLE's Random id assign under a Sort limit.
	setSQL("SELECT FirstName FROM Singers INTERSECT DISTINCT SELECT FirstName FROM Singers WHERE SingerId > 1")
	p.run(chromedp.Click(chromedp.CSS(`#spanner-explain`)))
	p.waitFor(`(() => { const n = [...document.querySelectorAll(".spanner-plan-card .spanner-plan-name")].map((e) => e.textContent);
		return ["Filter", "Hash aggregate", "Union all", "Union input"].every((w) => n.includes(w)) })()`)
	setSQL("SELECT FirstName FROM Singers TABLESAMPLE RESERVOIR (2 ROWS)")
	p.run(chromedp.Click(chromedp.CSS(`#spanner-run`)))
	p.run(chromedp.Click(chromedp.CSS(`#spanner-tab-explanation`)))
	p.waitFor(`(() => { const c = [...document.querySelectorAll(".spanner-plan-card")];
		const s = c.find((e) => e.querySelector(".spanner-plan-name").textContent === "Sort limit");
		return s && s.textContent.includes("Rows returned: 2") && c.some((e) => e.querySelector(".spanner-plan-name").textContent === "Random id assign") })()`)

	// A named schema's table: its Table scan on mus.Artists, with its rows.
	setSQL("SELECT Name FROM mus.Artists")
	p.run(chromedp.Click(chromedp.CSS(`#spanner-run`)))
	p.waitFor(`(document.querySelector("#spanner-results") || {}).textContent?.includes("David")`)
	p.run(chromedp.Click(chromedp.CSS(`#spanner-tab-explanation`)))
	p.waitFor(`[...document.querySelectorAll(".spanner-plan-card")].some((c) => c.textContent.includes("Table scan") && c.textContent.includes("on mus.Artists") && c.textContent.includes("Rows returned: 2"))`)
}
