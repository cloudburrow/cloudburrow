//go:build browser

package browser

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestGKEServedCloudDNSThroughTheBrowser2350 (#2350, round 6): Kubernetes
// Engine's Create cluster shows Cloud DNS scope and Custom domain only for
// a Standard cluster with Cloud DNS; a cluster made there with VPC scope
// shows DNS provider Cloud DNS and its scope in Details, and its
// gke-NAME-HASH-dns zone of the domain lists on Cloud DNS's zones page;
// Delete removes the cluster and the zone.
func TestGKEServedCloudDNSThroughTheBrowser2350(t *testing.T) {
	needService(t, "gkeclusters")
	needService(t, "netservices-dns-zones")
	gkeAddr := endpoint(t, envGKE)
	project := uniqueProject(t)
	name := fmt.Sprintf("gkedns-%d", time.Now().UnixNano()%1e6)
	domain := name + ".gke.example"
	const zone = "us-central1-a"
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
	shown := func(sel string) bool {
		var ok bool
		p.eval(`document.querySelector("`+sel+`") !== null && document.querySelector("`+sel+`").getClientRects().length > 0`, &ok)
		return ok
	}
	// Autopilot uses Cloud DNS: no DNS provider choice.
	if shown("#view input[type=radio][name=f-dns-choice]") {
		t.Error("DNS provider is shown for an Autopilot cluster")
	}
	p.eval(`(() => { document.querySelector("#view input[type=radio][name=f-mode-choice][value=Standard]").click(); return true; })()`, nil)
	p.waitFor(`document.querySelector("#f-nodes") !== null && document.querySelector("#f-nodes").getClientRects().length > 0`)
	if !shown("#view input[type=radio][name=f-dns-choice]") || shown("#f-dnsDomain") {
		t.Error("a Standard cluster with Kube-dns: DNS provider should show and Custom domain should not")
	}
	p.eval(`(() => { document.querySelector("#view input[type=radio][name=f-dns-choice][value='Cloud DNS']").click(); return true; })()`, nil)
	p.waitFor(`document.querySelector("#f-dnsDomain") !== null && document.querySelector("#f-dnsDomain").getClientRects().length > 0`)
	p.eval(`(() => { document.querySelector("#view input[type=radio][name=f-dnsScope-choice][value='VPC scope']").click(); return true; })()`, nil)
	p.eval(`(() => { document.querySelector("#view input[type=radio][name=f-locationType-choice][value=Zonal]").click(); return true; })()`, nil)
	p.waitFor(`document.querySelector("#f-zone") !== null && document.querySelector("#f-zone").getClientRects().length > 0`)
	p.setField("#f-name", name)
	p.setField("#f-zone", zone)
	p.setField("#f-nodes", "1")
	p.setField("#f-dnsDomain", domain)
	auditScreens(t, []a11yPage{{"Create cluster, Standard, Cloud DNS", "/kubernetes/clusters/create?project=" + project,
		`document.querySelector("#view form.create-page") !== null`,
		`document.querySelector("#view input[type=radio][name=f-mode-choice][value=Standard]").click();
		 document.querySelector("#view input[type=radio][name=f-dns-choice][value='Cloud DNS']").click()`}})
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
	if props["DNS provider"] != "Cloud DNS" || props["Cloud DNS scope"] != "VPC scope ("+domain+")" {
		t.Errorf("the cluster's DNS: provider %q, scope %q", props["DNS provider"], props["Cloud DNS scope"])
	}
	p.navigate("/kubernetes/clusters/" + name + "?project=" + project)
	p.waitFor(`document.querySelector("#view h1") && document.querySelector("#view h1").textContent === "Cluster details" &&
		document.querySelector("#view").textContent.includes("Cloud DNS scope") && document.querySelector("#view").textContent.includes("` + domain + `")`)

	// GKE's zone on Cloud DNS's zones page.
	p.navigate("/net-services/dns/zones?project=" + project)
	p.waitFor(`location.pathname === "/net-services/dns/zones" && [...document.querySelectorAll("#view tbody tr")].some((r) =>
		r.textContent.includes("gke-` + name + `-") && r.textContent.includes("` + domain + `."))`)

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
	deadline = time.Now().Add(time.Minute)
	for {
		code, body := consoleDo(t, http.MethodGet, "/api/resources/netservices-dns-zones?project="+project, "")
		if code == http.StatusOK && !strings.Contains(body, "gke-"+name+"-") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("GKE's zone is still listed after the cluster's deletion")
		}
		time.Sleep(3 * time.Second)
	}
}
