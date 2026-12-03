//go:build browser

package browser

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"
)

// TestDataMigrationHeterogeneousThroughThePage (#2257 round 7), in the sql
// shard:
//   - Create connection profile's SQL Server (source, to PostgreSQL) takes
//     the source's host, port, username, password and database; the
//     profile is listed with host:port/database and its page shows them;
//   - a SQL Server conversion workspace's page offers Seed from the
//     source with that profile;
//   - Create migration job with Source database engine SQL Server and
//     Destination database engine PostgreSQL offers the committed
//     workspace and shows Google's heterogeneous fields (objects to
//     migrate, customer-managed full dump, the connection and timeout
//     settings) in place of the backup fields;
//   - each screen passes the accessibility audit.
//
// The migration itself reads a SQL Server: its run is the console unit
// test's (TestConsoleDataMigrationHeterogeneous) and the opt-in compat
// test's (TestDataMigrationSQLServerToPostgres).
func TestDataMigrationHeterogeneousThroughThePage(t *testing.T) {
	needService(t, "datamigration")
	project := uniqueProject(t)
	n := time.Now().UnixNano() % 1e6
	srcID, wsID := fmt.Sprintf("br-hs-%d", n), fmt.Sprintf("br-hscw-%d", n)
	parent := "projects/" + project + "/locations/us-central1"
	src, ws := parent+"/connectionProfiles/"+srcID, parent+"/conversionWorkspaces/"+wsID
	act := func(service, path, action string) {
		b, _ := json.Marshal(map[string]any{"Path": []string{path}, "Action": action, "Values": map[string]string{}})
		if code, body := consoleDo(t, http.MethodPost, "/api/actions/"+service+"?project="+url.QueryEscape(project), string(b)); code != http.StatusOK && action != "delete" {
			t.Fatalf("%s %s: %d %s", action, path, code, body)
		}
	}
	t.Cleanup(func() {
		act("datamigration-conversion", ws, "delete")
		act("datamigration-profiles", src, "delete")
	})
	profiles := "/dbmigrate/connection-profiles/create?project=" + url.QueryEscape(project)
	choose := `(() => { const k = document.querySelector("#f-kind"); if (!k) return false;
		if (k.value !== "sqlserver-host") { k.value = "sqlserver-host"; k.dispatchEvent(new Event("change", { bubbles: true })); }
		const shown = (id) => { const f = document.querySelector("#f-" + id); return !!f && f.getClientRects().length > 0; };
		return shown("msHost") && shown("msPort") && shown("msDatabase") && shown("ssUsername") && !shown("gcsBucket"); })()`
	t.Run("WCAG form", func(t *testing.T) {
		auditScreens(t, []a11yPage{{"Create connection profile, SQL Server (source, to PostgreSQL)", profiles,
			settled + ` && document.querySelector("#f-kind") !== null`, choose}})
	})
	p := open(t)
	p.navigate(profiles)
	p.waitFor(choose)
	p.submitForm(map[string]string{"profileId": srcID, "msHost": "10.0.0.9", "ssUsername": "sa", "ssPassword": "Str0ng!Passw0rd", "msDatabase": "shop"}, "profileId")
	p.waitForWithin(listedRow("/dbmigrate/connection-profiles", srcID), time.Minute)
	p.waitFor(fmt.Sprintf(`[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes(%q) && r.textContent.includes("10.0.0.9:1433/shop"))`, srcID))
	page := "/dbmigrate/connection-profiles/" + url.PathEscape(src) + "?project=" + url.QueryEscape(project)
	p.navigate(page)
	p.waitFor(`document.querySelector("#view").textContent.includes("Hostname or IP address") && document.querySelector("#view").textContent.includes("shop")`)

	// A SQL Server workspace, committed, offers Seed from the source.
	q := "?project=" + url.QueryEscape(project)
	body := fmt.Sprintf(`{"id":%q,"region":"us-central1","sourceEngine":"SQL Server","sourceVersion":"2022","destination":"Cloud SQL for PostgreSQL","destinationVersion":"16"}`, wsID)
	if code, resp := consoleDo(t, http.MethodPost, "/api/resources/datamigration-conversion"+q, body); code != http.StatusOK {
		t.Fatalf("create the workspace: %d %s", code, resp)
	}
	act("datamigration-conversion", ws, "commit")
	p.navigate("/dbmigrate/conversion-workspaces/" + url.PathEscape(ws) + q)
	p.findAction("Seed from the source")

	// Create migration job, SQL Server to PostgreSQL.
	jobs := "/dbmigrate/migrations/create" + q
	chooseHS := fmt.Sprintf(`(() => { const set = (id, v) => { const e = document.querySelector("#f-" + id); if (!e) return false;
			if (e.value !== v) { e.value = v; e.dispatchEvent(new Event("change", { bubbles: true })); } return true; };
		if (!set("sourceEngine", "SQLSERVER") || !set("destinationEngine", "POSTGRESQL")) return false;
		const shown = (id) => { const f = document.querySelector("#f-" + id); return !!f && f.getClientRects().length > 0; };
		return shown("conversionWorkspace") && shown("hsFilter") && shown("hsSkipFullDump") && shown("hsDestConns") && shown("hsTimeout")
			&& !shown("ssDatabases") && !shown("ssEncrypted")
			&& [...document.querySelectorAll("#f-conversionWorkspace option")].some((o) => o.value === %q)
			&& [...document.querySelectorAll("#f-source option")].some((o) => o.value === %q); })()`, ws, src)
	t.Run("WCAG job form", func(t *testing.T) {
		auditScreens(t, []a11yPage{{"Create migration job, SQL Server to PostgreSQL", jobs, settled + ` && document.querySelector("#f-sourceEngine") !== null`, chooseHS}})
	})
	p.navigate(jobs)
	p.waitFor(chooseHS)
}
