//go:build browser

package browser

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// TestGKEServedFeatureManagerThroughTheBrowser2357 (#2357 round 5):
// Kubernetes Engine's Feature Manager lists Service Directory, Disabled;
// Enable from its row's menu enables the fleet's feature, its page shows
// the fleet's members and Details, and Disable takes it away.
func TestGKEServedFeatureManagerThroughTheBrowser2357(t *testing.T) {
	needService(t, "gkefeatures")
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	p := open(t)
	p.navigate("/kubernetes/features" + q)
	p.waitFor(`[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes("Service Directory") && r.textContent.includes("Disabled"))`)
	vmRowMenu(p, "Service Directory", "Enable", nil, "")
	p.waitFor(`[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes("Service Directory") && r.textContent.includes("Enabled"))`)
	code, body := consoleDo(t, http.MethodGet, "/api/resources/gkefeatures"+q, "")
	if code != http.StatusOK || !strings.Contains(body, `"Status":"Enabled"`) {
		t.Fatalf("the feature after Enable = %d: %s", code, body)
	}
	p.navigate("/kubernetes/features/servicedirectory" + q)
	p.waitFor(`document.querySelector("#view h1") !== null && document.querySelector("#view").textContent.includes("Fleet members")`)
	code, body = consoleDo(t, http.MethodGet, "/api/detail/gkefeatures"+q+"&name=servicedirectory", "")
	if code != http.StatusOK || !strings.Contains(body, "projects/"+project+"/locations/global/features/servicedirectory") {
		t.Errorf("the feature's page = %d: %s", code, body)
	}
	auditScreens(t, []a11yPage{
		{"Feature Manager", "/kubernetes/features" + q, rowReady("Service Directory"), ""},
		{"Service Directory feature", "/kubernetes/features/servicedirectory" + q, `document.querySelector("#view h1") !== null`, ""},
	})
	p = open(t)
	p.navigate("/kubernetes/features" + q)
	vmRowMenu(p, "Service Directory", "Disable", nil, byButton)
	p.waitFor(`[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes("Service Directory") && r.textContent.includes("Disabled"))`)
}
