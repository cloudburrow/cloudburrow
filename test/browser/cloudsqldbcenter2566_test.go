//go:build browser

package browser

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLDatabaseCenterIntegration2566 (#2566), in the sql shard.
// Create instance's Flags section has databaseCenterIntegrationEnabled's
// checkbox, "Enable Database Center integration", checked by default, as
// Cloud SQL's integration is on when unspecified. On a POSTGRES_17
// instance the Overview's Configuration card says Database Center
// integration Enabled; Edit's checkbox is checked, and clearing it and
// saving patches databaseCenterIntegrationEnabled false, which the
// Overview then shows as Disabled. The Cloud SQL console's own label and
// placement are UNVERIFIED (re-read 2026-12-13): Google's pages give the API field
// and gcloud's hidden flags only.
func TestCloudSQLDatabaseCenterIntegration2566(t *testing.T) {
	needService(t, "cloudsql-instances")
	project := servedProject(t)
	p := open(t)
	const box = "#f-databaseCenterIntegrationEnabled"
	read := func() (f struct {
		Label   string
		Type    string
		Checked bool
		Beside  bool
		Grouped bool
	}) {
		p.eval(`(() => { const i = document.querySelector("`+box+`");
			const l = document.querySelector('label[for="f-databaseCenterIntegrationEnabled"]') || i.closest("label");
			const v = document.querySelector("#f-enableGoogleMlIntegration"); const g = (e) => e && e.closest("section, fieldset, details");
			return { Label: l ? l.textContent.trim() : "", Type: i.type, Checked: i.checked, Beside: !!v && g(v) === g(i), Grouped: !!g(i) }; })()`, &f)
		return f
	}

	p.navigate("/cloudsql-instances/create?project=" + url.QueryEscape(project))
	p.waitFor(`document.querySelector("` + box + `") !== null`)
	f := read()
	if f.Type != "checkbox" || !f.Checked {
		t.Errorf("Create instance's databaseCenterIntegrationEnabled: type %q, checked %v; want a checked checkbox", f.Type, f.Checked)
	}
	if f.Label != "Enable Database Center integration" {
		t.Errorf("its label = %q, want %q", f.Label, "Enable Database Center integration")
	}
	if !f.Beside || !f.Grouped {
		t.Error("it is not in Enable Vertex AI integrations' group (Flags)")
	}

	svc := sqlAdminSDK(t)
	name := fmt.Sprintf("browser-dbc-%d", time.Now().UnixNano()%1e6)
	createSQL(t, svc, project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "POSTGRES_17", RootPassword: "Root-pass1",
		Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}})
	waitSQLInstance(t, svc, project, name, "RUNNABLE", func(in *sqladmin.DatabaseInstance) bool { return in.State == "RUNNABLE" })

	overview := "/cloudsql-instances/" + name + "?project=" + url.QueryEscape(project) + "&tab=overview"
	property := `(() => { const dt = [...document.querySelectorAll("#view dt")].find((d) => d.textContent.trim() === "Database Center integration");
		const dd = dt && dt.nextElementSibling; return dd ? dd.textContent.trim() : ""; })()`
	waitValue := func(want string) {
		t.Helper()
		p.navigate(overview)
		p.waitFor(property + ` !== ""`)
		var got string
		p.eval(property, &got)
		if got != want {
			t.Errorf("Overview's Database Center integration = %q, want %q", got, want)
		}
	}
	waitValue("Enabled")

	p.clickText("#view .page-actions button, #view .page-actions a, #view #detail-edit", "Edit")
	p.waitFor(`document.querySelector("` + box + `") !== null`)
	if f := read(); !f.Checked || f.Label != "Enable Database Center integration" || !f.Beside {
		t.Errorf("Edit's checkbox: %+v; want checked, labelled Enable Database Center integration, beside Vertex AI's", f)
	}
	p.navigate(overview)
	p.waitFor(property + ` !== ""`)
	p.editAnywhere(map[string]string{"databaseCenterIntegrationEnabled": "false"})

	res, err := http.Get("http://" + endpoint(t, envSQLAdmin) + "/v1/projects/" + project + "/instances/" + name)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var in struct {
		Enabled *bool `json:"databaseCenterIntegrationEnabled"`
	}
	if err := json.NewDecoder(res.Body).Decode(&in); err != nil || in.Enabled == nil || *in.Enabled {
		t.Errorf("after Edit with the box cleared: databaseCenterIntegrationEnabled %v (%v); want false", in.Enabled, err)
	}
	waitValue("Disabled")
}
