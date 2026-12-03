//go:build browser

package browser

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// TestNCCThroughTheBrowser2400 (#2400), in the vpcvms shard: Network
// Connectivity Center's Hubs tab makes a hub from Create hub (Hub name,
// Description, Topology); Add spokes on the Spokes tab makes a VPC spoke
// of a custom mode network; the hub's page lists it with its
// routes, and Edit hub changes the description; VPC network's Internal
// ranges reserves a range from its form; the Routes page's Policy-based
// routes tab makes a route; everything is deleted from its row's menu.
func TestNCCThroughTheBrowser2400(t *testing.T) {
	needService(t, "ncc-hubs")
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	list := func(service string) string {
		t.Helper()
		code, body := consoleDo(t, http.MethodGet, "/api/resources/"+service+q, "")
		if code != http.StatusOK {
			t.Fatalf("list %s = %d: %s", service, code, body)
		}
		return body
	}
	// A VPC spoke's network is a custom mode one (auto mode networks are
	// refused, vpc-spokes-overview).
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/vpc-networks"+q, `{"name":"browser-ncc-net","subnetMode":"Custom",`+
		`"subnetName":"browser-ncc-sub","subnetRegion":"us-central1","subnetRange":"10.71.0.0/24"}`); code != http.StatusOK {
		t.Fatalf("create the spoke's network = %d: %s", code, body)
	}
	p := open(t)

	p.navigate("/hybrid/hubs/list" + q)
	p.clickText("#view button", "Create hub")
	p.submitForm(map[string]string{"name": "browser-hub", "description": "made in the browser", "topology": "MESH"}, "name")
	p.waitFor(`location.pathname === "/hybrid/hubs/list" && ` + rowReady("browser-hub"))
	if body := list("ncc-hubs"); !strings.Contains(body, `"Topology":"Mesh"`) {
		t.Errorf("the hub made on the page reads %s", body)
	}

	p.navigate("/hybrid/hubs/spokes" + q)
	p.clickText("#view button", "Add spokes")
	p.submitForm(map[string]string{"hub": "browser-hub", "name": "browser-spoke", "type": "vpc", "network": "browser-ncc-net"}, "hub")
	p.waitFor(`location.pathname === "/hybrid/hubs/spokes" && ` + rowReady("browser-spoke"))
	if body := list("ncc-spokes"); !strings.Contains(body, `"State":"Active"`) {
		t.Errorf("the spoke made on the page reads %s", body)
	}

	// The hub's page: its spoke and the network's subnet route.
	p.navigate("/hybrid/hubs/list/browser-hub" + q)
	p.clickText("#view .tab-strip .tab", "Spokes")
	p.waitFor(`document.querySelector("#view").textContent.includes("browser-spoke")`)
	p.clickText("#view .tab-strip .tab", "Route tables")
	p.waitFor(`document.querySelector("#view").textContent.includes("10.71.0.0/24")`)
	p.clickText("#view button", "Edit hub")
	p.submitForm(map[string]string{"description": "edited in the browser"}, "description")
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	p.navigate("/hybrid/hubs/list/browser-hub" + q)
	p.waitFor(`document.querySelector("#view").textContent.includes("edited in the browser")`)

	p.navigate("/networking/internalranges/list" + q)
	p.clickText("#view button", "Reserve internal range")
	p.submitForm(map[string]string{"name": "browser-range", "network": "browser-ncc-net", "reservation": "manual", "ipCidrRange": "10.50.0.0/16"}, "name")
	p.waitFor(`location.pathname === "/networking/internalranges/list" && ` + rowReady("browser-range"))
	if body := list("vpc-internal-ranges"); !strings.Contains(body, "10.50.0.0/16") {
		t.Errorf("the range reserved on the page reads %s", body)
	}

	p.navigate("/networking/routes/policyBased" + q)
	p.clickText("#view button", "Create a policy-based route")
	p.submitForm(map[string]string{"name": "browser-pbr", "network": "default", "priority": "500", "dst": "10.60.0.0/16", "hop": "default"}, "name")
	p.waitFor(`location.pathname === "/networking/routes/policyBased" && ` + rowReady("browser-pbr"))

	vmRowMenu(p, "browser-pbr", "Delete", nil, "browser-pbr")
	p.waitFor(`!(` + rowReady("browser-pbr") + `)`)
	p.navigate("/networking/internalranges/list" + q)
	vmRowMenu(p, "browser-range", "Delete", nil, "browser-range")
	p.waitFor(`!(` + rowReady("browser-range") + `)`)
	p.navigate("/hybrid/hubs/spokes" + q)
	vmRowMenu(p, "browser-spoke", "Delete", nil, "browser-spoke")
	p.waitFor(`!(` + rowReady("browser-spoke") + `)`)
	p.navigate("/hybrid/hubs/list" + q)
	// The row's Delete hub opens Google's confirm-only dialog, whose
	// button is Delete (working-with-hubs-spokes, re-read 2026-12-02).
	find := `[...document.querySelectorAll("#view tbody tr")].find((r) => [...r.querySelectorAll("td, th")].some((c) => c.textContent.trim() === "browser-hub"))`
	p.waitFor(find + ` !== undefined`)
	p.eval(find+`.querySelector(".overflow-trigger").click()`, nil)
	p.clickText(".overflow-item", "Delete hub")
	p.confirmOnlyDialogLabelled("Delete")
	p.pressDelete()
	p.waitFor(`document.querySelector(".modal.is-open") === null`)
	p.waitFor(`!(` + rowReady("browser-hub") + `)`)
}

// TestNCCMeetsWCAG2400 (#2400): the Hubs and Spokes tabs, Internal ranges
// and Policy-based routes, and their create pages, meet WCAG (contrast in
// both themes, keyboard, names, motion, reflow).
func TestNCCMeetsWCAG2400(t *testing.T) {
	needService(t, "ncc-hubs")
	project := servedProject(t)
	var pages []a11yPage
	pages = append(pages, listAndCreate("NCC hubs", "/hybrid/hubs/list", project)...)
	pages = append(pages, listAndCreate("NCC spokes", "/hybrid/hubs/spokes", project)...)
	pages = append(pages, listAndCreate("Internal ranges", "/networking/internalranges/list", project)...)
	pages = append(pages, listAndCreate("Policy-based routes", "/networking/routes/policyBased", project)...)
	auditScreens(t, pages)
}
