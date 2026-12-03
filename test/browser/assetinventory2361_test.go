//go:build browser

package browser

import (
	"context"
	"strings"
	"testing"

	admin "cloud.google.com/go/iam/admin/apiv1"
	"cloud.google.com/go/iam/admin/apiv1/adminpb"
	"cloud.google.com/go/iam/apiv1/iampb"
	resourcemanager "cloud.google.com/go/resourcemanager/apiv3"
)

// TestAssetInventoryThroughThePage (#2361), in the storage shard: IAM &
// Admin's Asset Inventory is Google's three tabs, Overview, Resource and
// IAM Policy, over Cloud Asset Inventory. The Overview counts the
// project's resources by type; Resource searches with Google's query
// syntax, filters by resource type and opens a resource's details with
// its change history; IAM Policy finds a binding by its principal; a
// malformed query is the API's own refusal, shown on the page; and each
// state meets WCAG as the other screens do.
func TestAssetInventoryThroughThePage(t *testing.T) {
	needService(t, "iam")
	ctx := context.Background()
	project := uniqueProject(t)
	iamc, err := admin.NewIamClient(ctx, rmClientOptions(t)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = iamc.Close() })
	sa, err := iamc.CreateServiceAccount(ctx, &adminpb.CreateServiceAccountRequest{Name: "projects/" + project, AccountId: "inventory-bot",
		ServiceAccount: &adminpb.ServiceAccount{DisplayName: "Inventory bot"}})
	if err != nil {
		t.Fatalf("CreateServiceAccount: %v", err)
	}
	projects, err := resourcemanager.NewProjectsClient(ctx, rmClientOptions(t)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = projects.Close() })
	pol, err := projects.GetIamPolicy(ctx, &iampb.GetIamPolicyRequest{Resource: "projects/" + project})
	if err != nil {
		t.Fatalf("GetIamPolicy: %v", err)
	}
	pol.Bindings = append(pol.Bindings, &iampb.Binding{Role: "roles/browser", Members: []string{"user:erin@cloudburrow.local"}})
	if _, err := projects.SetIamPolicy(ctx, &iampb.SetIamPolicyRequest{Resource: "projects/" + project, Policy: pol}); err != nil {
		t.Fatalf("SetIamPolicy: %v", err)
	}

	p := open(t)
	p.navigate("/iam-admin/asset-inventory?project=" + project)
	p.waitFor(`document.querySelector("#asset-overview-types") !== null`)
	var tabs []string
	p.eval(`[...document.querySelectorAll("#view [role=tab]")].map((t) => t.textContent.trim())`, &tabs)
	if strings.Join(tabs, "|") != "Overview|Resource|IAM Policy|Assets|Feeds|Export|Query|Effective policies|Move analysis" {
		t.Errorf("tabs = %v; want Google's Overview, Resource and IAM Policy, and Assets, Feeds, Export and Query (#2366)", tabs)
	}
	var overview string
	p.eval(`document.querySelector("#asset-overview-types").textContent`, &overview)
	for _, want := range []string{"cloudresourcemanager.googleapis.com/Project", "iam.googleapis.com/ServiceAccount"} {
		if !strings.Contains(overview, want) {
			t.Errorf("Overview lacks %s: %q", want, overview)
		}
	}
	for _, u := range p.unnamedControls() {
		t.Errorf("Asset Inventory: an unnamed %s", u)
	}
	for _, f := range p.contrastFailures() {
		t.Errorf("Asset Inventory: %s", f)
	}

	// Resource: a search, the type filter, a resource's details.
	p.clickText("#view [role=tab]", "Resource")
	p.waitFor(`document.querySelector("#asset-table") !== null`)
	p.eval(`(() => { const q = document.querySelector("#asset-query"); q.value = "name:inventory*";
		document.querySelector("#asset-type-filter").value = "iam.googleapis.com/ServiceAccount"; return true; })()`, nil)
	p.clickText("#asset-search-form button", "Search")
	p.waitFor(`document.querySelector("#asset-table") !== null && document.querySelectorAll("#asset-table tbody tr").length === 1`)
	var row string
	p.eval(`document.querySelector("#asset-table tbody tr").textContent`, &row)
	if !strings.Contains(row, "Inventory bot") || !strings.Contains(row, "ServiceAccount") {
		t.Errorf("the search's row = %q", row)
	}
	p.eval(`(() => { const s = document.querySelector("#asset-type-filter"); s.value = "cloudresourcemanager.googleapis.com/Project";
		s.dispatchEvent(new Event("change", { bubbles: true })); return true; })()`, nil)
	p.waitFor(`document.querySelector("#asset-empty") !== null`)
	p.eval(`(() => { const s = document.querySelector("#asset-type-filter"); s.value = "iam.googleapis.com/ServiceAccount";
		document.querySelector("#asset-query").value = "Inventory"; return true; })()`, nil)
	p.clickText("#asset-search-form button", "Search")
	p.waitFor(`document.querySelectorAll("#asset-table tbody tr").length === 1`)
	p.clickText("#asset-table button", "Inventory bot")
	p.waitFor(`document.querySelector("#asset-detail-fields") !== null && (document.querySelector("#asset-history") !== null || document.querySelector("#asset-history-empty") !== null)`)
	var detail string
	p.eval(`document.querySelector("#asset-detail-card").textContent`, &detail)
	if !strings.Contains(detail, "//iam.googleapis.com/projects/"+project+"/serviceAccounts/"+sa.GetEmail()) || !strings.Contains(detail, "Change history") {
		t.Errorf("details = %q", detail)
	}
	for _, u := range p.unnamedControls() {
		t.Errorf("Resource tab: an unnamed %s", u)
	}
	for _, f := range p.contrastFailures() {
		t.Errorf("Resource tab: %s", f)
	}

	// A query mixing AND and OR in one group is the API's refusal.
	p.eval(`(() => { document.querySelector("#asset-query").value = "name:a AND name:b OR name:c"; return true; })()`, nil)
	p.clickText("#asset-search-form button", "Search")
	p.waitFor(`!document.querySelector("#asset-resource .form-error").hidden`)
	p.forgive()

	// IAM Policy: a principal's binding.
	p.clickText("#view [role=tab]", "IAM Policy")
	p.waitFor(`document.querySelector("#asset-iam-table") !== null || document.querySelector("#asset-iam-empty") !== null`)
	p.eval(`(() => { document.querySelector("#asset-iam-query").value = "policy:erin"; return true; })()`, nil)
	p.clickText("#asset-iam-form button", "Search")
	p.waitFor(`document.querySelector("#asset-iam-table") !== null && document.querySelectorAll("#asset-iam-table tbody tr").length === 1`)
	var binding string
	p.eval(`document.querySelector("#asset-iam-table tbody tr").textContent`, &binding)
	if !strings.Contains(binding, "roles/browser") || !strings.Contains(binding, "user:erin@cloudburrow.local") {
		t.Errorf("the IAM Policy row = %q", binding)
	}
	for _, f := range p.contrastFailures() {
		t.Errorf("IAM Policy tab: %s", f)
	}
}
