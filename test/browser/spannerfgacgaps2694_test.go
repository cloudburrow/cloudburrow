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

// TestSpannerStudioFGACGaps2694 (#2694), in the emulators shard: fine-
// grained access control's gaps after #2343 reached from Spanner Studio's
// Current role (Change database role dialog): as a role holding SELECT on
// two columns of Employees, INFORMATION_SCHEMA.TABLES lists Employees and
// not Secret (Google's row filtering), a graph query returns the property
// the role may read, and one of Salary is refused naming the role; back on
// the database-level IAM permissions every table is listed again.
func TestSpannerStudioFGACGaps2694(t *testing.T) {
	needService(t, "spanner")
	project := uniqueProject(t)
	q := "?project=" + project
	inst := fmt.Sprintf("browser-fgac2694-%d", time.Now().UnixNano()%1e8)
	body, _ := json.Marshal(map[string]string{"displayName": "FGAC 2694", "instance": inst, "edition": "Enterprise",
		"configType": "Regional", "regionalConfig": "regional-us-central1", "unit": "Nodes", "nodes": "1",
		"scaling": "Manual allocation"})
	if code, out := consoleDo(t, http.MethodPost, "/api/resources/spanner"+q, string(body)); code != http.StatusOK {
		t.Fatalf("Create instance through the console API = %d: %s", code, out)
	}
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{inst}, "Action": "dropinstance"})
		consoleDo(t, http.MethodPost, "/api/actions/spanner"+q, string(b))
	})
	mk, _ := json.Marshal(map[string]any{"Path": []string{inst}, "Action": "createdatabase", "Values": map[string]string{"database": "gapsdb",
		"ddl": "CREATE TABLE Employees (Id INT64 NOT NULL, Name STRING(MAX), Salary INT64) PRIMARY KEY (Id);" +
			"CREATE TABLE Secret (Id INT64 NOT NULL) PRIMARY KEY (Id);" +
			"CREATE PROPERTY GRAPH Org NODE TABLES (Employees KEY (Id) LABEL Person PROPERTIES (Id, Name, Salary));"}})
	if code, out := consoleDo(t, http.MethodPost, "/api/actions/spanner"+q, string(mk)); code != http.StatusOK {
		t.Fatalf("Create database through the console API = %d: %s", code, out)
	}
	studio := func(sql string) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"instance": inst, "database": "gapsdb", "write": true, "sql": sql})
		if code, out := consoleDo(t, http.MethodPost, "/api/studio/spanner"+q+"&call=run", string(b)); code != http.StatusOK {
			t.Fatalf("%s through Spanner Studio = %d: %s", sql, code, out)
		}
	}
	studio("CREATE ROLE hr_rep; GRANT SELECT(Id, Name) ON TABLE Employees TO ROLE hr_rep")
	studio("INSERT INTO Employees (Id, Name, Salary) VALUES (1, 'Ada', 9000)")

	p := open(t)
	p.navigate("/spanner/" + inst + "/gapsdb" + q)
	p.waitFor(`document.querySelector("#view .side-nav #tab-studio") !== null`)
	p.run(chromedp.Click(chromedp.CSS(`#tab-studio`)))
	p.waitFor(`document.querySelector("#spanner-explorer").textContent.includes("hr_rep")`)
	p.eval(`(() => { try { sessionStorage.clear(); } catch {} return true })()`, nil)
	p.waitFor(`document.querySelector("#spanner-current-role").textContent === "Database-level IAM permissions"`)
	run := func(sql string) {
		p.eval(fmt.Sprintf(`(() => { const e = document.querySelector("#spanner-editor"); e.value = %q;
			e.dispatchEvent(new Event("input", { bubbles: true })); document.querySelector("#spanner-results").textContent = ""; return true; })()`, sql), nil)
		p.run(chromedp.Click(chromedp.CSS(`#spanner-tab-results`)))
		p.run(chromedp.Click(chromedp.CSS(`#spanner-run`)))
	}
	results := `((document.querySelector("#spanner-results") || {}).textContent || "")`
	tables := "SELECT TABLE_NAME FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA = '' ORDER BY TABLE_NAME"
	run(tables)
	p.waitFor(results + `.includes("Secret")`)

	setRole := func(value string) {
		t.Helper()
		p.run(chromedp.Click(chromedp.CSS(`#spanner-change-role`)))
		p.waitFor(`document.querySelector("#spanner-role-select") !== null`)
		p.eval(fmt.Sprintf(`(() => { document.querySelector("#spanner-role-select").value = %q; return true; })()`, value), nil)
		p.run(chromedp.Click(chromedp.CSS(`#spanner-role-update`)))
	}
	setRole("hr_rep")
	p.waitFor(`document.querySelector("#spanner-current-role").textContent === "hr_rep"`)
	run(tables)
	p.waitFor(results + `.includes("Employees")`)
	var text string
	p.eval(results, &text)
	if strings.Contains(text, "Secret") {
		t.Errorf("as hr_rep, INFORMATION_SCHEMA.TABLES lists Secret: %q", text)
	}
	run("GRAPH Org MATCH (p:Person) RETURN p.Name")
	p.waitFor(results + `.includes("Ada")`)
	// the refusal is the run call's 400, which the page shows
	p.expected = append(p.expected, "/api/studio/spanner?project="+project+"&call=run")
	run("GRAPH Org MATCH (p:Person) RETURN p.Salary")
	p.waitFor(results + `.includes("hr_rep") && ` + results + `.includes("Employees")`)
	p.eval(results, &text)
	if strings.Contains(text, "9000") {
		t.Errorf("as hr_rep, a graph query read Salary: %q", text)
	}
	setRole("")
	p.waitFor(`document.querySelector("#spanner-current-role").textContent === "Database-level IAM permissions"`)
	run(tables)
	p.waitFor(results + `.includes("Secret")`)
}
