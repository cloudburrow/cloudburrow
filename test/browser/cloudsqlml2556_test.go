//go:build browser

package browser

import (
	"net/url"
	"testing"
)

// TestCloudSQLVertexAIIntegrationField2556 (#2556), in the sql shard:
// Create instance's Flags section has settings.enableGoogleMlIntegration's
// checkbox, labelled "Enable Vertex AI integrations" and unchecked by
// default, and ticking it keeps it checked. The Cloud SQL console's own
// label is UNVERIFIED: integrate-cloud-sql-with-vertex-ai (PostgreSQL,
// MySQL and SQL Server), create-instance and edit-instance give only
// gcloud's --enable-google-ml-integration and the API's
// enableGoogleMlIntegration (re-read 2026-12-12), and their console steps
// only enable APIs.
func TestCloudSQLVertexAIIntegrationField2556(t *testing.T) {
	needService(t, "cloudsql-instances")
	project := servedProject(t)
	p := open(t)
	p.navigate("/cloudsql-instances/create?project=" + url.QueryEscape(project))
	p.waitFor(`document.querySelector("#f-enableGoogleMlIntegration") !== null`)
	var f struct {
		Label   string
		Type    string
		Checked bool
	}
	p.eval(`(() => { const i = document.querySelector("#f-enableGoogleMlIntegration");
		const l = document.querySelector('label[for="f-enableGoogleMlIntegration"]') || i.closest("label");
		return { Label: l ? l.textContent.trim() : "", Type: i.type, Checked: i.checked }; })()`, &f)
	if f.Type != "checkbox" || f.Checked {
		t.Errorf("settings.enableGoogleMlIntegration's field: type %q, checked %v; want an unchecked checkbox", f.Type, f.Checked)
	}
	if f.Label != "Enable Vertex AI integrations" {
		t.Errorf("its label = %q, want %q", f.Label, "Enable Vertex AI integrations")
	}
	p.eval(`document.querySelector("#f-enableGoogleMlIntegration").click()`, nil)
	var on bool
	p.eval(`document.querySelector("#f-enableGoogleMlIntegration").checked`, &on)
	if !on {
		t.Error("ticking the checkbox left it unchecked")
	}
}
