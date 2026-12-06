//go:build browser

package browser

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

// TestGKEServedPodAndServiceRanges2546 (#2546): Create
// cluster's Networking takes Google's Pod and Service address ranges:
// with Automatically create secondary ranges, a Pod address range and a
// Service address range (the cluster's Details tab shows both); unchecked,
// the subnet's secondary ranges by name instead.
func TestGKEServedPodAndServiceRanges2546(t *testing.T) {
	needService(t, "gkeclusters")
	gkeAddr := endpoint(t, envGKE)
	project := uniqueProject(t)
	name := fmt.Sprintf("gkr-%d", time.Now().UnixNano()%1e6)
	const zone, pods, svc = "us-central1-a", "10.72.0.0/20", "/24"
	t.Cleanup(func() {
		u := "http://" + gkeAddr + "/v1/projects/" + project + "/locations/" + zone + "/clusters/" + name
		deadline := time.Now().Add(4 * time.Minute)
		for time.Now().Before(deadline) {
			if code, _ := do(t, http.MethodGet, u, "", ""); code == http.StatusNotFound {
				return
			}
			do(t, http.MethodDelete, u, "", "")
			time.Sleep(3 * time.Second)
		}
		t.Errorf("cluster %s survived its cleanup", name)
	})
	p := open(t)
	p.navigate("/kubernetes/clusters/create?project=" + project)
	p.waitFor(`document.querySelector("#view form.create-page") !== null &&
		[...document.querySelectorAll("#view input[type=radio][name=f-mode-choice]")].length === 2`)
	p.eval(`(() => { document.querySelector("#view input[type=radio][name=f-mode-choice][value=Standard]").click(); return true; })()`, nil)
	p.waitFor(`document.querySelector("#f-nodes") !== null && document.querySelector("#f-nodes").getClientRects().length > 0`)
	p.eval(`(() => { document.querySelector("#view input[type=radio][name=f-locationType-choice][value=Zonal]").click(); return true; })()`, nil)
	p.waitFor(`document.querySelector("#f-zone") !== null && document.querySelector("#f-zone").getClientRects().length > 0`)
	// Automatically create secondary ranges is checked: the ranges are
	// asked for, not the subnet's range names.
	shown := func(id string) bool {
		var v bool
		p.eval(`document.querySelector("#`+id+`") !== null && document.querySelector("#`+id+`").getClientRects().length > 0`, &v)
		return v
	}
	if !shown("f-podCidr") || !shown("f-svcCidr") || shown("f-podRangeName") || shown("f-svcRangeName") {
		t.Errorf("with automatic ranges: podCidr %v svcCidr %v podRangeName %v svcRangeName %v",
			shown("f-podCidr"), shown("f-svcCidr"), shown("f-podRangeName"), shown("f-svcRangeName"))
	}
	p.eval(`(() => { document.querySelector("#f-autoRanges").click(); return true; })()`, nil)
	p.waitFor(`document.querySelector("#f-podRangeName") !== null && document.querySelector("#f-podRangeName").getClientRects().length > 0`)
	if shown("f-podCidr") || !shown("f-svcRangeName") {
		t.Errorf("without automatic ranges: podCidr %v svcRangeName %v", shown("f-podCidr"), shown("f-svcRangeName"))
	}
	p.eval(`(() => { document.querySelector("#f-autoRanges").click(); return true; })()`, nil)
	p.waitFor(`document.querySelector("#f-podCidr") !== null && document.querySelector("#f-podCidr").getClientRects().length > 0`)
	p.setField("#f-name", name)
	p.setField("#f-zone", zone)
	p.setField("#f-nodes", "1")
	p.setField("#f-podCidr", pods)
	p.setField("#f-svcCidr", svc)
	auditScreens(t, []a11yPage{{"Create cluster, Standard, address ranges", "/kubernetes/clusters/create?project=" + project,
		`document.querySelector("#view form.create-page") !== null`,
		`document.querySelector("#view input[type=radio][name=f-mode-choice][value=Standard]").click();
		 document.querySelector("#f-autoRanges").click()`}})
	p.eval(`(() => { [...document.querySelectorAll("#view form.create-page button")].find((b) => b.textContent.trim() === "Create").click(); return true; })()`, nil)
	p.waitFor(`location.pathname !== "/kubernetes/clusters/create"`)

	props := map[string]string{}
	for _, s := range gkeIdle(t, project, name, 8*time.Minute).Sections {
		for _, g := range s.Groups {
			for _, pr := range g.Properties {
				props[pr.Label] = pr.Value
			}
		}
	}
	if props["Cluster pod IPv4 range"] != pods || props["Service IPv4 range"] != "34.118.224.0/24" {
		t.Errorf("the cluster's Networking: pods %q, Services %q", props["Cluster pod IPv4 range"], props["Service IPv4 range"])
	}
	p.navigate("/kubernetes/clusters/" + name + "?project=" + project)
	p.waitFor(`document.querySelector("#view h1") && document.querySelector("#view h1").textContent === "Cluster details" &&
		document.querySelector("#view").textContent.includes("` + pods + `") && document.querySelector("#view").textContent.includes("34.118.224.0/24")`)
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
