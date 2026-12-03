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

// TestSpannerQueryInsights2388 (#2388), in the emulators shard: a
// database's Query insights as Google's console has them (Monitor
// performance with Query insights, re-read 2026-12-02). Queries Spanner
// Studio runs fill the statistics tables; once their minute has ended the
// Query insights tab draws the Total CPU Utilization graph over the TopN
// queries and tags table, with the query's fingerprint, text, type,
// CPU (%), execution count and averages; its row opens the Query Details
// page (Avg. CPU, Avg. Latency, Avg. rows returned and scanned, Avg.
// bytes, the Query plan samples and the graphs), and a sample opens the
// sampled plan in the query plan visualizer. Lock insights says why it
// is not local.
func TestSpannerQueryInsights2388(t *testing.T) {
	needService(t, "spanner")
	project := uniqueProject(t)
	q := "?project=" + project
	inst := fmt.Sprintf("browser-qi-%d", time.Now().UnixNano()%1e8)
	body, _ := json.Marshal(map[string]string{"displayName": "Insights", "instance": inst, "edition": "Standard",
		"configType": "Regional", "regionalConfig": "regional-us-central1", "unit": "Nodes", "nodes": "1",
		"scaling": "Manual allocation"})
	if code, out := consoleDo(t, http.MethodPost, "/api/resources/spanner"+q, string(body)); code != http.StatusOK {
		t.Fatalf("Create instance through the console API = %d: %s", code, out)
	}
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{inst}, "Action": "dropinstance"})
		consoleDo(t, http.MethodPost, "/api/actions/spanner"+q, string(b))
	})
	mk, _ := json.Marshal(map[string]any{"Path": []string{inst}, "Action": "createdatabase", "Values": map[string]string{"database": "qidb",
		"ddl": "CREATE TABLE Singers (SingerId INT64 NOT NULL, FirstName STRING(1024)) PRIMARY KEY (SingerId);"}})
	if code, out := consoleDo(t, http.MethodPost, "/api/actions/spanner"+q, string(mk)); code != http.StatusOK {
		t.Fatalf("Create database through the console API = %d: %s", code, out)
	}
	studio := func(sql string) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"instance": inst, "database": "qidb", "write": true, "sql": sql, "mode": "results"})
		if code, out := consoleDo(t, http.MethodPost, "/api/studio/spanner"+q+"&call=run", string(b)); code != http.StatusOK {
			t.Fatalf("%s through Spanner Studio = %d: %s", sql, code, out)
		}
	}
	studio("INSERT INTO Singers (SingerId, FirstName) VALUES (1, 'Marc'), (2, 'Catalina'), (3, 'Alice')")
	const query = "SELECT FirstName FROM Singers WHERE SingerId > 1"
	for i := 0; i < 3; i++ {
		studio(query)
	}
	// the minute's statistics are readable once it has ended
	time.Sleep(time.Until(time.Now().UTC().Truncate(time.Minute).Add(time.Minute + time.Second)))

	p := open(t)
	p.navigate("/spanner/" + inst + "/qidb" + q)
	p.waitFor(`document.querySelector("#view .side-nav #tab-query-insights") !== null`)
	p.run(chromedp.Click(chromedp.CSS(`#tab-query-insights`)))
	p.waitFor(fmt.Sprintf(`(document.querySelector("#view") || {}).textContent?.includes(%q)`, query))
	var text string
	p.eval(`document.querySelector("#view").textContent`, &text)
	for _, want := range []string{"Total CPU Utilization (All queries)", "TopN queries and tags", "Fingerprint", "Query or Request tag",
		"Query type", "CPU (%)", "Execution count", "Avg latency (ms)", "Avg rows scanned", "Avg rows returned", "Bytes returned", "QUERY"} {
		if !strings.Contains(text, want) {
			t.Errorf("the Query insights tab has no %q", want)
		}
	}
	// the query's row opens its Query Details page
	p.eval(fmt.Sprintf(`(() => { const row = [...document.querySelectorAll("#view tr")].find((r) => r.textContent.includes(%q));
		const a = row && row.querySelector("a"); if (a) a.click(); return !!a; })()`, query), nil)
	p.waitFor(`(document.querySelector("#view") || {}).textContent?.includes("Avg. Latency (ms)")`)
	p.eval(`document.querySelector("#view").textContent`, &text)
	for _, want := range []string{query, "Avg. CPU (ms)", "Avg. rows returned", "Avg. rows scanned", "Avg. bytes", "Query plan samples"} {
		if !strings.Contains(text, want) {
			t.Errorf("the Query Details page has no %q", want)
		}
	}
	// a sample opens in the visualizer
	p.eval(`(() => { const a = [...document.querySelectorAll("#view tr a")].find((x) => x.textContent.includes("UTC")); if (a) a.click(); return !!a; })()`, nil)
	p.waitFor(`document.querySelector("#spanner-plan-graph") !== null && document.querySelector("#spanner-plan-graph").textContent.includes("Distributed union")`)

	// Lock insights is not local, and says why
	p.navigate("/spanner/" + inst + "/qidb" + q)
	p.waitFor(`document.querySelector("#view .side-nav #tab-lock-insights") !== null`)
	p.run(chromedp.Click(chromedp.CSS(`#tab-lock-insights`)))
	p.waitFor(`(document.querySelector("#view") || {}).textContent?.includes("never makes a transaction wait")`)
}
