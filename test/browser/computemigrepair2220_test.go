//go:build browser

package browser

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"
)

// migLifecycle makes a template and a managed group of no VMs with repairs
// off, autohealing on and updates on repair, through the console API
// (Create instance group's Action on failure and Autohealing sections),
// and returns the console query.
func migLifecycle(t *testing.T, project, tpl, group string) string {
	t.Helper()
	q := "?project=" + url.QueryEscape(project)
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/compute-instance-templates"+q,
		`{"name":"`+tpl+`","location":"Global","machineType":"e2-small","network":"default"}`); code != http.StatusOK {
		t.Fatalf("create the template = %d: %s", code, body)
	}
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/compute-instance-groups"+q,
		`{"kind":"New managed instance group (stateless)","name":"`+group+`","template":"global/`+tpl+`","locationType":"Single zone","zone":"us-central1-a","autoscaling":"Off: do not autoscale","size":"0","defaultActionOnFailure":"DO_NOTHING","onFailedHealthCheck":"REPAIR","forceUpdateOnRepair":"YES"}`); code != http.StatusOK {
		t.Fatalf("create the group = %d: %s", code, body)
	}
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{"us-central1-a", group}, "Action": "delete"})
		consoleDo(t, http.MethodPost, "/api/actions/compute-instance-groups"+q, string(b))
		time.Sleep(2 * time.Second)
		b, _ = json.Marshal(map[string]any{"Path": []string{"global", tpl}, "Action": "delete"})
		consoleDo(t, http.MethodPost, "/api/actions/compute-instance-templates"+q, string(b))
	})
	return q
}

// TestComputeEngineMIGLifecycleThroughTheBrowser2220 (#2220, #2225):
// Create instance group offers Default action on failure (Repair instance,
// No action), Updates during VM instance repair and On failed health
// check; a group made with repairs off shows them under Instance lifecycle
// on its Details tab.
func TestComputeEngineMIGLifecycleThroughTheBrowser2220(t *testing.T) {
	needService(t, "compute-instance-groups")
	project := uniqueProject(t)
	const tpl, group = "browser-lc-tpl", "browser-lc"
	q := migLifecycle(t, project, tpl, group)

	p := open(t)
	p.navigate("/compute/instanceGroups/create" + q)
	p.waitFor(`document.querySelector('select[name="defaultActionOnFailure"]') !== null`)
	p.waitFor(`[...document.querySelectorAll('select[name="defaultActionOnFailure"] option')].map((o) => o.textContent.trim()).join("|") === "Repair instance|No action"`)
	p.waitFor(`[...document.querySelectorAll('select[name="onFailedHealthCheck"] option')].map((o) => o.textContent.trim()).join("|") === "Default action|Repair instance|No action"`)
	p.waitFor(`document.querySelectorAll('input[type=radio][name="f-forceUpdateOnRepair-choice"]').length === 2`)
	p.waitFor(`document.body.textContent.includes("Updates during VM instance repair")`)

	p.navigate("/compute/instanceGroups/us-central1-a/" + group + q + "&tab=details")
	p.waitFor(`(document.querySelector('[role="tabpanel"]') || {}).textContent.includes("Instance lifecycle")`)
	p.waitFor(`(document.querySelector('[role="tabpanel"]') || {}).textContent.includes("No action")`)
	p.waitFor(`(document.querySelector('[role="tabpanel"]') || {}).textContent.includes("Update the instance configuration")`)
}

// TestComputeEngineMIGLifecycleMeetsWCAG2220 (#2220, #2225): Create
// instance group (its Action on failure section) and a group's Details
// with its Instance lifecycle meet WCAG.
func TestComputeEngineMIGLifecycleMeetsWCAG2220(t *testing.T) {
	needService(t, "compute-instance-groups")
	project := uniqueProject(t)
	const tpl, group = "a11y-lc-tpl", "a11y-lc"
	migLifecycle(t, project, tpl, group)
	auditScreens(t, []a11yPage{
		screen("create in Instance groups, Action on failure", "/compute/instanceGroups/create", project),
		screen("a group's Details, Instance lifecycle", "/compute/instanceGroups/us-central1-a/"+group+"?tab=details", project),
	})
}
