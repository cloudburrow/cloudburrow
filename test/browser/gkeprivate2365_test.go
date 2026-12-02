//go:build browser

package browser

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestGKEPrivateClusterThroughTheBrowser2365 (#2365), in the served shard:
// through the pages alone, Create cluster's Networking makes a private
// Standard cluster (Google's Private cluster radio and Control plane IP
// range); its Details tab shows Private cluster Enabled, the Control plane
// address range and the private endpoint in it; and, with Compute Engine
// served, VPC firewall rules lists GKE's -master rule from that range,
// which goes with the cluster.
func TestGKEPrivateClusterThroughTheBrowser2365(t *testing.T) {
	needService(t, "gkeclusters")
	gkeAddr := endpoint(t, envGKE)
	project := uniqueProject(t)
	name := fmt.Sprintf("gkep-%d", time.Now().UnixNano()%1e6)
	const zone, master = "us-central1-a", "172.16.7.32/28"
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
	// The control plane range is drawn only for a private cluster.
	var hidden bool
	p.eval(`document.querySelector("#f-masterRange") === null || document.querySelector("#f-masterRange").getClientRects().length === 0`, &hidden)
	if !hidden {
		t.Error("Control plane IP range is shown for a public cluster")
	}
	p.eval(`(() => { document.querySelector("#view input[type=radio][name=f-access-choice][value='Private cluster']").click(); return true; })()`, nil)
	p.waitFor(`document.querySelector("#f-masterRange") !== null && document.querySelector("#f-masterRange").getClientRects().length > 0`)
	p.setField("#f-name", name)
	p.setField("#f-zone", zone)
	p.setField("#f-nodes", "1")
	p.setField("#f-masterRange", master)
	auditScreens(t, []a11yPage{{"Create cluster, Standard, private", "/kubernetes/clusters/create?project=" + project,
		`document.querySelector("#view form.create-page") !== null`,
		`document.querySelector("#view input[type=radio][name=f-mode-choice][value=Standard]").click();
		 document.querySelector("#view input[type=radio][name=f-access-choice][value='Private cluster']").click()`}})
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
	if props["Private cluster"] != "Enabled" || props["Control plane address range"] != master || !strings.HasPrefix(props["Private endpoint"], "172.16.7.") {
		t.Errorf("the cluster's Networking: private %q, range %q, endpoint %q", props["Private cluster"], props["Control plane address range"], props["Private endpoint"])
	}
	p.navigate("/kubernetes/clusters/" + name + "?project=" + project)
	p.waitFor(`document.querySelector("#view h1") && document.querySelector("#view h1").textContent === "Cluster details" &&
		document.querySelector("#view").textContent.includes("Control plane address range") && document.querySelector("#view").textContent.includes("` + master + `")`)

	// GKE's -master rule, on VPC firewall rules.
	code, body := consoleDo(t, http.MethodGet, "/api/services", "")
	if code == http.StatusOK && strings.Contains(body, `"vpc-firewalls"`) {
		p.navigate("/networking/firewalls/list?project=" + project)
		p.waitFor(`location.pathname === "/networking/firewalls/list" && [...document.querySelectorAll("#view tbody tr")].some((r) =>
			r.textContent.includes("gke-` + name + `-") && r.textContent.includes("-master") && r.textContent.includes("` + master + `"))`)
	} else {
		t.Log("Compute Engine is not served here: the -master rule is not checked")
	}

	p.navigate("/kubernetes/clusters/" + name + "?project=" + project)
	p.waitFor(`document.querySelector("#view h1") && document.querySelector("#view h1").textContent === "Cluster details"`)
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
	if code, body := consoleDo(t, http.MethodGet, "/api/resources/vpc-firewalls?project="+project, ""); code == http.StatusOK && strings.Contains(body, "gke-"+name+"-") {
		t.Errorf("GKE's rules are still listed after the cluster's deletion")
	}
}
