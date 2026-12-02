//go:build browser

package browser

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// openRecordEdit opens the www record set's menu on a zone's page and
// chooses Edit.
const openRecordEdit = `[...document.querySelectorAll("#view tbody tr")].find((r) => r.textContent.includes("www."))
	.querySelector(".overflow-trigger").click();
	[...document.querySelectorAll("#view .overflow-item")].find((b) => b.textContent.trim() === "Edit").click()`

// openAddStandard clicks a zone page's Add standard.
const openAddStandard = `[...document.querySelectorAll("#view button")].find((b) => b.textContent.trim() === "Add standard" && b.getClientRects().length).click()`

// TestCloudDNSThroughTheBrowser2350 (#2350), in the compute shard: Cloud
// DNS's Create a DNS zone, a public zone made on its page and read back
// through the console API; the zone's page, Add standard making an A
// record set, its Edit (TTL and records) and Delete from the row's menu;
// the zone deleted from the list's row menu; the DNS server policies tab
// saying it is not available locally.
func TestCloudDNSThroughTheBrowser2350(t *testing.T) {
	needService(t, "netservices-dns-zones")
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	domain := "browser-" + strings.ToLower(strings.ReplaceAll(project, "_", "-")) + ".example.com."
	p := open(t)
	p.navigate("/net-services/dns/zones" + q)
	p.clickText("#view button", "Create a DNS zone")
	p.waitFor(`document.querySelector('input[name="f-zoneType-choice"][value="public"]') !== null`)
	p.eval(`document.querySelector('input[name="f-zoneType-choice"][value="public"]').click(); true`, nil)
	p.submitForm(map[string]string{"name": "browser-zone", "dnsName": domain, "description": "made on the page"}, "name")
	p.waitFor(`location.pathname.startsWith("/net-services/dns/zones") && ` + rowReady("browser-zone"))
	code, body := consoleDo(t, http.MethodGet, "/api/resources/netservices-dns-zones"+q, "")
	if code != http.StatusOK {
		t.Fatalf("list = %d: %s", code, body)
	}
	for _, want := range []string{`"DNS name":"` + domain + `"`, `"Type":"Public"`, `"Description":"made on the page"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the zone made on the page reads %s; want %s", body, want)
		}
	}
	p.navigate("/net-services/dns/zones/browser-zone" + q)
	p.waitFor(rowReady("SOA"))
	p.eval(openAddStandard+"; true", nil)
	p.submitForm(map[string]string{"dnsName": "www", "type": "A", "ttl": "300", "rrdatas": "192.0.2.1\n192.0.2.2"}, "dnsName")
	p.waitFor(`document.querySelector(".modal.is-open") === null && ` + rowReady("www."+domain))
	vmRowMenu(p, "www."+domain, "Edit", map[string]string{"ttl": "60", "rrdatas": "192.0.2.9"}, "")
	p.waitFor(`[...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes("192.0.2.9"))`)
	code, body = consoleDo(t, http.MethodGet, "/api/detail/netservices-dns-zones"+q+"&name=browser-zone", "")
	if code != http.StatusOK || !strings.Contains(body, `"TTL (seconds)":"60"`) || !strings.Contains(body, "192.0.2.9") || strings.Contains(body, "192.0.2.1") {
		t.Errorf("the edited record set = %d: %s", code, body)
	}
	vmRowMenu(p, "www."+domain, "Delete", nil, byButton)
	p.waitFor(`![...document.querySelectorAll("#view tbody tr")].some((r) => r.textContent.includes("www."))`)
	p.navigate("/net-services/dns/zones" + q)
	vmRowMenu(p, "browser-zone", "Delete", nil, byButton)
	p.waitFor(`!` + rowReady("browser-zone"))
}

// openAddRule clicks a response policy page's Add rule.
const openAddRule = `[...document.querySelectorAll("#view button")].find((b) => b.textContent.trim() === "Add rule" && b.getClientRects().length).click()`

// TestCloudDNSPoliciesThroughTheBrowser2350 (#2350, round 2): the DNS
// server policies tab's Create a DNS server policy, the policy read back
// through the console API, its page with In use by, its Delete from the
// list's row menu; the Response policies tab's Create a response policy,
// the policy's page, Add rule with local data, the rule read back, and
// the rule's and the policy's Delete.
func TestCloudDNSPoliciesThroughTheBrowser2350(t *testing.T) {
	needService(t, "netservices-dns-policies")
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	p := open(t)
	p.navigate("/net-services/dns/policies" + q)
	p.clickText("#view button", "Create a DNS server policy")
	p.submitForm(map[string]string{"name": "browser-pol", "description": "made on the page", "alternative": "10.0.0.2"}, "name")
	p.waitFor(`location.pathname.startsWith("/net-services/dns/policies") && ` + rowReady("browser-pol"))
	code, body := consoleDo(t, http.MethodGet, "/api/resources/netservices-dns-policies"+q, "")
	if code != http.StatusOK || !strings.Contains(body, `"Alternative DNS servers":"10.0.0.2"`) {
		t.Errorf("the policy made on the page = %d: %s", code, body)
	}
	p.navigate("/net-services/dns/policies/browser-pol" + q)
	p.waitFor(`document.querySelector("#view").textContent.includes("made on the page")`)
	p.navigate("/net-services/dns/policies" + q)
	vmRowMenu(p, "browser-pol", "Delete", nil, byButton)
	p.waitFor(`!` + rowReady("browser-pol"))

	p.navigate("/net-services/dns/response-policies" + q)
	p.clickText("#view button", "Create a response policy")
	p.submitForm(map[string]string{"name": "browser-rp", "description": "rp on the page"}, "name")
	p.waitFor(`location.pathname.startsWith("/net-services/dns/response-policies") && ` + rowReady("browser-rp"))
	p.navigate("/net-services/dns/response-policies/browser-rp" + q)
	p.waitFor(`[...document.querySelectorAll("#view button")].some((b) => b.textContent.trim() === "Add rule" && b.getClientRects().length)`)
	p.eval(openAddRule+"; true", nil)
	p.submitForm(map[string]string{"ruleName": "rule-a", "dnsName": "www.example.com", "rrdatas": "192.0.2.44"}, "ruleName")
	p.waitFor(`document.querySelector(".modal.is-open") === null && ` + rowReady("rule-a"))
	code, body = consoleDo(t, http.MethodGet, "/api/detail/netservices-dns-response-policies"+q+"&name=browser-rp", "")
	if code != http.StatusOK || !strings.Contains(body, "www.example.com.") || !strings.Contains(body, "192.0.2.44") {
		t.Errorf("the rule added on the page = %d: %s", code, body)
	}
	vmRowMenu(p, "rule-a", "Delete", nil, byButton)
	p.waitFor(`!` + rowReady("rule-a"))
	p.navigate("/net-services/dns/response-policies" + q)
	vmRowMenu(p, "browser-rp", "Delete", nil, byButton)
	p.waitFor(`!` + rowReady("browser-rp"))
}

// TestCloudDNSMeetsWCAG2350 (#2350): Cloud DNS's zones, Create a DNS
// zone, a zone's page, its Add standard and a record set's Edit dialogs,
// Create a DNS zone with forwarding chosen, the DNS server policies and
// Response policies tabs, their create pages, a policy's and a response
// policy's pages and Add rule meet WCAG (names, contrast in both
// themes, keyboard, motion, reflow).
func TestCloudDNSMeetsWCAG2350(t *testing.T) {
	needService(t, "netservices-dns-zones")
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/netservices-dns-zones"+q,
		`{"zoneType":"public","name":"a11y-zone","dnsName":"a11y.example.com.","description":"a11y"}`); code != http.StatusOK {
		t.Fatalf("create a zone through the console API = %d: %s", code, body)
	}
	b, _ := json.Marshal(map[string]any{"Path": []string{"a11y-zone"}, "Action": "addrecord",
		"Values": map[string]string{"dnsName": "www", "type": "A", "ttl": "300", "rrdatas": "192.0.2.1"}})
	if code, body := consoleDo(t, http.MethodPost, "/api/actions/netservices-dns-zones"+q, string(b)); code != http.StatusOK {
		t.Fatalf("add a record set through the console API = %d: %s", code, body)
	}
	pages := listAndCreate("Cloud DNS", "/net-services/dns/zones", project)
	zone := "/net-services/dns/zones/a11y-zone" + q
	pages = append(pages,
		a11yPage{"zone page", zone, rowReady("www.a11y.example.com."), ""},
		a11yPage{"add standard dialog", zone, rowReady("www.a11y.example.com."), openAddStandard},
		a11yPage{"edit record set dialog", zone, rowReady("www.a11y.example.com."), openRecordEdit},
		a11yPage{"forwarding zone create", "/net-services/dns/zones/create" + q,
			`document.querySelector('input[name="f-privateKind-choice"][value="forwarding"]') !== null`,
			`document.querySelector('input[name="f-privateKind-choice"][value="forwarding"]').click()`})
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/netservices-dns-response-policies"+q,
		`{"name":"a11y-rp","description":"a11y"}`); code != http.StatusOK {
		t.Fatalf("create a response policy through the console API = %d: %s", code, body)
	}
	if code, body := consoleDo(t, http.MethodPost, "/api/resources/netservices-dns-policies"+q,
		`{"name":"a11y-pol","description":"a11y","inbound":"true"}`); code != http.StatusOK {
		t.Fatalf("create a policy through the console API = %d: %s", code, body)
	}
	rpPage := "/net-services/dns/response-policies/a11y-rp" + q
	pages = append(pages, listAndCreate("DNS server policies", "/net-services/dns/policies", project)...)
	pages = append(pages, listAndCreate("Response policies", "/net-services/dns/response-policies", project)...)
	pages = append(pages,
		a11yPage{"policy page", "/net-services/dns/policies/a11y-pol" + q, settled, ""},
		a11yPage{"response policy page", rpPage, settled, ""},
		a11yPage{"add rule dialog", rpPage, `[...document.querySelectorAll("#view button")].some((b) => b.textContent.trim() === "Add rule" && b.getClientRects().length)`, openAddRule})
	auditScreens(t, pages)
}
