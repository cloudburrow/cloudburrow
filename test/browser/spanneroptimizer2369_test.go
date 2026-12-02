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

// TestSpannerStudioOptimizerOptions2369 (#2369), in the emulators shard:
// the query optimizer's controls through Spanner Studio, as Manage the
// query optimizer gives them (read 2026-12-01: "In the Spanner Studio
// ... Explanation tab ... Query optimizer version"). The database option
// set by a DDL statement Studio runs (`ALTER DATABASE ... SET OPTIONS
// (optimizer_version = 6)`) is the version the Explanation reports for a
// query, a statement hint in the editor wins over it, and
// SPANNER_SYS.SUPPORTED_OPTIMIZER_VERSIONS and, after ANALYZE,
// INFORMATION_SCHEMA.SPANNER_STATISTICS answer in the Results tab.
func TestSpannerStudioOptimizerOptions2369(t *testing.T) {
	needService(t, "spanner")
	project := uniqueProject(t)
	q := "?project=" + project
	inst := fmt.Sprintf("browser-opt-%d", time.Now().UnixNano()%1e8)
	body, _ := json.Marshal(map[string]string{"displayName": "Optimizer", "instance": inst, "edition": "Standard",
		"configType": "Regional", "regionalConfig": "regional-us-central1", "unit": "Nodes", "nodes": "1",
		"scaling": "Manual allocation"})
	if code, out := consoleDo(t, http.MethodPost, "/api/resources/spanner"+q, string(body)); code != http.StatusOK {
		t.Fatalf("Create instance through the console API = %d: %s", code, out)
	}
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{inst}, "Action": "dropinstance"})
		consoleDo(t, http.MethodPost, "/api/actions/spanner"+q, string(b))
	})
	mk, _ := json.Marshal(map[string]any{"Path": []string{inst}, "Action": "createdatabase", "Values": map[string]string{"database": "optdb",
		"ddl": "CREATE TABLE Singers (SingerId INT64 NOT NULL, FirstName STRING(1024)) PRIMARY KEY (SingerId);"}})
	if code, out := consoleDo(t, http.MethodPost, "/api/actions/spanner"+q, string(mk)); code != http.StatusOK {
		t.Fatalf("Create database through the console API = %d: %s", code, out)
	}
	studio := func(sql string) string {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"instance": inst, "database": "optdb", "write": true, "sql": sql})
		code, out := consoleDo(t, http.MethodPost, "/api/studio/spanner"+q+"&call=run", string(b))
		if code != http.StatusOK {
			t.Fatalf("%s through Spanner Studio = %d: %s", sql, code, out)
		}
		return out
	}
	studio("INSERT INTO Singers (SingerId, FirstName) VALUES (1, 'Marc'), (2, 'Catalina')")
	studio("ALTER DATABASE optdb SET OPTIONS (optimizer_version = 6)")
	studio("ANALYZE")

	p := open(t)
	p.navigate("/spanner/" + inst + "/optdb" + q)
	p.waitFor(`document.querySelector("#view .side-nav #tab-studio") !== null`)
	p.run(chromedp.Click(chromedp.CSS(`#tab-studio`)))
	p.waitFor(`document.querySelector("#spanner-explorer").textContent.includes("Singers")`)
	p.eval(`(() => { try { sessionStorage.clear(); } catch {} return true })()`, nil)
	run := func(sql string) {
		p.eval(fmt.Sprintf(`(() => { const e = document.querySelector("#spanner-editor"); e.value = %q;
			e.dispatchEvent(new Event("input", { bubbles: true })); return true; })()`, sql), nil)
		p.run(chromedp.Click(chromedp.CSS(`#spanner-tab-results`)))
		p.run(chromedp.Click(chromedp.CSS(`#spanner-run`)))
	}
	version := func(want string) {
		t.Helper()
		p.waitFor(`(document.querySelector("#spanner-results") || {}).textContent?.includes("Catalina")`)
		p.run(chromedp.Click(chromedp.CSS(`#spanner-tab-explanation`)))
		p.waitFor(fmt.Sprintf(`(document.querySelector("#spanner-optimizer-version") || {}).textContent === "Query optimizer version: %s"`, want))
	}
	// the database option
	run("SELECT FirstName FROM Singers WHERE SingerId = 2")
	version("6")
	// a hint over it
	run("@{OPTIMIZER_VERSION=5} SELECT FirstName FROM Singers WHERE SingerId = 2")
	version("5")
	// the supported versions, and ANALYZE's package
	run("SELECT VERSION, RELEASE_DATE, IS_DEFAULT FROM SPANNER_SYS.SUPPORTED_OPTIMIZER_VERSIONS ORDER BY VERSION")
	p.waitFor(`(document.querySelector("#spanner-results") || {}).textContent?.includes("2026-07-21")`)
	var text string
	p.eval(`document.querySelector("#spanner-results").textContent`, &text)
	if !strings.Contains(text, "2019-06-18") || !strings.Contains(text, "2024-10-28") || strings.Contains(text, "2023-09-19") {
		t.Errorf("SUPPORTED_OPTIMIZER_VERSIONS in Results: %q", text)
	}
	run("SELECT PACKAGE_NAME, ALLOW_GC FROM INFORMATION_SCHEMA.SPANNER_STATISTICS")
	p.waitFor(`(document.querySelector("#spanner-results") || {}).textContent?.includes("auto_")`)
}
