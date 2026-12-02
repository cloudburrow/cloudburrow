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
	"github.com/chromedp/chromedp/kb"
)

// TestSpannerStudioPlanVisualizerTools (#2029), in the emulators shard:
// the rest of Google's query plan visualizer
// (https://docs.cloud.google.com/spanner/docs/tune-query-with-visualizer,
// read 2026-12-02). "Highlighting something in the editor changes the Run
// command to Run selected", which runs the selection alone; "The thickness
// of lines connecting each node represents the row count", the count
// shown "when you hold the pointer over a connector"; the zoom control;
// the execution plan mini-map ("Drag directly on the mini-map or click
// where you'd like to focus"); "Selecting a machine group in the timeline
// highlights on the visual plan what part of the query was executed on
// that group"; and a plan saved with DOWNLOAD JSON viewed again by
// entering "PROTO:" and the JSON in a new editor tab, Run, and the
// Explanation tab. The controls are reached with the keyboard and the
// screen passes the WCAG checks.
func TestSpannerStudioPlanVisualizerTools(t *testing.T) {
	needService(t, "spanner")
	project := uniqueProject(t)
	q := "?project=" + project
	inst := fmt.Sprintf("browser-viz-%d", time.Now().UnixNano()%1e8)
	body, _ := json.Marshal(map[string]string{"displayName": "Visualizer", "instance": inst, "edition": "Standard",
		"configType": "Regional", "regionalConfig": "regional-us-central1", "unit": "Nodes", "nodes": "1",
		"scaling": "Manual allocation"})
	if code, out := consoleDo(t, http.MethodPost, "/api/resources/spanner"+q, string(body)); code != http.StatusOK {
		t.Fatalf("Create instance through the console API = %d: %s", code, out)
	}
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{inst}, "Action": "dropinstance"})
		consoleDo(t, http.MethodPost, "/api/actions/spanner"+q, string(b))
	})
	mk, _ := json.Marshal(map[string]any{"Path": []string{inst}, "Action": "createdatabase", "Values": map[string]string{"database": "vizdb",
		"ddl": "CREATE TABLE Singers (SingerId INT64 NOT NULL, FirstName STRING(1024)) PRIMARY KEY (SingerId);\n" +
			"CREATE TABLE Albums (SingerId INT64 NOT NULL, AlbumId INT64 NOT NULL, AlbumTitle STRING(MAX)) PRIMARY KEY (SingerId, AlbumId), INTERLEAVE IN PARENT Singers ON DELETE CASCADE;"}})
	if code, out := consoleDo(t, http.MethodPost, "/api/actions/spanner"+q, string(mk)); code != http.StatusOK {
		t.Fatalf("Create database through the console API = %d: %s", code, out)
	}
	studio := func(call string, v map[string]any) (int, string) {
		v["instance"], v["database"] = inst, "vizdb"
		b, _ := json.Marshal(v)
		return consoleDo(t, http.MethodPost, "/api/studio/spanner"+q+"&call="+call, string(b))
	}
	for _, sql := range []string{
		"INSERT INTO Singers (SingerId, FirstName) VALUES (1, 'Marc'), (2, 'Catalina'), (3, 'Alice'), (4, 'Lea')",
		"INSERT INTO Albums (SingerId, AlbumId, AlbumTitle) VALUES (1, 1, 'Total Junk'), (2, 1, 'Green'), (2, 2, 'Terrified'), (2, 3, 'Play')",
	} {
		if code, out := studio("run", map[string]any{"write": true, "sql": sql}); code != http.StatusOK || !strings.Contains(out, "row(s) affected") {
			t.Fatalf("%s through Spanner Studio = %d: %s", sql, code, out)
		}
	}
	// the API: PROTO: and a downloaded plan draws it, running nothing
	code, out := studio("explain", map[string]any{"sql": "SELECT FirstName FROM Singers WHERE SingerId = 2"})
	var explained struct {
		PlanJSON json.RawMessage `json:"planJson"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(out), &explained) != nil || len(explained.PlanJSON) == 0 {
		t.Fatalf("Explain through the console API = %d: %s", code, out)
	}
	if code, out := studio("run", map[string]any{"sql": "PROTO: " + string(explained.PlanJSON)}); code != http.StatusOK ||
		!strings.Contains(out, `"kind":"plan"`) || !strings.Contains(out, `"scan_target":"Singers"`) || strings.Contains(out, `"rows":[`) {
		t.Fatalf("PROTO: with the downloaded plan through the console API = %d: %s", code, out)
	}
	if code, out := studio("run", map[string]any{"sql": "PROTO: {\"planNodes\": [{\"index\": 4}]}"}); code == http.StatusOK || !strings.Contains(out, "has index 4") {
		t.Fatalf("PROTO: with a malformed plan = %d: %s; want it refused, naming the index", code, out)
	}

	p := open(t)
	p.navigate("/spanner/" + inst + "/vizdb" + q)
	p.waitFor(`document.querySelector("#view .side-nav #tab-studio") !== null`)
	p.run(chromedp.Click(chromedp.CSS(`#tab-studio`)))
	p.waitFor(`document.querySelector("#spanner-explorer").textContent.includes("Albums")`)
	p.eval(`(() => { try { sessionStorage.clear(); } catch {} return true })()`, nil)
	setSQL := func(sql string) {
		p.eval(fmt.Sprintf(`(() => { const e = document.querySelector("#spanner-editor"); e.value = %q;
			e.dispatchEvent(new Event("input", { bubbles: true })); return true; })()`, sql), nil)
	}

	// Run selected: the selection alone runs
	first := "SELECT FirstName FROM Singers WHERE SingerId = 1"
	second := "SELECT s.FirstName, a.AlbumTitle FROM Singers s JOIN Albums a ON s.SingerId = a.SingerId WHERE s.SingerId = 2"
	setSQL(first + ";\n" + second)
	p.waitFor(`document.querySelector("#spanner-run").textContent.trim() === "Run"`)
	p.eval(fmt.Sprintf(`(() => { const e = document.querySelector("#spanner-editor"); e.focus(); e.setSelectionRange(%d, %d);
		e.dispatchEvent(new Event("select", { bubbles: true })); return true })()`, len(first)+2, len(first)+2+len(second)), nil)
	p.waitFor(`document.querySelector("#spanner-run").textContent.trim() === "Run selected"`)
	p.run(chromedp.Click(chromedp.CSS(`#spanner-run`)))
	p.waitFor(`(document.querySelector("#spanner-results") || {}).textContent?.includes("Terrified")`)
	var cells []string
	p.eval(`[...document.querySelectorAll("#spanner-results-table tbody td")].map((c) => c.textContent)`, &cells)
	if len(cells) != 6 || strings.Contains(strings.Join(cells, ","), "Marc") {
		t.Errorf("Run selected returned the cells %q; want the second query's 3 rows of 2 columns, not the first's", cells)
	}
	p.eval(`(() => { const e = document.querySelector("#spanner-editor"); e.setSelectionRange(0, 0);
		e.dispatchEvent(new Event("select", { bubbles: true })); return true })()`, nil)
	p.waitFor(`document.querySelector("#spanner-run").textContent.trim() === "Run"`)

	// the connectors: one into each visible card but the root, as thick as
	// its rows, the count in its tooltip
	p.run(chromedp.Click(chromedp.CSS(`#spanner-tab-explanation`)))
	p.waitFor(`document.querySelectorAll(".spanner-plan-card").length > 2`)
	var edges []struct {
		Rows  string  `json:"rows"`
		Title string  `json:"title"`
		Width float64 `json:"width"`
		Card  string  `json:"card"`
	}
	p.eval(`[...document.querySelectorAll("#spanner-plan-graph .spanner-plan-edge")].map((e) => ({ rows: e.dataset.rows, title: e.title,
		width: e.getBoundingClientRect().width, card: e.parentElement.querySelector(":scope > .spanner-plan-card .spanner-plan-rows")?.textContent || "" }))`, &edges)
	var cardCount int
	p.eval(`document.querySelectorAll("#spanner-plan-graph .spanner-plan-card").length`, &cardCount)
	if len(edges) != cardCount-1 {
		t.Errorf("%d connectors for %d cards; want one into each card but the root's", len(edges), cardCount)
	}
	widthOf := map[string]float64{}
	for _, e := range edges {
		if e.Rows == "" || e.Card != "Rows returned: "+e.Rows || !strings.HasPrefix(e.Title, e.Rows+" row") {
			t.Errorf("a connector of %q rows reads %q under a card of %q; want the card's rows in its tooltip", e.Rows, e.Title, e.Card)
		}
		widthOf[e.Rows] = e.Width
	}
	if widthOf["3"] == 0 || widthOf["1"] == 0 || widthOf["3"] <= widthOf["1"] {
		t.Errorf("connector widths by rows %v; want more rows drawn thicker", widthOf)
	}

	// the zoom control
	p.run(chromedp.Click(chromedp.CSS(`#spanner-plan-zoom-in`)))
	p.waitFor(`document.querySelector("#spanner-plan-zoom-level").textContent === "125%" && document.querySelector("#spanner-plan-graph .spanner-plan-tree").style.zoom === "1.25"`)
	p.run(chromedp.Click(chromedp.CSS(`#spanner-plan-zoom-reset`)))
	p.waitFor(`document.querySelector("#spanner-plan-zoom-level").textContent === "100%"`)
	t.Run("keyboard", func(t *testing.T) {
		p.eval(`(() => { document.querySelector("#spanner-plan-expanded").focus(); return true })()`, nil)
		p.tabTo(`a.id === "spanner-plan-zoom-out"`)
		p.run(chromedp.KeyEvent(kb.Enter))
		p.waitFor(`document.querySelector("#spanner-plan-zoom-level").textContent === "75%"`)
		p.tabTo(`a.id === "spanner-plan-map"`)
		p.run(chromedp.KeyEvent(kb.ArrowRight))
		p.run(chromedp.Click(chromedp.CSS(`#spanner-plan-zoom-reset`)))
		p.waitFor(`document.querySelector("#spanner-plan-zoom-level").textContent === "100%"`)
	})

	// the mini-map: a box for each card, the view framed; at 200% a
	// click on its far corner moves the plan there
	p.waitFor(`document.querySelectorAll("#spanner-plan-map .spanner-plan-map-box").length === document.querySelectorAll("#spanner-plan-graph .spanner-plan-card").length`)
	p.run(chromedp.Click(chromedp.CSS(`#spanner-plan-zoom-in`)), chromedp.Click(chromedp.CSS(`#spanner-plan-zoom-in`)),
		chromedp.Click(chromedp.CSS(`#spanner-plan-zoom-in`)), chromedp.Click(chromedp.CSS(`#spanner-plan-zoom-in`)))
	p.waitFor(`document.querySelector("#spanner-plan-zoom-level").textContent === "200%"`)
	p.waitFor(`(() => { const g = document.querySelector("#spanner-plan-graph"); return g.scrollHeight > g.clientHeight || g.scrollWidth > g.clientWidth })()`)
	p.eval(`(() => { const m = document.querySelector("#spanner-plan-map"), r = m.getBoundingClientRect();
		for (const type of ["pointerdown", "pointerup"]) m.dispatchEvent(new PointerEvent(type, { bubbles: true, clientX: r.right - 2, clientY: r.bottom - 2, pointerId: 1 }));
		return true })()`, nil)
	p.waitFor(`(() => { const g = document.querySelector("#spanner-plan-graph"); return g.scrollTop > 0 || g.scrollLeft > 0 })()`)
	p.waitFor(`(() => { const v = document.querySelector(".spanner-plan-map-view"); return parseFloat(v.style.top) > 0 || parseFloat(v.style.left) > 0 })()`)
	p.run(chromedp.Click(chromedp.CSS(`#spanner-plan-zoom-reset`)))

	// the timeline's machine group highlights its part of the plan: the
	// Root group ran it all
	p.waitFor(`document.querySelector("#spanner-query-timeline .spanner-timeline-name") !== null`)
	p.run(chromedp.Click(chromedp.CSS(`#spanner-query-timeline .spanner-timeline-name`)))
	p.waitFor(`document.querySelector("#spanner-query-timeline .spanner-timeline-name").getAttribute("aria-pressed") === "true"`)
	p.waitFor(`[...document.querySelectorAll("#spanner-plan-graph .spanner-plan-card")].every((c) => c.classList.contains("is-in-group"))`)

	t.Run("WCAG", func(t *testing.T) {
		for _, u := range p.unnamedControls() {
			t.Errorf("Spanner Studio's Explanation: an unnamed %s", u)
		}
		for _, c := range p.contrastFailures() {
			t.Errorf("Spanner Studio's Explanation: %s", c)
		}
	})
	p.run(chromedp.Click(chromedp.CSS(`#spanner-query-timeline .spanner-timeline-name`)))
	p.waitFor(`![...document.querySelectorAll("#spanner-plan-graph .spanner-plan-card")].some((c) => c.classList.contains("is-in-group"))`)

	// PROTO: in a new editor tab views the downloaded plan
	p.run(chromedp.Click(chromedp.CSS(`#spanner-new-tab`)))
	setSQL("PROTO:\n" + string(explained.PlanJSON))
	p.run(chromedp.Click(chromedp.CSS(`#spanner-run`)))
	p.waitFor(`(document.querySelector("#spanner-results") || {}).textContent?.includes("Query plan read from the JSON")`)
	p.run(chromedp.Click(chromedp.CSS(`#spanner-tab-explanation`)))
	p.waitFor(`[...document.querySelectorAll("#spanner-plan-graph .spanner-plan-card")].some((c) => c.textContent.includes("Table scan") && c.textContent.includes("Singers"))`)
	p.waitFor(`![...document.querySelectorAll("#spanner-plan-graph .spanner-plan-card")].some((c) => c.textContent.includes("Albums"))`)
}
