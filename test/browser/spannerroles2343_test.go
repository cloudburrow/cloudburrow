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

// TestSpannerStudioDatabaseRole2343 (#2343), in the emulators shard:
// fine-grained access control's Current role in Spanner Studio, as Access
// a database with fine-grained access control describes it (read
// 2026-12-02: "click the Change database role (pencil) icon adjacent to
// the Current role field. In the Change database role dialog, select
// another role from the list of available roles. Click Update. The
// Current role field shows the new role."). Studio starts on the
// database-level IAM permissions and reads every column; as hr_rep, which
// holds SELECT on two columns, a query of those runs and one of Salary is
// refused naming the role; the dialog lists the system roles too, and
// going back to the IAM permissions reads Salary again.
func TestSpannerStudioDatabaseRole2343(t *testing.T) {
	needService(t, "spanner")
	project := uniqueProject(t)
	q := "?project=" + project
	inst := fmt.Sprintf("browser-fgac-%d", time.Now().UnixNano()%1e8)
	body, _ := json.Marshal(map[string]string{"displayName": "FGAC", "instance": inst, "edition": "Standard",
		"configType": "Regional", "regionalConfig": "regional-us-central1", "unit": "Nodes", "nodes": "1",
		"scaling": "Manual allocation"})
	if code, out := consoleDo(t, http.MethodPost, "/api/resources/spanner"+q, string(body)); code != http.StatusOK {
		t.Fatalf("Create instance through the console API = %d: %s", code, out)
	}
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{inst}, "Action": "dropinstance"})
		consoleDo(t, http.MethodPost, "/api/actions/spanner"+q, string(b))
	})
	mk, _ := json.Marshal(map[string]any{"Path": []string{inst}, "Action": "createdatabase", "Values": map[string]string{"database": "fgacdb",
		"ddl": "CREATE TABLE Employees (Id INT64 NOT NULL, Name STRING(MAX), Salary INT64) PRIMARY KEY (Id);"}})
	if code, out := consoleDo(t, http.MethodPost, "/api/actions/spanner"+q, string(mk)); code != http.StatusOK {
		t.Fatalf("Create database through the console API = %d: %s", code, out)
	}
	studio := func(sql string) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"instance": inst, "database": "fgacdb", "write": true, "sql": sql})
		if code, out := consoleDo(t, http.MethodPost, "/api/studio/spanner"+q+"&call=run", string(b)); code != http.StatusOK {
			t.Fatalf("%s through Spanner Studio = %d: %s", sql, code, out)
		}
	}
	studio("CREATE ROLE hr_rep; GRANT SELECT(Id, Name) ON TABLE Employees TO ROLE hr_rep")
	studio("INSERT INTO Employees (Id, Name, Salary) VALUES (1, 'Ada', 9000)")

	p := open(t)
	p.navigate("/spanner/" + inst + "/fgacdb" + q)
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
	run("SELECT Salary FROM Employees WHERE Id = 1")
	p.waitFor(results + `.includes("9000")`)

	setRole := func(value string) {
		t.Helper()
		p.run(chromedp.Click(chromedp.CSS(`#spanner-change-role`)))
		p.waitFor(`document.querySelector("#spanner-role-select") !== null`)
		var opts string
		p.eval(`[...document.querySelectorAll("#spanner-role-select option")].map((o) => o.value).join(",")`, &opts)
		for _, want := range []string{"hr_rep", "public", "spanner_info_reader", "spanner_sys_reader"} {
			if !strings.Contains(opts, want) {
				t.Errorf("Change database role lists %q, want %s", opts, want)
			}
		}
		p.eval(fmt.Sprintf(`(() => { document.querySelector("#spanner-role-select").value = %q; return true; })()`, value), nil)
		p.run(chromedp.Click(chromedp.CSS(`#spanner-role-update`)))
	}
	setRole("hr_rep")
	p.waitFor(`document.querySelector("#spanner-current-role").textContent === "hr_rep"`)
	run("SELECT Name FROM Employees WHERE Id = 1")
	p.waitFor(results + `.includes("Ada")`)
	// the refusal is the run call's 400, which the page shows
	p.expected = append(p.expected, "/api/studio/spanner?project="+project+"&call=run")
	run("SELECT Salary FROM Employees WHERE Id = 1")
	p.waitFor(results + `.includes("hr_rep") && ` + results + `.includes("Employees")`)
	var text string
	p.eval(results, &text)
	if strings.Contains(text, "9000") {
		t.Errorf("as hr_rep, Salary was read: %q", text)
	}
	setRole("")
	p.waitFor(`document.querySelector("#spanner-current-role").textContent === "Database-level IAM permissions"`)
	run("SELECT Salary FROM Employees WHERE Id = 1")
	p.waitFor(results + `.includes("9000")`)
}
