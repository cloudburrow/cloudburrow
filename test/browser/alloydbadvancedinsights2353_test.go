//go:build browser

package browser

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

// TestAlloyDBAdvancedInsightsThroughThePage2353 (#2353), in the sql shard:
// advanced query insights, as Google's console has them
// (docs.cloud.google.com/alloydb/docs/using-advanced-query-insights):
//   - Query insights' Edit, with Enable advanced query insights features
//     for AlloyDB and Active query analysis checked, asks "Changes require
//     restart" (a PostgreSQL 16 cluster), Confirm and restart;
//   - the dashboard's Database load chart by Query, Wait event type, Wait
//     event, Database and User, each with its Top dimensions table and
//     Google's columns;
//   - Active queries: the Longest running transactions table with a
//     statement held behind another's advisory lock, under it the one it
//     waits on (blocking 1, waiting), the three scorecards, the Database
//     and User filters, Auto-refresh every 60 seconds;
//   - a transaction's Terminate connection, confirmed, ends the blocker's
//     connection, and the waiting statement then runs.
//
// Every screen meets WCAG 2.1 AA.
func TestAlloyDBAdvancedInsightsThroughThePage2353(t *testing.T) {
	needService(t, "alloydb")
	needService(t, "monitoring-explorer")
	project := uniqueProject(t)
	cluster := "projects/" + project + "/locations/us-central1/clusters/aqi-cl"
	detail := func(path ...string) string {
		t.Helper()
		q := url.Values{"project": {project}, "name": path}
		code, body := consoleDo(t, http.MethodGet, "/api/detail/alloydb?"+q.Encode(), "")
		if code != http.StatusOK {
			t.Fatalf("read %v through the console API = %d: %s", path, code, body)
		}
		return body
	}
	ready := func() {
		t.Helper()
		deadline := time.Now().Add(8 * time.Minute)
		for d := detail(cluster); !strings.Contains(d, `"Ready"`) || strings.Contains(d, `"Creating"`) ||
			strings.Contains(d, `{"label":"Status","value":"Maintenance"}`); d = detail(cluster) {
			if time.Now().After(deadline) {
				t.Fatalf("the cluster is not ready: %s", d)
			}
			time.Sleep(2 * time.Second)
		}
	}
	studio := func(sql string) (string, bool) {
		t.Helper()
		path := "/api/studio/alloydb?project=" + url.QueryEscape(project) + "&call="
		b, _ := json.Marshal(map[string]any{"instance": cluster, "database": "postgres", "user": "postgres", "password": "burrow-pw"})
		code, body := consoleDo(t, http.MethodPost, path+"signin", string(b))
		var s struct{ Session string }
		if code != http.StatusOK || json.Unmarshal([]byte(body), &s) != nil || s.Session == "" {
			t.Errorf("Studio sign-in = %d: %s", code, body)
			return body, true
		}
		defer func() {
			b, _ := json.Marshal(map[string]any{"instance": cluster, "session": s.Session})
			_, _ = consoleDo(t, http.MethodPost, path+"signout", string(b))
		}()
		b, _ = json.Marshal(map[string]any{"instance": cluster, "session": s.Session, "sql": sql})
		code, body = consoleDo(t, http.MethodPost, path+"run", string(b))
		return body, code != http.StatusOK || strings.Contains(body, `"error"`)
	}
	run := func(sql string) {
		t.Helper()
		if body, failed := studio(sql); failed {
			t.Fatalf("Studio run of %q: %s", sql, body)
		}
	}

	p := open(t)
	p.navigate("/alloydb/clusters/create?project=" + project)
	p.waitFor(`document.getElementById("f-clusterId") !== null`)
	p.submitForm(map[string]string{"clusterId": "aqi-cl", "password": "burrow-pw", "version": "POSTGRES_16", "instanceId": "primary"}, "clusterId")
	p.waitFor(listedRow("/alloydb/clusters", "aqi-cl"))
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{cluster}, "Action": "delete", "Values": map[string]string{}})
		_, _ = consoleDo(t, http.MethodPost, "/api/actions/alloydb?project="+url.QueryEscape(project), string(b))
	})
	ready()
	p.follow(cluster)
	var clusterPath string
	p.eval(`location.pathname + location.search`, &clusterPath)
	clusterPath = strings.Split(clusterPath, "&tab=")[0]

	// Edit: turn advanced query insights on, with Active query analysis.
	qiPath := clusterPath + "&tab=query-insights&subtab=qi-primary"
	p.navigate(qiPath)
	where := p.findAction("Edit")
	if where == "" {
		t.Fatal("Query insights offers no Edit")
	}
	p.clickText(where, "Edit")
	p.waitFor(`document.querySelector(".modal.is-open #f-advanced") !== null`)
	var labels []string
	p.eval(`[...document.querySelectorAll(".modal.is-open label")].map((l) => l.textContent.trim())`, &labels)
	for _, want := range []string{"Enable advanced query insights features for AlloyDB", "Wait event analysis", "Active query analysis",
		"Store query comments", "Store application tags", "Query plan sampling", "Query lengths"} {
		if !strings.Contains(strings.Join(labels, "|"), want) {
			t.Errorf("Edit has no %s: %v", want, labels)
		}
	}
	for id, v := range map[string]string{"advanced": "true", "trackActiveQueries": "true"} {
		p.eval(fmt.Sprintf(`(() => { const f = document.querySelector(".modal.is-open #f-%s"); f.checked = %q === "true";
			f.dispatchEvent(new Event("change", { bubbles: true })); return true; })()`, id, v), nil)
	}
	p.run(chromedp.Click(chromedp.CSS(`.modal.is-open button[type="submit"]`)))
	var title string
	p.waitFor(`document.querySelector(".modal.is-open form[data-confirm]") !== null`)
	p.eval(`document.querySelector(".modal.is-open #confirm-title").textContent.trim()`, &title)
	if title != "Changes require restart" {
		t.Errorf("the restart prompt is titled %q", title)
	}
	p.pressConfirm("Confirm and restart")
	p.waitFor(`document.querySelector(".modal") === null`)
	deadline := time.Now().Add(time.Minute)
	for d := detail(cluster); !strings.Contains(d, `"id":"aq-primary"`); d = detail(cluster) {
		if time.Now().After(deadline) {
			t.Fatalf("no Active queries after Edit: %s", d)
		}
		time.Sleep(2 * time.Second)
	}
	ready()

	// The workload: a table, queries, and a statement waiting on another's
	// advisory lock.
	run("CREATE TABLE aqi_items (id int PRIMARY KEY, name text)")
	run("INSERT INTO aqi_items SELECT n, 'item-' || n FROM generate_series(1, 200) AS n")
	// Load is sampled from pg_stat_activity every second, so each runs
	// for two.
	for i := 0; i < 3; i++ {
		run(fmt.Sprintf("SELECT count(*), pg_sleep(2) FROM aqi_items WHERE name LIKE 'item-%d%%'", i))
	}
	var wg sync.WaitGroup
	var blockerFailed, waiterFailed bool
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, blockerFailed = studio("SELECT pg_advisory_lock(2353), pg_sleep(240)")
	}()
	time.Sleep(2 * time.Second)
	go func() {
		defer wg.Done()
		_, waiterFailed = studio("SELECT pg_advisory_lock(2353), 'waited' AS w")
	}()

	// Active queries: the blocker, blocking 1, with the waiting statement
	// under it; their texts' constants shown as $n.
	aqPath := clusterPath + "&tab=query-insights&subtab=aq-primary"
	deadline = time.Now().Add(time.Minute)
	for d := detail(cluster); !strings.Contains(d, "(blocking 1)") || !strings.Contains(d, "↳ "); d = detail(cluster) {
		if time.Now().After(deadline) {
			t.Fatalf("Active queries has no blocking transaction: %s", d)
		}
		time.Sleep(2 * time.Second)
	}
	p.navigate(aqPath)
	blocker := `[...document.querySelectorAll("#view tbody tr")].find((r) => r.textContent.includes("(blocking 1)") && r.textContent.includes("pg_sleep($2)"))`
	p.waitFor(blocker + ` !== undefined`)
	var heads, cards []string
	p.eval(`[...document.querySelectorAll("#view thead th")].map((h) => h.textContent.trim()).filter((h) => h)`, &heads)
	for _, want := range []string{"Process ID", "Node ID", "Query", "Status", "Session duration (seconds)", "Transaction duration (seconds)",
		"Query duration (seconds)", "Wait event type", "Wait event", "Database", "Application name", "User name", "Client address"} {
		if !strings.Contains(strings.Join(heads, "|"), want) {
			t.Errorf("Longest running transactions has no %s column: %v", want, heads)
		}
	}
	p.eval(`[...document.querySelectorAll("#view .listing-summary h2")].map((h) => h.textContent.trim())`, &cards)
	if got := strings.Join(cards, "|"); got != "Connections by connection state|Connections by wait event type|Transaction durations" {
		t.Errorf("the scorecards are %q", got)
	}
	var menus []string
	p.eval(`[...document.querySelectorAll("#view .list-menus .list-menu-label > span")].map((m) => m.textContent.trim())`, &menus)
	if got := strings.Join(menus, "|"); !strings.Contains(got, "Database") || !strings.Contains(got, "User") || strings.Contains(got, "Node ID") {
		t.Errorf("Active queries' filters are %q, want Database and User (Node ID is a read pool's)", got)
	}
	var refresh string
	p.eval(`(document.querySelector("#view .auto-refresh-bar label") || {}).textContent || ""`, &refresh)
	if !strings.Contains(refresh, "Auto-refresh (every 60 seconds)") {
		t.Errorf("Auto-refresh = %q", refresh)
	}
	// The blocker's waiting process, shown under it.
	p.eval(blocker+`.querySelector("button.row-expander").click()`, nil)
	p.waitFor(`[...document.querySelectorAll("#view tr.child-row")].some((r) => r.textContent.includes("↳") && r.textContent.includes("waiting") && r.textContent.includes("Lock"))`)

	auditScreens(t, []a11yPage{
		{"Active queries, with a blocking transaction", aqPath, settled + ` && document.querySelector("#view tbody tr") !== null`, ""},
	})

	// Terminate connection: the blocker's connection ends, and the waiting
	// statement runs.
	p.navigate(aqPath)
	p.waitFor(blocker + ` !== undefined`)
	p.eval(blocker+`.querySelector(".overflow-trigger").click()`, nil)
	p.clickText("#view .overflow-item, .overflow-item", "Terminate connection")
	var dialog string
	p.waitFor(`document.querySelector(".modal.is-open form[data-confirm]") !== null`)
	p.eval(`document.querySelector(".modal.is-open #confirm-title").textContent.trim()`, &dialog)
	if dialog != "Terminate connection" {
		t.Errorf("the dialog is titled %q", dialog)
	}
	p.pressConfirm("Confirm")
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Minute):
		t.Fatal("the statements did not end a minute after Terminate connection")
	}
	if !blockerFailed || waiterFailed {
		t.Errorf("after Terminate connection: the blocker failed %v (want true), the waiter failed %v (want false)", blockerFailed, waiterFailed)
	}
	if d := detail(cluster); strings.Contains(d, "pg_sleep($2)") {
		t.Errorf("the terminated transaction is still listed")
	}

	// The dashboard: Database load by each dimension, with its table.
	deadline = time.Now().Add(3 * time.Minute)
	for d := detail(cluster); !strings.Contains(d, "FROM aqi_items WHERE name LIKE"); d = detail(cluster) {
		if time.Now().After(deadline) {
			t.Fatalf("the Queries dimension has no aqi_items query: %s", d)
		}
		time.Sleep(10 * time.Second)
	}
	for _, dim := range []struct{ id, chart, column string }{
		{"queries", "Database load by query", "Avg Exec Time (ms)"},
		{"wait-event-types", "Database load by wait event type", "Wait event type count"},
		{"wait-events", "Database load by wait event", "Wait event count"},
		{"database", "Database load by database", "Avg time spent in database (ms)"},
		{"user", "Database load by user", "Avg time spent in user (ms)"},
	} {
		path := clusterPath + "&tab=query-insights&subtab=qi-primary-" + dim.id
		p.navigate(path)
		p.waitFor(fmt.Sprintf(`document.querySelector("#view").textContent.includes(%q) && document.querySelector("#view tbody tr") !== null`, dim.chart))
		var cols []string
		p.eval(`[...document.querySelectorAll("#view thead th")].map((h) => h.textContent.trim())`, &cols)
		if !strings.Contains(strings.Join(cols, "|"), dim.column) || !strings.Contains(strings.Join(cols, "|"), "%load by chart dimension") {
			t.Errorf("%s's table has columns %v, want %s and %%load by chart dimension", dim.id, cols, dim.column)
		}
		if dim.id == "queries" || dim.id == "wait-events" {
			auditScreens(t, []a11yPage{{"Advanced query insights, " + dim.chart, path, settled + ` && document.querySelector("#view tbody tr") !== null`, ""}})
		}
	}
}
