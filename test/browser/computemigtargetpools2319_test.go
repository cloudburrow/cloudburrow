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

// TestComputeEngineMIGTargetPoolsThroughTheBrowser2319 (#2319): two target
// pools of us-central1 and one of europe-west1 made through the Compute
// Engine API; a zonal group of 1 made through the console API; on its
// page, Set target pools offers the two pools of its region (not the
// other region's) in a multiselect; checking web and saving puts the
// group's VM in web, and Details reads Target pools web; clearing it and
// saving takes the VM out.
func TestComputeEngineMIGTargetPoolsThroughTheBrowser2319(t *testing.T) {
	needService(t, "compute-instance-groups")
	caddr := endpoint(t, envBDRCompute)
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	const tpl, group = "browser-tp-tpl", "browser-tp"
	for _, p := range [][2]string{{"us-central1", "web"}, {"us-central1", "api"}, {"europe-west1", "far"}} {
		computeDo(t, caddr, http.MethodPost, project, "regions/"+p[0]+"/targetPools", map[string]any{"name": p[1]})
	}
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/compute-instance-templates"+q,
		`{"name":"`+tpl+`","location":"Global","machineType":"e2-small","network":"default"}`); code != http.StatusOK {
		t.Fatalf("create the template = %d: %s", code, body)
	}
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/compute-instance-groups"+q,
		`{"kind":"New managed instance group (stateless)","name":"`+group+`","template":"global/`+tpl+`","locationType":"Single zone","zone":"us-central1-a","autoscaling":"Off: do not autoscale","size":"1"}`); code != http.StatusOK {
		t.Fatalf("create the group = %d: %s", code, body)
	}
	t.Cleanup(func() {
		b, _ := json.Marshal(map[string]any{"Path": []string{"us-central1-a", group}, "Action": "delete"})
		consoleDo(t, http.MethodPost, "/api/actions/compute-instance-groups"+q, string(b))
		time.Sleep(5 * time.Second)
		b, _ = json.Marshal(map[string]any{"Path": []string{"global", tpl}, "Action": "delete"})
		consoleDo(t, http.MethodPost, "/api/actions/compute-instance-templates"+q, string(b))
	})
	members := func(pool string) string {
		var names []string
		for _, i := range tpListAny(computeDo(t, caddr, http.MethodGet, project, "regions/us-central1/targetPools/"+pool, nil)["instances"]) {
			s, _ := i.(string)
			names = append(names, s[strings.LastIndex(s, "/")+1:])
		}
		return strings.Join(names, ",")
	}
	detail := func() string {
		t.Helper()
		code, body := consoleDo(t, http.MethodGet, "/api/detail/compute-instance-groups"+q+"&name=us-central1-a&name="+group, "")
		if code != http.StatusOK {
			t.Fatalf("the group's page through the console API = %d: %s", code, body)
		}
		return body
	}
	var vm string
	deadline := time.Now().Add(4 * time.Minute)
	for !strings.Contains(detail(), `"Status":"RUNNING"`) {
		if time.Now().After(deadline) {
			t.Fatalf("the group's VM never ran: %s", detail())
		}
		time.Sleep(time.Second)
	}

	p := open(t)
	p.navigate("/compute/instanceGroups/us-central1-a/" + group + q)
	p.waitFor(`document.querySelector('#view input[type=checkbox][aria-label^="Select ` + group + `-"]') !== null`)
	p.eval(`document.querySelector('#view input[type=checkbox][aria-label^="Select `+group+`-"]').getAttribute("aria-label").slice(7)`, &vm)
	where := p.findAction("Set target pools")
	if where == "" {
		t.Fatal("the group's page offers no Set target pools")
	}
	p.clickText(where, "Set target pools")
	p.waitFor(`document.querySelector(".modal.is-open #f-targetPools.multiselect-button") !== null`)
	p.eval(`document.querySelector(".modal.is-open #f-targetPools").click(), true`, nil)
	p.waitFor(`document.querySelector(".modal.is-open #f-targetPools").getAttribute("aria-expanded") === "true"`)
	var opts []string
	p.eval(`[...document.querySelectorAll(".modal.is-open .multiselect-options label")].map((l) => l.textContent.trim())`, &opts)
	if strings.Join(opts, ",") != "api,web" {
		t.Fatalf("Set target pools offers %v, want api and web (the group's region's)", opts)
	}
	p.eval(`[...document.querySelectorAll(".modal.is-open .multiselect-options label")].find((l) => l.textContent.trim() === "web").querySelector("input").click(), true`, nil)
	p.waitFor(`document.querySelector(".modal.is-open #f-targetPools").textContent.trim() === "1 selected"`)
	p.eval(`document.querySelector(".modal.is-open button[type=submit]").click(), true`, nil)
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	if got := members("web"); got != vm {
		t.Fatalf("web after Set target pools lists %q, want %s", got, vm)
	}
	if got := members("api"); got != "" {
		t.Fatalf("api after Set target pools lists %q, want none", got)
	}
	if b := detail(); !strings.Contains(b, `"label":"Target pools","value":"web"`) {
		t.Fatalf("Details after Set target pools: %s", b)
	}

	// Opened again, web is checked; unchecked and saved, the VM leaves the
	// pool.
	p.navigate("/compute/instanceGroups/us-central1-a/" + group + q)
	p.waitFor(`document.querySelector('#view input[type=checkbox][aria-label^="Select ` + group + `-"]') !== null`)
	p.clickText(p.findAction("Set target pools"), "Set target pools")
	p.waitFor(`document.querySelector(".modal.is-open #f-targetPools.multiselect-button") !== null`)
	p.eval(`document.querySelector(".modal.is-open #f-targetPools").click(), true`, nil)
	p.waitFor(`document.querySelector(".modal.is-open #f-targetPools").getAttribute("aria-expanded") === "true"`)
	p.waitFor(`[...document.querySelectorAll(".modal.is-open .multiselect-options label")].find((l) => l.textContent.trim() === "web").querySelector("input").checked`)
	p.eval(`[...document.querySelectorAll(".modal.is-open .multiselect-options label")].find((l) => l.textContent.trim() === "web").querySelector("input").click(), true`, nil)
	p.waitFor(`![...document.querySelectorAll(".modal.is-open .multiselect-options label")].find((l) => l.textContent.trim() === "web").querySelector("input").checked`)
	p.eval(`document.querySelector(".modal.is-open button[type=submit]").click(), true`, nil)
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	if got := members("web"); got != "" {
		t.Fatalf("web after clearing lists %q", got)
	}
	if b := detail(); !strings.Contains(b, `"label":"Target pools","value":"—"`) {
		t.Fatalf("Details after clearing: %s", b)
	}
}

func tpListAny(v any) []any { l, _ := v.([]any); return l }
