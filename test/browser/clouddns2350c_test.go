//go:build browser

package browser

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// TestCloudDNSRound3ThroughTheBrowser2350 (#2350, round 3): Create a DNS
// zone with DNSSEC On, the list's DNSSEC column and the zone's Registrar
// setup with its DS record and its Permissions tab; Add standard with a
// weighted round robin routing policy, its row's Routing policy; the
// Outbound endpoints tab with its note and Create outbound endpoint.
func TestCloudDNSRound3ThroughTheBrowser2350(t *testing.T) {
	needService(t, "netservices-dns-zones")
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	domain := "r3-" + strings.ToLower(strings.ReplaceAll(project, "_", "-")) + ".example.com."
	p := open(t)
	p.navigate("/net-services/dns/zones/create" + q)
	p.waitFor(`document.querySelector('input[name="f-zoneType-choice"][value="public"]') !== null`)
	p.eval(`document.querySelector('input[name="f-zoneType-choice"][value="public"]').click(); true`, nil)
	p.submitForm(map[string]string{"name": "browser-signed", "dnsName": domain, "dnssec": "on"}, "name")
	p.waitFor(`location.pathname.startsWith("/net-services/dns/zones") && ` + rowReady("browser-signed"))
	code, body := consoleDo(t, http.MethodGet, "/api/resources/netservices-dns-zones"+q, "")
	if code != http.StatusOK || !strings.Contains(body, `"DNSSEC":"On"`) {
		t.Fatalf("the signed zone's row = %d: %s", code, body)
	}
	p.navigate("/net-services/dns/zones/browser-signed" + q)
	p.waitFor(`document.querySelector("#view").textContent.includes("Registrar setup") && document.querySelector("#view").textContent.includes(" DS ")`)
	p.waitFor(`[...document.querySelectorAll("#view [role=tab], #view .tab, #view button")].some((b) => b.textContent.trim() === "Permissions")`)
	p.eval(openAddStandard+"; true", nil)
	p.submitForm(map[string]string{"dnsName": "wrr", "type": "A", "ttl": "300", "routingPolicy": "wrr", "policyItems": "1: 192.0.2.1\n0: 192.0.2.2"}, "dnsName")
	p.waitFor(`document.querySelector(".modal.is-open") === null && ` + rowReady("wrr."+domain))
	p.waitFor(`[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes("Weighted round robin"))`)
	code, body = consoleDo(t, http.MethodGet, "/api/detail/netservices-dns-zones"+q+"&name=browser-signed", "")
	if code != http.StatusOK || !strings.Contains(body, "1: 192.0.2.1") {
		t.Errorf("the weighted record set = %d: %s", code, body)
	}

	p.navigate("/net-services/dns/outbound-endpoints" + q)
	p.waitFor(`document.querySelector("#view").textContent.includes("proxy-only subnet")`)
	p.clickText("#view button", "Create outbound endpoint")
	p.waitFor(`document.querySelector("#f-subnetwork") !== null`)
}

// TestCloudDNSRound3MeetsWCAG2350 (#2350, round 3): a signed zone's page
// with its Registrar setup, Add standard, a geo-based record set's Edit
// with its routing policy's fields,
// Create a DNS zone with Managed reverse lookup zone chosen, and the
// Outbound endpoints tab and its create page meet WCAG.
func TestCloudDNSRound3MeetsWCAG2350(t *testing.T) {
	needService(t, "netservices-dns-zones")
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/netservices-dns-zones"+q,
		`{"zoneType":"public","name":"a11y-signed","dnsName":"a11y-signed.example.com.","description":"a11y","dnssec":"on"}`); code != http.StatusOK {
		t.Fatalf("create a signed zone through the console API = %d: %s", code, body)
	}
	b, _ := json.Marshal(map[string]any{"Path": []string{"a11y-signed"}, "Action": "addrecord",
		"Values": map[string]string{"dnsName": "www", "type": "A", "ttl": "300", "routingPolicy": "geo", "policyItems": "us-central1: 192.0.2.1"}})
	if code, body := consoleDo(t, http.MethodPost, "/api/actions/netservices-dns-zones"+q, string(b)); code != http.StatusOK {
		t.Fatalf("add a geo record set through the console API = %d: %s", code, body)
	}
	zone := "/net-services/dns/zones/a11y-signed" + q
	pages := []a11yPage{
		{"signed zone page", zone, rowReady("www.a11y-signed.example.com."), ""},
		{"add standard", zone, rowReady("www.a11y-signed.example.com."), openAddStandard},
		{"edit a geo-based record set", zone, rowReady("www.a11y-signed.example.com."), openRecordEdit},
		{"reverse zone create", "/net-services/dns/zones/create" + q,
			`document.querySelector('input[name="f-privateKind-choice"][value="reverse"]') !== null`,
			`document.querySelector('input[name="f-privateKind-choice"][value="reverse"]').click()`},
	}
	pages = append(pages, listAndCreate("Outbound endpoints", "/net-services/dns/outbound-endpoints", project)...)
	auditScreens(t, pages)
}
