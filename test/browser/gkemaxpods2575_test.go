//go:build browser

package browser

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// TestGKEMaxPodsPerNodeThroughTheBrowser2575 (#2575): Create cluster's
// default-pool has Google's Maximum pods per node (110 by default), which
// is the cluster's default; the cluster's Details show it, and the Node
// pools tab lists each pool's. Add node pool's Networking takes its own,
// the cluster's default by default: a pool of 8 pods is made with a /28
// per node (podIpv4CidrSize 28, through the API).
func TestGKEMaxPodsPerNodeThroughTheBrowser2575(t *testing.T) {
	needService(t, "gkeclusters")
	gkeAddr := endpoint(t, envGKE)
	project := uniqueProject(t)
	name := fmt.Sprintf("gkmp-%d", time.Now().UnixNano()%1e6)
	const zone = "us-central1-a"
	api := "http://" + gkeAddr + "/v1/projects/" + project + "/locations/" + zone + "/clusters/" + name
	t.Cleanup(func() {
		deadline := time.Now().Add(4 * time.Minute)
		for time.Now().Before(deadline) {
			if code, _ := do(t, http.MethodGet, api, "", ""); code == http.StatusNotFound {
				return
			}
			do(t, http.MethodDelete, api, "", "")
			time.Sleep(3 * time.Second)
		}
		t.Errorf("cluster %s survived its cleanup", name)
	})
	p := open(t)
	p.navigate("/kubernetes/clusters/create?project=" + project)
	p.waitFor(`document.querySelector("#view form.create-page") !== null &&
		[...document.querySelectorAll("#view input[type=radio][name=f-mode-choice]")].length === 2`)
	shown := func(id string) bool {
		var v bool
		p.eval(`document.querySelector("#`+id+`") !== null && document.querySelector("#`+id+`").getClientRects().length > 0`, &v)
		return v
	}
	if shown("f-maxPods") {
		t.Error("an Autopilot cluster offers Maximum pods per node")
	}
	p.eval(`(() => { document.querySelector("#view input[type=radio][name=f-mode-choice][value=Standard]").click(); return true; })()`, nil)
	p.waitFor(`document.querySelector("#f-maxPods") !== null && document.querySelector("#f-maxPods").getClientRects().length > 0`)
	var def, label string
	p.eval(`document.querySelector("#f-maxPods").value`, &def)
	p.eval(`(() => { const l = document.querySelector("label[for=f-maxPods]"); return l ? l.textContent.trim() : ""; })()`, &label)
	if def != "110" || label != "Maximum pods per node" {
		t.Errorf("default-pool's field %q = %q, want Maximum pods per node = 110", label, def)
	}
	p.eval(`(() => { document.querySelector("#view input[type=radio][name=f-locationType-choice][value=Zonal]").click(); return true; })()`, nil)
	p.waitFor(`document.querySelector("#f-zone") !== null && document.querySelector("#f-zone").getClientRects().length > 0`)
	p.setField("#f-name", name)
	p.setField("#f-zone", zone)
	p.setField("#f-nodes", "1")
	p.setField("#f-podCidr", "/24")
	p.setField("#f-maxPods", "32")
	auditScreens(t, []a11yPage{{"Create cluster, Standard, maximum pods per node", "/kubernetes/clusters/create?project=" + project,
		`document.querySelector("#view form.create-page") !== null`,
		`document.querySelector("#view input[type=radio][name=f-mode-choice][value=Standard]").click()`}})
	p.eval(`(() => { [...document.querySelectorAll("#view form.create-page button")].find((b) => b.textContent.trim() === "Create").click(); return true; })()`, nil)
	p.waitFor(`location.pathname !== "/kubernetes/clusters/create"`)

	poolMax := func(d gkeServedDetail, pool string) (string, bool) {
		for _, s := range d.Sections {
			if s.ID == "nodepools" {
				for _, it := range s.Listing.Items {
					if it.Name == pool {
						return it.Fields["Maximum pods per node"], true
					}
				}
			}
		}
		return "", false
	}
	d := gkeIdle(t, project, name, 8*time.Minute)
	props := map[string]string{}
	for _, s := range d.Sections {
		for _, g := range s.Groups {
			for _, pr := range g.Properties {
				props[pr.Label] = pr.Value
			}
		}
	}
	if props["Default maximum pods per node"] != "32" {
		t.Errorf("the cluster's Default maximum pods per node %q, want 32", props["Default maximum pods per node"])
	}
	if v, ok := poolMax(d, "default-pool"); !ok || v != "32" {
		t.Errorf("default-pool's Maximum pods per node %q (%v), want 32", v, ok)
	}

	// Add node pool: Networking's Maximum pods per node, the cluster's
	// default to start with.
	p.navigate("/kubernetes/clusters/" + name + "?project=" + project + "&tab=nodepools")
	p.pageAction("Add node pool", map[string]string{"name": "eight", "nodes": "1", "maxPods": "8"}, "")
	if v, ok := poolMax(gkeIdle(t, project, name, 4*time.Minute), "eight"); !ok || v != "8" {
		t.Fatalf("pool eight after Add node pool: Maximum pods per node %q, found %v", v, ok)
	}
	code, body := do(t, http.MethodGet, api+"/nodePools/eight", "", "")
	var np struct {
		MaxPodsConstraint struct{ MaxPodsPerNode string }
		PodIpv4CidrSize   int
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &np) != nil || np.MaxPodsConstraint.MaxPodsPerNode != "8" || np.PodIpv4CidrSize != 28 {
		t.Errorf("the pool through the API: %d %s", code, body)
	}
	p.navigate("/kubernetes/clusters/" + name + "?project=" + project)
	p.clickAction("Delete", name)
	deadline := time.Now().Add(4 * time.Minute)
	for {
		if _, ok := gkeServedCluster(t, project, name); !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("cluster %s is still listed 4 minutes after Delete", name)
		}
		time.Sleep(3 * time.Second)
	}
}
