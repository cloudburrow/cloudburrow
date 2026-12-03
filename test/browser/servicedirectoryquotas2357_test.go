//go:build browser

package browser

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// TestServiceDirectoryQuotasThroughTheBrowser2357 (#2357 round 4), in the
// vpcvms browser shard: the Service Directory API's Quotas & System Limits
// tab lists its five quotas as Unlimited (Google's quotas page gives no
// value); Edit quota on Namespaces per project per region, for us-east1,
// grants 1, which the row shows beside the default; then Service
// Directory's Create namespace makes one namespace there and the second is
// refused with the quota's message in the dialog.
func TestServiceDirectoryQuotasThroughTheBrowser2357(t *testing.T) {
	needService(t, "netservices-sd-services")
	needService(t, "serviceusage")
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	p := open(t)
	p.navigate("/apis/api/servicedirectory.googleapis.com/quotas" + q)
	row := `[...document.querySelectorAll("#api-quotas-table tbody tr")].find((r) => r.textContent.includes("Namespaces per project per region"))`
	p.waitFor(row + ` !== undefined`)
	var text string
	p.eval(`document.querySelector("#api-quotas-table").textContent`, &text)
	for _, want := range []string{"Namespaces per project per region", "Services per namespace", "Endpoints per service",
		"Registration requests per minute per region", "Lookup requests per minute per region", "Unlimited"} {
		if !strings.Contains(text, want) {
			t.Errorf("the quotas tab has no %q: %s", want, text)
		}
	}
	p.clickExpr(row + `.querySelector("button")`)
	p.waitFor(`document.querySelector("#quota-edit") !== null`)
	p.setField("#quota-edit #f-value", "1")
	p.setField("#quota-edit #f-region", "us-east1")
	p.clickExpr(`document.querySelector('#quota-edit button[type="submit"]')`)
	p.waitFor(`document.querySelector("#quota-edit") === null && [...document.querySelectorAll("#api-quotas-table tbody tr")].some((r) =>
		r.textContent.includes("Namespaces per project per region") && r.textContent.includes("region: us-east1") && r.textContent.includes("1 (default Unlimited)"))`)

	p.navigate("/net-services/service-directory/namespaces" + q)
	p.clickText("#view button", "Create namespace")
	p.submitForm(map[string]string{"region": "us-east1", "name": "quota-a"}, "name")
	p.waitFor(`document.querySelector(".modal.is-open") === null && ` + rowReady("quota-a"))
	// The second is refused: the console API's error is the page's.
	p.expected = []string{"/api/resources/netservices-sd-namespaces?project=" + project}
	p.clickText("#view button", "Create namespace")
	p.submitForm(map[string]string{"region": "us-east1", "name": "quota-b"}, "name")
	p.waitFor(`[...document.querySelectorAll(".modal.is-open .form-error:not([hidden])")].some((e) => e.textContent.includes("Quota exceeded") && e.textContent.includes("Namespaces per project per region"))`)
	code, body := consoleDo(t, http.MethodGet, "/api/resources/netservices-sd-namespaces"+q, "")
	if code != http.StatusOK || strings.Contains(body, "quota-b") || !strings.Contains(body, "quota-a") {
		t.Errorf("the namespaces after the refusal = %d: %s", code, body)
	}
}
