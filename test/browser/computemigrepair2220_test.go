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

// migRepairZone makes a template and a regional Balanced group of no VMs
// that repairs in another zone (#2275), through the console API, and
// returns the console query.
func migRepairZone(t *testing.T, project, tpl, group string) string {
	t.Helper()
	q := "?project=" + url.QueryEscape(project)
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/compute-instance-templates"+q,
		`{"name":"`+tpl+`","location":"Global","machineType":"e2-small","network":"default"}`); code != http.StatusOK {
		t.Fatalf("create the template = %d: %s", code, body)
	}
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/compute-instance-groups"+q,
		`{"kind":"New managed instance group (stateless)","name":"`+group+`","template":"global/`+tpl+`","locationType":"Multiple zones","region":"us-central1","zones":"us-central1-a,us-central1-b","targetShape":"BALANCED","autoscaling":"Off: do not autoscale","size":"0","forceUpdateOnRepair":"YES","allowChangingZone":"true"}`); code != http.StatusOK {
		t.Fatalf("create the group = %d: %s", code, body)
	}
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{"us-central1", group}, "Action": "delete"})
		consoleDo(t, http.MethodPost, "/api/actions/compute-instance-groups"+q, string(b))
		time.Sleep(2 * time.Second)
		b, _ = json.Marshal(map[string]any{"Path": []string{"global", tpl}, "Action": "delete"})
		consoleDo(t, http.MethodPost, "/api/actions/compute-instance-templates"+q, string(b))
	})
	return q
}

// TestComputeEngineMIGRepairZoneThroughTheBrowser2275 (#2275): Create
// instance group offers "Allow repair of VMs in an alternate zone" once
// Multiple zones is chosen; a regional group made with it shows Change
// zone during VM instance repair and its Standby pool on its Details tab.
func TestComputeEngineMIGRepairZoneThroughTheBrowser2275(t *testing.T) {
	needService(t, "compute-instance-groups")
	project := uniqueProject(t)
	const tpl, group = "browser-rz-tpl", "browser-rz"
	q := migRepairZone(t, project, tpl, group)

	p := open(t)
	p.navigate("/compute/instanceGroups/create" + q)
	p.waitFor(`document.querySelector('input[name="f-locationType-choice"][value="Multiple zones"]') !== null`)
	p.eval(`(() => { document.querySelector('input[name="f-locationType-choice"][value="Multiple zones"]').click(); return true; })()`, nil)
	p.waitFor(`(() => { const b = document.querySelector('#f-allowChangingZone'); return b !== null && b.type === "checkbox" && b.offsetParent !== null })()`)
	p.waitFor(`document.body.textContent.includes("Allow repair of VMs in an alternate zone")`)

	p.navigate("/compute/instanceGroups/us-central1/" + group + q + "&tab=details")
	p.waitFor(`(document.querySelector('[role="tabpanel"]') || {}).textContent.includes("Change zone during VM instance repair")`)
	p.waitFor(`(document.querySelector('[role="tabpanel"]') || {}).textContent.includes("Allow repair of VMs in an alternate zone")`)
	p.waitFor(`(document.querySelector('[role="tabpanel"]') || {}).textContent.includes("Standby pool")`)
	p.waitFor(`(document.querySelector('[role="tabpanel"]') || {}).textContent.includes("Stopped VMs")`)
}

// TestComputeEngineMIGRepairZoneMeetsWCAG2275 (#2275): a regional group's
// Details with Change zone during VM instance repair and Standby pool meet
// WCAG.
func TestComputeEngineMIGRepairZoneMeetsWCAG2275(t *testing.T) {
	needService(t, "compute-instance-groups")
	project := uniqueProject(t)
	const tpl, group = "a11y-rz-tpl", "a11y-rz"
	migRepairZone(t, project, tpl, group)
	auditScreens(t, []a11yPage{
		screen("a regional group's Details, Instance lifecycle and Standby pool", "/compute/instanceGroups/us-central1/"+group+"?tab=details", project),
	})
}
