//go:build browser

package browser

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// TestGKEAuthorizedNetworksThroughTheBrowser2365 (#2365, round 3), in the
// served shard: through the pages alone, Create cluster's Networking
// makes a private cluster with Enable control plane global access and
// Enable control plane authorized networks; its Details tab shows the
// ranges and Control plane global access Enabled; Edit control plane
// authorized networks replaces the ranges, enforces them on the internal
// endpoint and turns global access off.
func TestGKEAuthorizedNetworksThroughTheBrowser2365(t *testing.T) {
	needService(t, "gkeclusters")
	gkeAddr := endpoint(t, envGKE)
	project := uniqueProject(t)
	name := fmt.Sprintf("gkean-%d", time.Now().UnixNano()%1e6)
	const zone, master = "us-central1-a", "172.16.8.32/28"
	base := "http://" + gkeAddr + "/v1/projects/" + project + "/locations/" + zone + "/clusters/" + name
	t.Cleanup(func() {
		deadline := time.Now().Add(4 * time.Minute)
		for time.Now().Before(deadline) {
			if code, _ := do(t, http.MethodGet, base, "", ""); code == http.StatusNotFound {
				return
			}
			do(t, http.MethodDelete, base, "", "")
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
	var hidden bool
	p.eval(`document.querySelector("#f-authCidrs") === null || document.querySelector("#f-authCidrs").getClientRects().length === 0`, &hidden)
	if !hidden {
		t.Error("Authorized networks is shown with authorized networks off")
	}
	p.eval(`(() => { document.querySelector("#view input[type=radio][name=f-access-choice][value='Private cluster']").click(); return true; })()`, nil)
	p.waitFor(`document.querySelector("#f-globalAccess") !== null && document.querySelector("#f-globalAccess").getClientRects().length > 0`)
	p.eval(`(() => { document.querySelector("#f-globalAccess").click(); document.querySelector("#f-authNets").click(); return true; })()`, nil)
	p.waitFor(`document.querySelector("#f-authCidrs") !== null && document.querySelector("#f-authCidrs").getClientRects().length > 0`)
	p.setField("#f-name", name)
	p.setField("#f-zone", zone)
	p.setField("#f-nodes", "1")
	p.setField("#f-masterRange", master)
	p.setField("#f-authCidrs", "127.0.0.1/32,10.1.0.0/16")
	auditScreens(t, []a11yPage{{"Create cluster, private, authorized networks", "/kubernetes/clusters/create?project=" + project,
		`document.querySelector("#view form.create-page") !== null`,
		`document.querySelector("#view input[type=radio][name=f-mode-choice][value=Standard]").click();
		 document.querySelector("#view input[type=radio][name=f-access-choice][value='Private cluster']").click();
		 document.querySelector("#f-authNets").click()`}})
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
	if props["Control plane authorized networks"] != "127.0.0.1/32, 10.1.0.0/16" || props["Control plane global access"] != "Enabled" {
		t.Errorf("the cluster's Networking: authorized networks %q, global access %q", props["Control plane authorized networks"], props["Control plane global access"])
	}
	page := "/kubernetes/clusters/" + name + "?project=" + project
	detailReady := `document.querySelector("#view h1") && document.querySelector("#view h1").textContent === "Cluster details" &&
		[...document.querySelectorAll("#view button")].some((b) => b.textContent.trim() === "Edit control plane authorized networks")`
	auditScreens(t, []a11yPage{{"Control plane authorized networks dialog", page, detailReady,
		`[...document.querySelectorAll("#view button")].find((b) => b.textContent.trim() === "Edit control plane authorized networks").click()`}})
	p = open(t)
	p.navigate(page)
	p.waitFor(detailReady)
	p.pageActionWithin("Edit control plane authorized networks", map[string]string{"enabled": "true", "cidrs": "127.0.0.1/32,192.0.2.0/24",
		"enforce": "true", "global": "false"}, "", 3*time.Minute)
	gkeIdle(t, project, name, 4*time.Minute)
	code, body := do(t, http.MethodGet, base, "", "")
	if code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", base, code, body)
	}
	var c struct {
		MasterAuthorizedNetworksConfig struct {
			Enabled    bool `json:"enabled"`
			CidrBlocks []struct {
				CidrBlock string `json:"cidrBlock"`
			} `json:"cidrBlocks"`
			PrivateEndpointEnforcementEnabled bool `json:"privateEndpointEnforcementEnabled"`
		} `json:"masterAuthorizedNetworksConfig"`
		PrivateClusterConfig struct {
			MasterGlobalAccessConfig struct {
				Enabled bool `json:"enabled"`
			} `json:"masterGlobalAccessConfig"`
		} `json:"privateClusterConfig"`
	}
	if err := json.Unmarshal([]byte(body), &c); err != nil {
		t.Fatal(err)
	}
	a := c.MasterAuthorizedNetworksConfig
	if !a.Enabled || len(a.CidrBlocks) != 2 || a.CidrBlocks[1].CidrBlock != "192.0.2.0/24" || !a.PrivateEndpointEnforcementEnabled || c.PrivateClusterConfig.MasterGlobalAccessConfig.Enabled {
		t.Errorf("after the dialog: %s", body)
	}
	p.navigate(page)
	p.waitFor(detailReady)
	p.clickAction("Delete", name)
}
