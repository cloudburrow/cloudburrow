//go:build browser

package browser

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// TestGKEServedNodeLocalDNSCacheThroughTheBrowser2866 (#2866): Kubernetes
// Engine's Create cluster has Enable NodeLocal DNSCache under Networking's
// Advanced networking options for a Standard cluster only, checked as the
// instance's versions run it by default (#2880). A Standard cluster made
// there with it checked has addonsConfig.dnsCacheConfig
// enabled in the API, and its details page shows NodeLocal DNSCache
// Enabled; Edit DNS provider on the DNS provider row turns it off, which
// the API and the details page then show.
func TestGKEServedNodeLocalDNSCacheThroughTheBrowser2866(t *testing.T) {
	needService(t, "gkeclusters")
	gkeAddr := endpoint(t, envGKE)
	project := uniqueProject(t)
	name := fmt.Sprintf("gkenl-%d", time.Now().UnixNano()%1e6)
	const zone = "us-central1-a"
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
	dnsCache := func() bool {
		t.Helper()
		code, body := do(t, http.MethodGet, base, "", "")
		if code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", base, code, body)
		}
		var c struct {
			AddonsConfig struct {
				DNSCacheConfig struct {
					Enabled bool `json:"enabled"`
				} `json:"dnsCacheConfig"`
			} `json:"addonsConfig"`
		}
		if err := json.Unmarshal([]byte(body), &c); err != nil {
			t.Fatal(err)
		}
		return c.AddonsConfig.DNSCacheConfig.Enabled
	}

	p := open(t)
	p.navigate("/kubernetes/clusters/create?project=" + project)
	p.waitFor(`document.querySelector("#view form.create-page") !== null &&
		[...document.querySelectorAll("#view input[type=radio][name=f-mode-choice]")].length === 2`)
	shown := func(sel string) bool {
		var ok bool
		p.eval(`document.querySelector("`+sel+`") !== null && document.querySelector("`+sel+`").getClientRects().length > 0`, &ok)
		return ok
	}
	// Autopilot always runs NodeLocal DNSCache: no checkbox.
	if shown("#f-nodeLocal") {
		t.Error("Enable NodeLocal DNSCache is shown for an Autopilot cluster")
	}
	p.eval(`(() => { document.querySelector("#view input[type=radio][name=f-mode-choice][value=Standard]").click(); return true; })()`, nil)
	p.waitFor(`document.querySelector("#f-nodeLocal") !== null && document.querySelector("#f-nodeLocal").getClientRects().length > 0`)
	var legend, label string
	p.eval(`(() => { const f = document.querySelector("#f-nodeLocal").closest("fieldset"); const l = f && f.querySelector("legend"); return l ? l.textContent.trim() : ""; })()`, &legend)
	p.eval(`(() => { const l = document.querySelector("label[for=f-nodeLocal]") || document.querySelector("#f-nodeLocal").closest("label"); return l ? l.textContent.trim() : ""; })()`, &label)
	if legend != "Advanced networking options" || label != "Enable NodeLocal DNSCache" {
		t.Errorf("the checkbox: legend %q, label %q", legend, label)
	}
	var checked bool
	p.eval(`document.querySelector("#f-nodeLocal").checked`, &checked)
	// Checked: the instance's versions run it by default (#2880).
	if !checked {
		t.Error("Enable NodeLocal DNSCache starts unchecked")
	}
	p.eval(`(() => { document.querySelector("#view input[type=radio][name=f-locationType-choice][value=Zonal]").click(); return true; })()`, nil)
	p.waitFor(`document.querySelector("#f-zone") !== null && document.querySelector("#f-zone").getClientRects().length > 0`)
	p.setField("#f-name", name)
	p.setField("#f-zone", zone)
	p.setField("#f-nodes", "1")
	auditScreens(t, []a11yPage{{"Create cluster, Standard, NodeLocal DNSCache", "/kubernetes/clusters/create?project=" + project,
		`document.querySelector("#view form.create-page") !== null`,
		`document.querySelector("#view input[type=radio][name=f-mode-choice][value=Standard]").click();
		 document.querySelector("#f-nodeLocal").focus()`}})
	p.eval(`(() => { [...document.querySelectorAll("#view form.create-page button")].find((b) => b.textContent.trim() === "Create").click(); return true; })()`, nil)
	p.waitFor(`location.pathname !== "/kubernetes/clusters/create"`)

	row := func(d gkeServedDetail) string {
		for _, s := range d.Sections {
			for _, g := range s.Groups {
				for _, pr := range g.Properties {
					if pr.Label == "NodeLocal DNSCache" {
						return pr.Value
					}
				}
			}
		}
		return ""
	}
	if got := row(gkeIdle(t, project, name, 8*time.Minute)); got != "Enabled" {
		t.Errorf("the details' NodeLocal DNSCache = %q, want Enabled", got)
	}
	if !dnsCache() {
		t.Fatal("addonsConfig.dnsCacheConfig.enabled is not true after Create with the box checked")
	}
	page := "/kubernetes/clusters/" + name + "?project=" + project
	detailReady := `document.querySelector("#view h1") && document.querySelector("#view h1").textContent === "Cluster details" &&
		[...document.querySelectorAll("#view button")].some((b) => b.textContent.trim() === "Edit DNS provider")`
	auditScreens(t, []a11yPage{{"Edit DNS provider dialog", page, detailReady,
		`[...document.querySelectorAll("#view button")].find((b) => b.textContent.trim() === "Edit DNS provider").click()`}})
	p = open(t)
	p.navigate(page)
	p.waitFor(detailReady)
	p.waitFor(`document.querySelector("#view").textContent.includes("NodeLocal DNSCache")`)

	// Edit DNS provider: clear the box and save.
	p.pageActionWithin("Edit DNS provider", map[string]string{"nodeLocal": "false"}, "", 3*time.Minute)
	if got := row(gkeIdle(t, project, name, 4*time.Minute)); got != "Disabled" {
		t.Errorf("the details' NodeLocal DNSCache after Edit DNS provider = %q, want Disabled", got)
	}
	if dnsCache() {
		t.Error("addonsConfig.dnsCacheConfig.enabled is still true after Edit DNS provider")
	}
}
