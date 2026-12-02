//go:build browser

package browser

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestDataMigrationSQLServerThroughThePage (#2257), in the sql shard:
//   - Create connection profile's SQL Server (source) takes the backups'
//     Cloud Storage bucket and folder prefix; the profile is listed with
//     its gs:// location and its page shows them; Edit moves the prefix;
//   - Cloud SQL for SQL Server (destination) naming no instance is refused
//     on the form;
//   - Create migration job's Source database engine SQL Server offers the
//     source and shows Google's SQL Server fields (Databases to migrate,
//     Use differential backups, Promote databases when ready, Encrypted
//     databases) in place of the connectivity method;
//   - each screen passes the accessibility audit.
//
// The migration itself needs a Cloud SQL for SQL Server instance, which
// starts SQL Server: its run through the pages is the console unit test's
// (TestConsoleDataMigrationSQLServer) and the opt-in compat test's.
func TestDataMigrationSQLServerThroughThePage(t *testing.T) {
	needService(t, "datamigration")
	project := uniqueProject(t)
	n := time.Now().UnixNano() % 1e6
	srcID, dstID := fmt.Sprintf("br-ss-%d", n), fmt.Sprintf("br-ssdst-%d", n)
	parent := "projects/" + project + "/locations/us-central1"
	src := parent + "/connectionProfiles/" + srcID
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{src}, "Action": "delete", "Values": map[string]string{}})
		consoleDo(t, http.MethodPost, "/api/actions/datamigration-profiles?project="+url.QueryEscape(project), string(b))
	})
	profiles := "/dbmigrate/connection-profiles/create?project=" + url.QueryEscape(project)
	choose := func(kind, field string) string {
		return fmt.Sprintf(`(() => { const k = document.querySelector("#f-kind"); if (!k) return false;
			if (k.value !== %q) { k.value = %q; k.dispatchEvent(new Event("change", { bubbles: true })); }
			const f = document.querySelector("#f-%s"); return !!f && f.getClientRects().length > 0; })()`, kind, kind, field)
	}
	t.Run("WCAG form", func(t *testing.T) {
		auditScreens(t, []a11yPage{{"Create connection profile, SQL Server (source)", profiles,
			settled + ` && document.querySelector("#f-kind") !== null`, choose("sqlserver", "gcsBucket")}})
	})
	p := open(t)
	p.navigate(profiles)
	p.waitFor(choose("sqlserver", "gcsBucket"))
	p.submitForm(map[string]string{"profileId": srcID, "gcsBucket": "dms-backups-" + srcID, "gcsPrefix": "prod"}, "profileId")
	p.waitForWithin(listedRow("/dbmigrate/connection-profiles", srcID), time.Minute)
	p.waitFor(fmt.Sprintf(`[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes(%q) && r.textContent.includes("gs://dms-backups-%s/prod/"))`, srcID, srcID))
	page := "/dbmigrate/connection-profiles/" + url.PathEscape(src) + "?project=" + url.QueryEscape(project)
	p.navigate(page)
	p.waitFor(`document.querySelector("#view").textContent.includes("Cloud Storage bucket") && document.querySelector("#view").textContent.includes("prod/")`)
	p.clickText(p.findAction("Edit"), "Edit")
	p.submitForm(map[string]string{"gcsPrefix": "nightly/"}, "gcsPrefix")
	for deadline := time.Now().Add(time.Minute); ; {
		q := url.Values{"project": {project}, "name": {src}}
		_, body := consoleDo(t, http.MethodGet, "/api/detail/datamigration-profiles?"+q.Encode(), "")
		if strings.Contains(body, "nightly/") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the source after Edit: %s", body)
		}
		time.Sleep(time.Second)
	}

	// A destination naming no instance is refused on the form: its 400 is
	// the one error the page is expected to log.
	p.mu.Lock()
	p.expected = append(p.expected, "/api/resources/datamigration-profiles?project=")
	p.mu.Unlock()
	p.navigate(profiles)
	p.waitFor(choose("cloudsql-sqlserver", "ssInstance"))
	p.submitForm(map[string]string{"profileId": dstID, "ssInstance": "missing-" + dstID, "ssPassword": "pw"}, "profileId")
	p.waitForWithin(`[...document.querySelectorAll("[role=alert], .toast, .error, .form-error")].some((e) => !e.hidden && e.textContent.includes("missing-`+dstID+`"))`, time.Minute)

	// Create migration job, Source database engine SQL Server.
	jobs := "/dbmigrate/migrations/create?project=" + url.QueryEscape(project)
	chooseSS := fmt.Sprintf(`(() => { const e = document.querySelector("#f-sourceEngine"); if (!e) return false;
		if (e.value !== "SQLSERVER") { e.value = "SQLSERVER"; e.dispatchEvent(new Event("change", { bubbles: true })); }
		const shown = (id) => { const f = document.querySelector("#f-" + id); return !!f && f.getClientRects().length > 0; };
		return shown("ssDatabases") && shown("ssDiff") && shown("ssPromoteWhenReady") && shown("ssEncrypted")
			&& [...document.querySelectorAll("#f-source option")].some((o) => o.value === %q)
			&& ![...document.querySelectorAll('input[type=radio][name="f-connectivity-choice"]')].some((r) => r.getClientRects().length > 0); })()`, src)
	t.Run("WCAG job form", func(t *testing.T) {
		auditScreens(t, []a11yPage{{"Create migration job, SQL Server", jobs, settled + ` && document.querySelector("#f-sourceEngine") !== null`, chooseSS}})
	})
	p.navigate(jobs)
	p.waitFor(chooseSS)
}
