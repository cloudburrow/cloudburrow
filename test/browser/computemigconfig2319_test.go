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

// TestComputeEngineMIGConfigThroughTheBrowser2319 (#2319): a zonal group
// and a regional Balanced group of 0 made through the console API. On the
// zonal group's page, All-instances configuration saves a metadata item
// and a label, which the Compute Engine API reads back on the group and
// Details lists under All instances configuration (Applied to all VMs);
// Target size policy's All at once (bulk) saves BULK. On the regional
// group's page, Instance flexibility saves two instance selections, which
// the API reads back and Details lists; Target distribution shape's Any
// saves ANY.
func TestComputeEngineMIGConfigThroughTheBrowser2319(t *testing.T) {
	needService(t, "compute-instance-groups")
	caddr := endpoint(t, envBDRCompute)
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	const tpl, group, rgroup = "browser-cfg-tpl", "browser-cfg", "browser-cfg-r"
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/compute-instance-templates"+q,
		`{"name":"`+tpl+`","location":"Global","machineType":"e2-small","network":"default"}`); code != http.StatusOK {
		t.Fatalf("create the template = %d: %s", code, body)
	}
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/compute-instance-groups"+q,
		`{"kind":"New managed instance group (stateless)","name":"`+group+`","template":"global/`+tpl+`","locationType":"Single zone","zone":"us-central1-a","autoscaling":"Off: do not autoscale","size":"0"}`); code != http.StatusOK {
		t.Fatalf("create the group = %d: %s", code, body)
	}
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/compute-instance-groups"+q,
		`{"kind":"New managed instance group (stateless)","name":"`+rgroup+`","template":"global/`+tpl+`","locationType":"Multiple zones","region":"us-central1","zones":"us-central1-a, us-central1-b","targetShape":"BALANCED","autoscaling":"Off: do not autoscale","size":"0"}`); code != http.StatusOK {
		t.Fatalf("create the regional group = %d: %s", code, body)
	}
	t.Cleanup(func() {
		for _, p := range [][]string{{"us-central1-a", group}, {"us-central1", rgroup}} {
			b, _ := json.Marshal(map[string]any{"Path": p, "Action": "delete"})
			consoleDo(t, http.MethodPost, "/api/actions/compute-instance-groups"+q, string(b))
		}
		time.Sleep(3 * time.Second)
		b, _ := json.Marshal(map[string]any{"Path": []string{"global", tpl}, "Action": "delete"})
		consoleDo(t, http.MethodPost, "/api/actions/compute-instance-templates"+q, string(b))
	})
	detail := func(loc, name string) string {
		t.Helper()
		code, body := consoleDo(t, http.MethodGet, "/api/detail/compute-instance-groups"+q+"&name="+loc+"&name="+name, "")
		if code != http.StatusOK {
			t.Fatalf("the group's page through the console API = %d: %s", code, body)
		}
		return body
	}
	act := func(p *tab, label string) {
		t.Helper()
		where := p.findAction(label)
		if where == "" {
			t.Fatalf("the group's page offers no %s", label)
		}
		p.clickText(where, label)
		p.waitFor(`document.querySelector(".modal.is-open") !== null`)
	}
	submit := func(p *tab) {
		p.eval(`document.querySelector(".modal.is-open button[type=submit]").click(), true`, nil)
		p.waitFor(`document.querySelector(".modal.is-open") === null`)
	}

	p := open(t)
	p.navigate("/compute/instanceGroups/us-central1-a/" + group + q)
	p.waitFor(`document.querySelector("#view") !== null && document.querySelector("#view").textContent.includes("` + group + `")`)
	act(p, "All-instances configuration")
	setField(p, ".modal.is-open", "f-aicMetadata", `[{"key":"role","value":"web"}]`)
	setField(p, ".modal.is-open", "f-aicLabels", `[{"key":"env","value":"dev"}]`)
	submit(p)
	mgr := computeDo(t, caddr, http.MethodGet, project, "zones/us-central1-a/instanceGroupManagers/"+group, nil)
	props, _ := mgr["allInstancesConfig"].(map[string]any)
	pp, _ := props["properties"].(map[string]any)
	md, _ := pp["metadata"].(map[string]any)
	lb, _ := pp["labels"].(map[string]any)
	if md["role"] != "web" || lb["env"] != "dev" {
		t.Fatalf("allInstancesConfig after the browser's save = %v", mgr["allInstancesConfig"])
	}
	if b := detail("us-central1-a", group); !strings.Contains(b, `"label":"Metadata","value":"role=web"`) || !strings.Contains(b, `"value":"Applied to all VMs"`) {
		t.Fatalf("Details after All-instances configuration: %s", b)
	}
	act(p, "Target size policy")
	p.eval(`document.querySelector('.modal.is-open input[type=radio][value="BULK"]').click(), true`, nil)
	submit(p)
	mgr = computeDo(t, caddr, http.MethodGet, project, "zones/us-central1-a/instanceGroupManagers/"+group, nil)
	if tsp, _ := mgr["targetSizePolicy"].(map[string]any); tsp["mode"] != "BULK" {
		t.Fatalf("targetSizePolicy after the browser's save = %v", mgr["targetSizePolicy"])
	}

	p.navigate("/compute/instanceGroups/us-central1/" + rgroup + q)
	p.waitFor(`document.querySelector("#view") !== null && document.querySelector("#view").textContent.includes("` + rgroup + `")`)
	act(p, "Instance flexibility")
	setField(p, ".modal.is-open", "f-selections", `[{"name":"best","rank":"0","machineTypes":"e2-medium"},{"name":"next","rank":"1","machineTypes":"n2-standard-2"}]`)
	submit(p)
	rmgr := computeDo(t, caddr, http.MethodGet, project, "regions/us-central1/instanceGroupManagers/"+rgroup, nil)
	flex, _ := rmgr["instanceFlexibilityPolicy"].(map[string]any)
	sel, _ := flex["instanceSelections"].(map[string]any)
	best, _ := sel["best"].(map[string]any)
	if len(sel) != 2 || best == nil || !strings.Contains(strings.Join(func() []string {
		var out []string
		for _, e := range tpListAny(best["machineTypes"]) {
			s, _ := e.(string)
			out = append(out, s)
		}
		return out
	}(), ","), "e2-medium") {
		t.Fatalf("instanceFlexibilityPolicy after the browser's save = %v", rmgr["instanceFlexibilityPolicy"])
	}
	if b := detail("us-central1", rgroup); !strings.Contains(b, `best (rank 0): e2-medium; next (rank 1): n2-standard-2`) {
		t.Fatalf("Details after Instance flexibility: %s", b)
	}
	act(p, "Target distribution shape")
	p.eval(`document.querySelector('.modal.is-open input[type=radio][value="ANY"]').click(), true`, nil)
	submit(p)
	rmgr = computeDo(t, caddr, http.MethodGet, project, "regions/us-central1/instanceGroupManagers/"+rgroup, nil)
	if dp, _ := rmgr["distributionPolicy"].(map[string]any); dp["targetShape"] != "ANY" {
		t.Fatalf("distributionPolicy after the browser's save = %v", rmgr["distributionPolicy"])
	}
}
