//go:build browser

package browser

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestComputeEngineStatefulMIGThroughTheBrowser2319 (#2319), in the
// compute shard, as configuring-stateful-disks-in-migs gives Google's
// console (read 2026-12-01): Create instance group's "New managed
// instance group (stateful)" hides Autoscaling and shows Stateful
// configuration; Add stateful disk gives a row of Device name and On
// permanent instance deletion; the boot disk (persistent-disk-0, Delete
// disk) and the internal IP made stateful, the group is listed Managed
// (stateful), its policy as chosen. On its page, Stateful & per-instance
// configuration adds the external IP; Set per-instance config gives the
// VM stateful metadata, listed on the Per-instance configs tab.
func TestComputeEngineStatefulMIGThroughTheBrowser2319(t *testing.T) {
	needService(t, "compute-instance-groups")
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	const tpl, group = "browser-sf-tpl", "browser-sf"
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/compute-instance-templates"+q,
		`{"name":"`+tpl+`","location":"Global","machineType":"e2-small","network":"default"}`); code != http.StatusOK {
		t.Fatalf("create the template = %d: %s", code, body)
	}
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{"us-central1-a", group}, "Action": "delete"})
		consoleDo(t, http.MethodPost, "/api/actions/compute-instance-groups"+q, string(b))
		time.Sleep(5 * time.Second)
		b, _ = json.Marshal(map[string]any{"Path": []string{"global", tpl}, "Action": "delete"})
		consoleDo(t, http.MethodPost, "/api/actions/compute-instance-templates"+q, string(b))
	})
	detail := func() string {
		t.Helper()
		code, body := consoleDo(t, http.MethodGet, "/api/detail/compute-instance-groups"+q+"&name=us-central1-a&name="+group, "")
		if code != http.StatusOK {
			t.Fatalf("the group's page through the console API = %d: %s", code, body)
		}
		return body
	}
	waitDetail := func(what string, ok func(string) bool) string {
		t.Helper()
		deadline := time.Now().Add(4 * time.Minute)
		for {
			body := detail()
			if ok(body) {
				return body
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s never: %s", what, body)
			}
			time.Sleep(time.Second)
		}
	}

	p := open(t)
	p.navigate("/compute/instanceGroups" + q)
	p.clickText("#view button", "Create instance group")
	p.waitFor(`document.querySelector("#f-kind") !== null`)
	var stateful string
	p.eval(`document.querySelector('label[for="f-kind-1"]').textContent.trim()`, &stateful)
	if stateful != "New managed instance group (stateful)" {
		t.Fatalf("Group type's second choice reads %q", stateful)
	}
	p.clickExpr(`document.querySelector("#f-kind-1")`)
	p.waitFor(`document.querySelector("#f-statefulDisks").closest(".form-row, fieldset").hidden === false`)
	var autoscaleShown bool
	p.eval(`(() => { const f = document.querySelector('#f-autoscaling'); const r = f && f.closest("fieldset, .form-row"); return !!r && !r.hidden && r.getClientRects().length > 0; })()`, &autoscaleShown)
	if autoscaleShown {
		t.Fatal("Autoscaling shows for a stateful group")
	}
	// Add stateful disk: a row of Device name and On permanent instance
	// deletion.
	p.clickExpr(`[...document.querySelector("#f-statefulDisks").closest("fieldset").querySelectorAll("button")].find((b) => b.textContent.trim() === "Add stateful disk")`)
	p.eval(`(() => { const fs = document.querySelector("#f-statefulDisks").closest("fieldset");
		const inp = fs.querySelector('input[type="text"]'); inp.value = "persistent-disk-0"; inp.dispatchEvent(new Event("input", { bubbles: true }));
		const sel = fs.querySelector("select"); sel.value = "Delete disk"; sel.dispatchEvent(new Event("change", { bubbles: true })); return true; })()`, nil)
	p.submitForm(map[string]string{"name": group, "template": "global/" + tpl, "zone": "us-central1-a", "statefulSize": "1", "internalIPs": "true"}, "name")
	p.waitFor(`location.pathname === "/compute/instanceGroups" && ` + rowReady(group))
	code, body := consoleDo(t, http.MethodGet, "/api/resources/compute-instance-groups"+q, "")
	if code != http.StatusOK || !strings.Contains(body, `"Group type":"Managed (stateful)"`) {
		t.Fatalf("the group made on the page reads %d %s", code, body)
	}
	body = waitDetail("the VM running", func(b string) bool { return strings.Count(b, `"Status":"RUNNING"`) == 1 })
	for _, want := range []string{`"value":"persistent-disk-0 (Delete disk)"`, `"value":"nic0 (Detach IP)"`, "Per-instance configs"} {
		if !strings.Contains(body, want) {
			t.Fatalf("the group's page lacks %s: %s", want, body)
		}
	}

	p.follow(group)
	p.waitFor(`location.pathname.endsWith("` + group + `")`)
	if res := p.pageAction("Stateful & per-instance configuration", map[string]string{"externalIPs": "true"}, ""); res != "" {
		t.Fatalf("Stateful & per-instance configuration = %s", res)
	}
	waitDetail("the external IP stateful", func(b string) bool {
		return strings.Contains(b, `"label":"Stateful external IP","value":"nic0 (Detach IP)"`)
	})
	var vm string
	p.waitFor(`document.querySelector('#view input[type=checkbox][aria-label^="Select ` + group + `-"]') !== null`)
	p.eval(`document.querySelector('#view input[type=checkbox][aria-label^="Select `+group+`-"]').getAttribute("aria-label").slice(7)`, &vm)
	if res := p.pageAction("Set per-instance config", map[string]string{"instance": vm, "picMetadata": `[{"key":"role","value":"primary"}]`}, ""); res != "" {
		t.Fatalf("Set per-instance config = %s", res)
	}
	waitDetail("the config listed", func(b string) bool { return strings.Contains(b, `"Metadata":"role=primary"`) })
}
