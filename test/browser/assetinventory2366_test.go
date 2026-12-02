//go:build browser

package browser

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// TestAssetInventoryRound2ThroughThePage (#2366), in the storage shard:
// Asset Inventory's Assets, Feeds, Export and Query tabs. Assets lists the
// project's assets (ListAssets) and opens one's JSON; Feeds creates a feed
// on a Pub/Sub topic, edits its asset types and deletes it, confirmed;
// Export writes the project's assets to a Cloud Storage object and follows
// the operation to its end; Query shows the API's refusal of a statement
// that is not a SELECT; and each tab meets WCAG as the other screens do.
func TestAssetInventoryRound2ThroughThePage(t *testing.T) {
	needService(t, "iam")
	needService(t, "pubsub")
	needService(t, "storage")
	project := uniqueProject(t)
	q := "?project=" + project
	bucket := project + "-inv"
	topic := "projects/" + project + "/topics/inv-feed"
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/storage"+q, `{"name":"`+bucket+`"}`); code != http.StatusOK {
		t.Fatalf("create a bucket = %d: %s", code, body)
	}
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/pubsub"+q, `{"name":"inv-feed"}`); code != http.StatusOK {
		t.Fatalf("create a topic = %d: %s", code, body)
	}
	t.Cleanup(func() {
		consoleDo(t, http.MethodDelete, "/api/objects/storage?"+url.Values{"project": {project}, "name": {bucket, "assets.json"}}.Encode(), "")
		consoleDo(t, http.MethodDelete, "/api/resources/storage"+q+"&name="+bucket, "")
		consoleDo(t, http.MethodDelete, "/api/resources/pubsub"+q+"&name="+url.QueryEscape(topic), "")
	})

	p := open(t)
	p.navigate("/iam-admin/asset-inventory?tab=assets&project=" + project)
	p.waitFor(`document.querySelector("#asset-list-table") !== null`)
	var tabs []string
	p.eval(`[...document.querySelectorAll("#view [role=tab]")].map((t) => t.textContent.trim())`, &tabs)
	if strings.Join(tabs, "|") != "Overview|Resource|IAM Policy|Assets|Feeds|Export|Query|Effective policies|Move analysis" {
		t.Errorf("tabs = %v", tabs)
	}
	var rows string
	p.eval(`document.querySelector("#asset-list-table").textContent`, &rows)
	if !strings.Contains(rows, "//storage.googleapis.com/"+bucket) || !strings.Contains(rows, "storage.googleapis.com/Bucket") {
		t.Errorf("Assets = %q", rows)
	}
	p.clickText("#asset-list-table button", "//storage.googleapis.com/"+bucket)
	p.waitFor(`document.querySelector("#asset-list-detail-card") !== null`)
	var detail string
	p.eval(`document.querySelector("#asset-list-detail-card").textContent`, &detail)
	if !strings.Contains(detail, `"assetType": "storage.googleapis.com/Bucket"`) {
		t.Errorf("the asset's JSON = %q", detail)
	}
	for _, u := range p.unnamedControls() {
		t.Errorf("Assets tab: an unnamed %s", u)
	}
	for _, f := range p.contrastFailures() {
		t.Errorf("Assets tab: %s", f)
	}

	// Feeds: create, edit, delete.
	p.clickText("#view [role=tab]", "Feeds")
	p.waitFor(`document.querySelector("#asset-feeds-empty") !== null || document.querySelector("#asset-feeds-table") !== null`)
	p.clickText("#asset-feeds button", "Create feed")
	p.waitFor(`document.querySelector("#asset-feed-form") !== null`)
	p.eval(`(() => {
		document.querySelector("#feed-id").value = "inv-feed";
		document.querySelector("#feed-types").value = "storage.googleapis.com/Bucket";
		document.querySelector("#feed-topic").value = "`+topic+`";
		document.querySelector("#feed-content").value = "RESOURCE";
		return true; })()`, nil)
	for _, u := range p.unnamedControls() {
		t.Errorf("Create feed: an unnamed %s", u)
	}
	p.clickText("#asset-feed-form button", "Create")
	p.waitFor(`document.querySelector("#asset-feeds-table tr[data-name$='/feeds/inv-feed']") !== null`)
	p.clickText("#asset-feeds-table button", "Edit")
	p.waitFor(`document.querySelector("#asset-feed-form") !== null && document.querySelector("#feed-id").disabled`)
	p.eval(`(() => { document.querySelector("#feed-types").value = "storage.googleapis.com/Bucket, pubsub.googleapis.com/Topic"; return true; })()`, nil)
	p.clickText("#asset-feed-form button", "Save")
	p.waitFor(`(document.querySelector("#asset-feeds-table tr[data-name$='/feeds/inv-feed']") || {}).textContent?.includes("pubsub.googleapis.com/Topic")`)
	for _, f := range p.contrastFailures() {
		t.Errorf("Feeds tab: %s", f)
	}
	p.clickText("#asset-feeds-table button", "Delete")
	p.waitFor(`document.querySelector("#confirm-input") !== null`)
	p.eval(`(() => { document.querySelector("#confirm-input").value = "inv-feed"; return true; })()`, nil)
	p.clickText("form[data-confirm] button", "Delete")
	p.waitFor(`document.querySelector("#asset-feeds-empty") !== null`)

	// Export to Cloud Storage.
	p.clickText("#view [role=tab]", "Export")
	p.eval(`(() => { document.querySelector("#asset-export-uri").value = "gs://`+bucket+`/assets.json"; return true; })()`, nil)
	for _, u := range p.unnamedControls() {
		t.Errorf("Export tab: an unnamed %s", u)
	}
	p.clickText("#asset-export-form button", "Export")
	p.waitFor(`document.querySelector("#asset-export-result") !== null`)
	var result string
	p.eval(`document.querySelector("#asset-export-result").textContent`, &result)
	if !strings.Contains(result, "Export done") || !strings.Contains(result, "gs://"+bucket+"/assets.json") {
		t.Errorf("the export = %q", result)
	}

	// Query: a statement that is not a SELECT is the API's refusal.
	p.clickText("#view [role=tab]", "Query")
	p.eval(`(() => { document.querySelector("#asset-sql").value = "DELETE FROM STANDARD_METADATA WHERE true"; return true; })()`, nil)
	for _, u := range p.unnamedControls() {
		t.Errorf("Query tab: an unnamed %s", u)
	}
	p.clickText("#asset-sql-form button", "Run")
	p.waitFor(`!document.querySelector("#asset-query-tab .form-error").hidden`)
	var msg string
	p.eval(`document.querySelector("#asset-query-tab .form-error").textContent`, &msg)
	if !strings.Contains(msg, "must be a SELECT") {
		t.Errorf("the refusal = %q", msg)
	}
	p.forgive()
	for _, f := range p.contrastFailures() {
		t.Errorf("Query tab: %s", f)
	}

	// Effective policies of the project, and a move into its own parent,
	// which is blocked.
	p.clickText("#view [role=tab]", "Effective policies")
	p.eval(`(() => { document.querySelector("#asset-effective-names").value = "//cloudresourcemanager.googleapis.com/projects/`+project+`"; return true; })()`, nil)
	p.clickText("#asset-effective-form button", "Get policies")
	p.waitFor(`document.querySelector("#asset-effective-table") !== null || document.querySelector("#asset-effective-empty") !== null`)
	for _, u := range p.unnamedControls() {
		t.Errorf("Effective policies tab: an unnamed %s", u)
	}
	p.clickText("#view [role=tab]", "Move analysis")
	p.eval(`(() => { document.querySelector("#asset-move-destination").value = "organizations/100000000001"; return true; })()`, nil)
	p.clickText("#asset-move-form button", "Analyze move")
	p.waitFor(`document.querySelector("#asset-move-table") !== null || document.querySelector("#asset-move-empty") !== null || !document.querySelector("#asset-move .form-error").hidden`)
	var move string
	p.eval(`(document.querySelector("#asset-move-table") || document.querySelector("#asset-move-empty") || document.querySelector("#asset-move .form-error")).textContent`, &move)
	if !strings.Contains(move, "Blocker") && !strings.Contains(move, "Nothing blocks") {
		t.Errorf("the move analysis = %q", move)
	}
	for _, f := range p.contrastFailures() {
		t.Errorf("Move analysis tab: %s", f)
	}

	// Policy Analyzer's organization policy analysis.
	p.navigate("/iam-admin/analyzer?project=" + project)
	p.clickText("#view [role=tab]", "Organization policies")
	p.eval(`(() => { document.querySelector("#orgpol-constraint").value = "constraints/iam.disableServiceAccountKeyCreation";
		document.querySelector("#orgpol-kind").value = "analyzeOrgPolicyGovernedContainers"; return true; })()`, nil)
	for _, u := range p.unnamedControls() {
		t.Errorf("Organization policies tab: an unnamed %s", u)
	}
	p.clickText("#orgpol-form button", "Analyze")
	p.waitFor(`document.querySelector("#orgpol-table") !== null`)
	var containers string
	p.eval(`document.querySelector("#orgpol-table").textContent`, &containers)
	if !strings.Contains(containers, "//cloudresourcemanager.googleapis.com/projects/") {
		t.Errorf("governed containers = %q", containers)
	}
	p.eval(`(() => { document.querySelector("#orgpol-constraint").value = "constraints/no.such"; return true; })()`, nil)
	p.clickText("#orgpol-form button", "Analyze")
	p.waitFor(`!document.querySelector("#analyzer-orgpolicies .form-error").hidden`)
	p.forgive()

	// Policy Analyzer's saved query, edited: GetSavedQuery and
	// UpdateSavedQuery.
	if code, body := consoleDo(t, http.MethodPost, "/api/studio/iam?call=saved-create&project="+project,
		`{"scope":"projects/`+project+`","id":"inv-saved","description":"before","permissions":["storage.buckets.get"]}`); code != http.StatusOK {
		t.Fatalf("create a saved query = %d: %s", code, body)
	}
	t.Cleanup(func() {
		consoleDo(t, http.MethodPost, "/api/studio/iam?call=saved-delete&project="+project, `{"name":"projects/`+project+`/savedQueries/inv-saved"}`)
	})
	p.navigate("/iam-admin/analyzer?project=" + project)
	p.clickText("#view [role=tab]", "Saved queries")
	p.waitFor(`document.querySelector("#saved-queries-table tr[data-name$='/savedQueries/inv-saved']") !== null`)
	p.clickText("#saved-queries-table button", "Edit")
	p.waitFor(`document.querySelector("#saved-edit-form") !== null`)
	var query string
	p.eval(`document.querySelector("#saved-edit-query").textContent`, &query)
	if !strings.Contains(query, "storage.buckets.get") {
		t.Errorf("the saved query = %q", query)
	}
	for _, u := range p.unnamedControls() {
		t.Errorf("Edit saved query: an unnamed %s", u)
	}
	p.eval(`(() => { document.querySelector("#saved-edit-description").value = "after"; document.querySelector("#saved-edit-labels").value = "team=inv"; return true; })()`, nil)
	p.clickText("#saved-edit-form button", "Save")
	p.waitFor(`(document.querySelector("#saved-queries-table tr[data-name$='/savedQueries/inv-saved']") || {}).textContent?.includes("after")`)
}
