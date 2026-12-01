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

// TestComputeEngineMIGRemoveFromGroupThroughTheBrowser2319 (#2319), in the
// compute shard: a zonal group of 2 made through the console API; on its
// page, one VM checked, Remove from group (add-remove-vms-in-mig, read
// 2026-11-30: "select one or more instances. Click Remove from group. In
// the confirmation dialog, type remove, then click Remove"): the dialog
// asks for the word remove, its button Remove; the VM is then listed
// Abandoning, and leaves the group, which keeps 1 VM at target size 1;
// the VM itself still runs, on the VM instances list.
func TestComputeEngineMIGRemoveFromGroupThroughTheBrowser2319(t *testing.T) {
	needService(t, "compute-instance-groups")
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	const tpl, group = "browser-ab-tpl", "browser-ab"
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/compute-instance-templates"+q,
		`{"name":"`+tpl+`","location":"Global","machineType":"e2-small","network":"default"}`); code != http.StatusOK {
		t.Fatalf("create the template = %d: %s", code, body)
	}
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/compute-instance-groups"+q,
		`{"kind":"New managed instance group (stateless)","name":"`+group+`","template":"global/`+tpl+`","locationType":"Single zone","zone":"us-central1-a","autoscaling":"Off: do not autoscale","size":"2"}`); code != http.StatusOK {
		t.Fatalf("create the group = %d: %s", code, body)
	}
	var removed string
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{"us-central1-a", group}, "Action": "delete"})
		consoleDo(t, http.MethodPost, "/api/actions/compute-instance-groups"+q, string(b))
		if removed != "" {
			consoleDo(t, http.MethodDelete, "/api/resources/compute-instances"+q+"&name=us-central1-a&name="+removed, "")
		}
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
	waitDetail("two VMs running", func(b string) bool { return strings.Count(b, `"Status":"RUNNING"`) == 2 })

	p := open(t)
	p.navigate("/compute/instanceGroups/us-central1-a/" + group + q)
	p.waitFor(`document.querySelector('#view input[type=checkbox][aria-label^="Select ` + group + `-"]') !== null`)
	p.eval(`document.querySelector('#view input[type=checkbox][aria-label^="Select `+group+`-"]').getAttribute("aria-label").slice(7)`, &removed)
	gkeCheckRow(p, removed)
	p.clickExpr(`[...document.querySelectorAll("#view button.secondary")].find((b) => b.textContent.trim() === "Remove from group" && !b.disabled)`)
	p.waitFor(`document.querySelector(".modal.is-open #confirm-input") !== null`)
	if w := p.confirmWord(); w != "remove" {
		t.Fatalf("Remove from group asks for %q typed, want remove", w)
	}
	var button string
	p.eval(`document.querySelector(".modal.is-open .modal-actions button.danger").textContent.trim()`, &button)
	if button != "Remove" {
		t.Fatalf("the dialog's button reads %q, want Remove", button)
	}
	p.typeConfirmWord()
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	// The operation is DONE once the removal is scheduled: the VM is
	// listed Abandoning until it leaves.
	waitDetail("the VM listed Abandoning", func(b string) bool {
		return strings.Contains(b, `"Current action":"Abandoning"`) || !strings.Contains(b, `"`+removed+`"`)
	})
	body := waitDetail("the VM out of the group", func(b string) bool {
		return !strings.Contains(b, `"`+removed+`"`) && strings.Count(b, `"Status":"RUNNING"`) == 1
	})
	if !strings.Contains(body, `"label":"Target size","value":"1"`) {
		t.Errorf("the group's Target size after Remove from group: %s", body)
	}
	code, vm := consoleDo(t, http.MethodGet, "/api/detail/compute-instances"+q+"&name=us-central1-a&name="+removed, "")
	if code != http.StatusOK || !strings.Contains(vm, "RUNNING") {
		t.Fatalf("the removed VM = %d: %s", code, vm)
	}
}
