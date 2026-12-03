//go:build browser

package browser

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// TestVPCNetworkPrivateServicesAccessCreateConnection2482: on a VPC
// network's page, Private services access > Private connections to
// services > Create connection, as Google's console has it
// (vpc/docs/configure-private-services-access, read 2026-12-03): a range
// allocated on the IP addresses page (Allocate IP range for private
// services access) is offered as the Assigned allocation, with Google
// Cloud Platform the connected service producer; Connect makes Service
// Networking's connection, so the tab lists servicenetworking-googleapis-com
// with the range, VPC network peering lists the peering Active, and Create
// connection is no longer offered (#2476, #2482).
func TestVPCNetworkPrivateServicesAccessCreateConnection2482(t *testing.T) {
	needService(t, "vpc-networks")
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	netName := fmt.Sprintf("psac-%d", uniqueSuffix()%1e6)
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/vpc-networks"+q,
		fmt.Sprintf(`{"name":%q,"subnetName":%q,"subnetRegion":"us-central1","subnetRange":"10.71.0.0/24"}`, netName, netName+"-sub")); code != http.StatusOK {
		t.Fatalf("create the network through the console API = %d: %s", code, body)
	}
	const rng = "psac-range"

	p := open(t)
	// The range, from the IP addresses page.
	p.navigate("/networking/addresses/internal" + q)
	vpcListAction(p, "allocate-psa", map[string]string{"name": rng, "network": netName, "prefixLength": "20", "address": "10.92.0.0"})
	p.waitFor(fmt.Sprintf(`[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes(%q))`, rng))
	if _, peered := psaRangesAndPeering(t, project, netName); peered {
		t.Fatal("the network is peered before Create connection")
	}

	// The network's Private services access tab and its two tabs.
	p.navigate("/networking/networks/list/" + netName + q)
	p.clickText("#view [role=tab]", "Private services access")
	var tabs string
	p.eval(`[...document.querySelectorAll("#view .sub-tab-strip [role=tab]")].map((t) => t.textContent.trim()).join(",")`, &tabs)
	for _, want := range []string{"Allocated IP ranges for services", "Private connections to services"} {
		if !strings.Contains(tabs, want) {
			t.Errorf("Private services access's tabs are %q; want %s", tabs, want)
		}
	}
	p.clickText("#view .sub-tab-strip [role=tab]", "Private connections to services")
	p.clickText("#view .section-actions button", "Create connection")
	p.waitFor(`document.querySelector(".modal.is-open form") !== null && document.querySelector(".modal.is-open #f-ranges.multiselect-button") !== null`)
	var producer string
	p.eval(`document.querySelector(".modal.is-open #f-producer").value`, &producer)
	if producer != "Google Cloud Platform" {
		t.Errorf("Connected service producer is %q; want Google Cloud Platform", producer)
	}
	p.eval(`document.querySelector(".modal.is-open #f-ranges.multiselect-button").click(), true`, nil)
	var offered []string
	p.eval(`[...document.querySelectorAll(".modal.is-open .multiselect-options label")].map((l) => l.textContent.trim())`, &offered)
	if strings.Join(offered, ",") != rng {
		t.Fatalf("Assigned allocation offers %v; want [%s]", offered, rng)
	}
	p.eval(fmt.Sprintf(`[...document.querySelectorAll(".modal.is-open .multiselect-options label")].find((l) => l.textContent.trim() === %q).querySelector("input").click(), true`, rng), nil)
	p.clickText(".modal.is-open button[type=submit]", "Connect")
	p.waitFor(`document.querySelector(".modal.is-open") === null ||
		[...document.querySelectorAll(".modal.is-open .form-error")].some((e) => !e.hidden && e.textContent)`)
	var refusal string
	p.eval(`[...document.querySelectorAll(".modal.is-open .form-error")].filter((e) => !e.hidden).map((e) => e.textContent).join(" ")`, &refusal)
	if refusal != "" {
		t.Fatalf("Create connection was refused: %s", refusal)
	}

	// The connection, through the console API and on the page.
	if _, peered := psaRangesAndPeering(t, project, netName); !peered {
		t.Error("after Create connection VPC network peering lists no active servicenetworking-googleapis-com peering")
	}
	code, body := consoleDo(t, http.MethodGet, "/api/detail/vpc-networks"+q+"&name="+url.QueryEscape(netName), "")
	if code != http.StatusOK {
		t.Fatalf("read the network = %d: %s", code, body)
	}
	var d struct {
		Sections []struct {
			ID   string
			Tabs []struct {
				ID      string
				Listing struct {
					Items []struct {
						Name   string
						Fields map[string]string
					}
				}
			}
			Actions []struct{ ID string }
		}
	}
	if err := json.Unmarshal([]byte(body), &d); err != nil {
		t.Fatalf("the network's detail: %v: %s", err, body)
	}
	found := false
	for _, s := range d.Sections {
		if s.ID != "psa" {
			continue
		}
		found = true
		for _, a := range s.Actions {
			if a.ID == "psaconnect" {
				t.Error("Create connection is still offered once the network has its connection")
			}
		}
		for _, tab := range s.Tabs {
			if tab.ID != "psa-connections" {
				continue
			}
			if len(tab.Listing.Items) != 1 || tab.Listing.Items[0].Name != "servicenetworking-googleapis-com" ||
				tab.Listing.Items[0].Fields["Assigned allocation"] != rng || tab.Listing.Items[0].Fields["Service producer"] != "Google Cloud Platform" {
				t.Errorf("Private connections to services lists %+v", tab.Listing.Items)
			}
		}
	}
	if !found {
		t.Fatalf("the network has no Private services access section: %s", body)
	}
	p.navigate("/networking/networks/list/" + netName + q)
	p.clickText("#view [role=tab]", "Private services access")
	p.clickText("#view .sub-tab-strip [role=tab]", "Private connections to services")
	p.waitFor(fmt.Sprintf(`[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes("servicenetworking-googleapis-com") && r.textContent.includes(%q))`, rng))
	var offeredAgain bool
	p.eval(`[...document.querySelectorAll("#view .section-actions button, #view .page-actions button")].some((b) => b.textContent.trim() === "Create connection" && b.getClientRects().length)`, &offeredAgain)
	if offeredAgain {
		t.Error("the page still offers Create connection once the network has its connection")
	}
}

