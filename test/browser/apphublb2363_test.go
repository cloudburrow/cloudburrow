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

// TestAppHubRegistersALoadBalancer2363 (#2363), in the crossservice shard,
// whose instance (the run shard's) serves App Hub and Compute Engine: an
// external Application Load Balancer made through Load balancing's
// Create load balancer, in front of an unmanaged instance group, is on
// App Hub's Services and workloads page as Google's supported-resources
// names it (re-read 2026-12-01): its forwarding rule and backend service
// as services in global, the instance group as a workload in its region.
// The forwarding rule's page reads its URI, and a global application's
// Register service/workload registers it, read back through the console
// API. Then the pages through the WCAG 2.1 AA audit.
func TestAppHubRegistersALoadBalancer2363(t *testing.T) {
	needService(t, "apphub")
	needService(t, "netservices-lb")
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	lb := lb2160Fixture(t, project)
	appID := fmt.Sprintf("lb-app-%d", time.Now().UnixNano()%1e6)
	app := "projects/" + project + "/locations/global/applications/" + appID
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{app}, "Action": "unregister", "Values": map[string]string{"name": app + "/services/frontend"}})
		consoleDo(t, http.MethodPost, "/api/actions/apphub"+q, string(b))
		consoleDo(t, http.MethodDelete, "/api/resources/apphub"+q+"&name="+url.QueryEscape(app), "")
		consoleDo(t, http.MethodDelete, "/api/resources/netservices-lb"+q+"&name="+url.QueryEscape(lb), "")
		consoleDo(t, http.MethodDelete, "/api/resources/apphub-settings"+q+"&name="+
			url.QueryEscape("projects/"+project+"/locations/global/serviceProjectAttachments/"+project), "")
	})
	cp := "//compute.googleapis.com/projects/" + project + "/"
	rule := cp + "global/forwardingRules/" + lb + "-forwarding-rule"
	backend := cp + "global/backendServices/" + lb + "-backend-service"

	p := open(t)
	p.navigate("/apphub/settings" + q)
	p.clickText("#view button", "Attach projects")
	p.submitForm(map[string]string{"project": project}, "project")
	p.waitFor(`location.pathname === "/apphub/settings" && document.querySelectorAll("#view tbody tr").length > 0`)

	p.navigate("/apphub/services-workloads" + q)
	row := func(uri string) string {
		t.Helper()
		p.waitFor(listedRow("/apphub/services-workloads", uri))
		var r string
		p.eval(fmt.Sprintf(`[...document.querySelectorAll("#view tbody tr")].find((r) => r.textContent.includes(%q)).textContent`, uri), &r)
		return r
	}
	for _, want := range []struct{ uri, kind, loc string }{{rule, "Service", "global"}, {backend, "Service", "global"}} {
		if r := row(want.uri); !strings.Contains(r, want.kind) || !strings.Contains(r, want.loc) || !strings.Contains(r, "Exclusive") {
			t.Errorf("the row of %s is %q; want %s in %s, Exclusive", want.uri, r, want.kind, want.loc)
		}
	}
	// The instance group behind it: a workload in us-central1.
	groupPrefix := cp + "zones/us-central1-a/instanceGroups/"
	p.waitFor(listedRow("/apphub/services-workloads", groupPrefix))
	var groupRow string
	p.eval(fmt.Sprintf(`[...document.querySelectorAll("#view tbody tr")].find((r) => r.textContent.includes(%q)).textContent`, groupPrefix), &groupRow)
	if !strings.Contains(groupRow, "Workload") || !strings.Contains(groupRow, "us-central1") {
		t.Errorf("the instance group's row is %q", groupRow)
	}

	// The forwarding rule's page.
	p.waitFor(listedRow("/apphub/services-workloads", rule))
	p.eval(fmt.Sprintf(`(() => { [...document.querySelectorAll("#view tbody tr")].find((r) => r.textContent.includes(%q)).querySelector("a").click(); return true; })()`, rule), nil)
	p.waitFor(fmt.Sprintf(`location.pathname !== "/apphub/services-workloads" && document.querySelector("#view").textContent.includes(%q) &&
		document.querySelector("#view").textContent.includes("Registration type")`, rule))
	var rulePath string
	p.eval(`location.pathname + location.search`, &rulePath)

	// A global application registers it.
	p.navigate("/apphub/applications" + q)
	p.clickText("#view button", "Create application")
	p.waitFor(`document.getElementById("f-applicationId") !== null`)
	p.submitForm(map[string]string{"applicationId": appID}, "applicationId")
	p.waitFor(fmt.Sprintf(`location.pathname === "/apphub/applications" &&
		[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes(%q))`, app))
	p.follow(app)
	var appPath string
	p.eval(`location.pathname + location.search`, &appPath)
	p.clickText("#view .page-actions button", "Register service/workload")
	option := fmt.Sprintf(`[...document.querySelectorAll(".modal.is-open #f-resource option")].find((o) => o.textContent.includes(%q))`, rule)
	p.waitFor(option + ` !== undefined`)
	var resource string
	p.eval(option+`.value`, &resource)
	p.submitForm(map[string]string{"resource": resource, "id": "frontend"}, "id")
	p.waitFor(fmt.Sprintf(`document.querySelector("#view").textContent.includes(%q)`, rule))
	code, body := consoleDo(t, http.MethodGet, "/api/detail/apphub?"+url.Values{"project": {project}, "name": {app}}.Encode(), "")
	if code != http.StatusOK || !strings.Contains(body, rule) || !strings.Contains(body, "frontend") {
		t.Errorf("the application reads back = %d: %s; want %s registered as frontend", code, body, rule)
	}
	// Services and workloads shows it registered.
	p.navigate("/apphub/services-workloads" + q)
	if r := row(rule); !strings.Contains(r, "Registered in "+appID) {
		t.Errorf("the registered forwarding rule's row is %q", r)
	}

	auditScreens(t, []a11yPage{
		screen("App Hub services and workloads", "/apphub/services-workloads", project),
		{"discovered forwarding rule", rulePath, settled, ""},
		{"application with a load balancer", appPath, settled, ""},
	})
}