// consoleServes reports whether this instance's console has the screen id.
func consoleServes(t *testing.T, id string) bool {
	t.Helper()
	code, body := consoleDo(t, http.MethodGet, "/api/services", "")
	if code != http.StatusOK {
		t.Fatalf("list the console's services = %d: %s", code, body)
	}
	var s struct{ Services []struct{ ID string } }
	if err := json.Unmarshal([]byte(body), &s); err != nil {
		t.Fatalf("decode the console's services: %v: %s", err, body)
	}
	for _, sv := range s.Services {
		if sv.ID == id {
			return true
		}
	}
	return false
}

// psaConnectThroughTheConsole gives project's network a private services
// access connection where the instance serves Compute Engine, as a
// PRIVATE_SERVICE_ACCESS producer (Memorystore, Filestore) needs (#2482):
// unless the network has a connection already, it allocates the range
// name at address/prefix (Allocate IP range for private services access)
// and takes the network's Create connection, through the console API.
// It reports whether the instance serves Compute Engine.
func psaConnectThroughTheConsole(t *testing.T, project, network, name, address, prefix string) bool {
	t.Helper()
	if !consoleServes(t, "vpc-networks") {
		return false
	}
	q := "?project=" + url.QueryEscape(project)
	if _, peered := psaRangesAndPeering(t, project, network); peered {
		return true
	}
	act := func(service string, path []string, action string, values map[string]string) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"Path": path, "Action": action, "Values": values})
		if code, body := consoleDo(t, http.MethodPost, "/api/actions/"+service+q, string(b)); code != http.StatusOK {
			t.Fatalf("%s through the console API = %d: %s", action, code, body)
		}
	}
	act("vpc-addresses-internal", nil, "allocate-psa", map[string]string{"name": name, "network": network, "prefixLength": prefix, "address": address})
	act("vpc-networks", []string{network}, "psaconnect", map[string]string{"producer": "Google Cloud Platform", "ranges": name})
	if _, peered := psaRangesAndPeering(t, project, network); !peered {
		t.Fatalf("Create connection on %s left it unpeered", network)
	}
	return true
}
