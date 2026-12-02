//go:build browser

package browser

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestVPNAndInterconnectThroughTheBrowser2383 (#2383), in the vpcvms
// shard: Network Connectivity's VPN page and its tabs. Create a VPN gateway
// makes two HA VPN gateways and a Classic one on the Cloud VPN gateways
// tab; a router made on its page; Create a VPN makes a tunnel each way
// between the HA gateways with one IKE pre-shared key, which the Cloud VPN
// tunnels tab lists Established; Create a peer VPN gateway on its tab; the
// Interconnect page orders a Dedicated connection (Unprovisioned) and its
// VLAN attachments tab makes a Partner attachment
// whose pairing key the list shows; everything is deleted from its row's
// menu.
func TestVPNAndInterconnectThroughTheBrowser2383(t *testing.T) {
	needService(t, "hybrid-vpn-tunnels")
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
	p := open(t)

	p.navigate("/hybrid/vpn/list/gateways" + q)
	for _, g := range []string{"browser-gw-a", "browser-gw-b"} {
		p.clickText("#view button", "Create VPN gateway")
		p.submitForm(map[string]string{"name": g, "network": "default", "region": "us-central1"}, "name")
		p.waitFor(`location.pathname === "/hybrid/vpn/list/gateways" && ` + rowReady(g))
	}
	p.clickText("#view button", "Create VPN gateway")
	p.submitForm(map[string]string{"vpnType": "CLASSIC", "name": "browser-classic", "network": "default", "region": "us-central1"}, "name")
	p.waitFor(`location.pathname === "/hybrid/vpn/list/gateways" && ` + rowReady("browser-classic"))
	if body := list("hybrid-vpn-gateways"); !strings.Contains(body, `"VPN gateway type":"High availability"`) || !strings.Contains(body, `"VPN gateway type":"Classic"`) {
		t.Errorf("the gateways made on the page read %s", body)
	}

	// ASN 16550: the Partner attachment made below on this router needs it
	// (network-connectivity/docs/interconnect/how-to/partner/creating-vlan-attachments).
	p.navigate("/hybrid/routers/list" + q)
	p.clickText("#view button", "Create router")
	p.submitForm(map[string]string{"name": "browser-vpn-router", "network": "default", "region": "us-central1", "asn": "16550"}, "name")
	p.waitFor(`location.pathname === "/hybrid/routers/list" && ` + rowReady("browser-vpn-router"))

	p.navigate("/hybrid/vpn/list/tunnels" + q)
	for _, side := range [][2]string{{"a", "b"}, {"b", "a"}} {
		p.clickText("#view button", "Create VPN connection")
		p.submitForm(map[string]string{"name": "browser-tunnel-" + side[0], "gateway": "us-central1/browser-gw-" + side[0],
			"peerGcpGateway": "us-central1/browser-gw-" + side[1], "router": "us-central1/browser-vpn-router",
			"sharedSecret": "browser-test-secret"}, "name")
		p.waitFor(`location.pathname === "/hybrid/vpn/list/tunnels" && ` + rowReady("browser-tunnel-"+side[0]))
	}
	if body := list("hybrid-vpn-tunnels"); !strings.Contains(body, `"Peer VPN gateway":"browser-gw-b"`) || strings.Contains(body, "browser-test-secret") {
		t.Errorf("the tunnels made on the page read %s", body)
	}

	p.navigate("/hybrid/vpn/list/peerGateways" + q)
	p.clickText("#view button", "Create peer VPN gateway")
	p.submitForm(map[string]string{"name": "browser-onprem", "ip0": "192.0.2.40"}, "name")
	p.waitFor(`location.pathname === "/hybrid/vpn/list/peerGateways" && ` + rowReady("browser-onprem"))

	p.navigate("/hybrid/interconnects/list/connections" + q)
	p.clickText("#view button", "Order connection")
	p.submitForm(map[string]string{"name": "browser-ic", "customerName": "Browser test"}, "name")
	p.waitFor(`location.pathname === "/hybrid/interconnects/list/connections" && ` + rowReady("browser-ic"))
	if body := list("hybrid-interconnects"); !strings.Contains(body, "Unprovisioned") {
		t.Errorf("the connection ordered on the page reads %s", body)
	}
	vmRowMenu(p, "browser-ic", "Delete", nil, byButton)
	p.waitFor(`!(` + rowReady("browser-ic") + `)`)

	p.navigate("/hybrid/interconnects/list/attachments" + q)
	p.clickText("#view button", "Add VLAN attachment")
	p.submitForm(map[string]string{"name": "browser-vlan", "router": "us-central1/browser-vpn-router"}, "name")
	p.waitFor(`location.pathname === "/hybrid/interconnects/list/attachments" && ` + rowReady("browser-vlan"))
	if body := list("hybrid-interconnect-attachments"); !strings.Contains(body, `/us-central1/1"`) || !strings.Contains(body, "Pending partner") {
		t.Errorf("the attachment made on the page reads %s", body)
	}

	vmRowMenu(p, "browser-vlan", "Delete", nil, byButton)
	p.waitFor(`!(` + rowReady("browser-vlan") + `)`)
	p.navigate("/hybrid/vpn/list/peerGateways" + q)
	vmRowMenu(p, "browser-onprem", "Delete", nil, byButton)
	p.waitFor(`!(` + rowReady("browser-onprem") + `)`)
	p.navigate("/hybrid/vpn/list/tunnels" + q)
	for _, n := range []string{"browser-tunnel-a", "browser-tunnel-b"} {
		vmRowMenu(p, n, "Delete", nil, byButton)
		p.waitFor(`!(` + rowReady(n) + `)`)
	}
	p.navigate("/hybrid/vpn/list/gateways" + q)
	for _, n := range []string{"browser-gw-a", "browser-gw-b", "browser-classic"} {
		vmRowMenu(p, n, "Delete", nil, byButton)
		p.waitFor(`!(` + rowReady(n) + `)`)
	}
}

// TestVPNAndInterconnectMeetWCAG2383 (#2383): the VPN page's three tabs,
// the Interconnect page's two and their create pages meet WCAG (contrast
// in both themes, keyboard, names, motion, reflow).
func TestVPNAndInterconnectMeetWCAG2383(t *testing.T) {
	needService(t, "hybrid-vpn-tunnels")
	project := servedProject(t)
	var pages []a11yPage
	pages = append(pages, listAndCreate("Cloud VPN tunnels", "/hybrid/vpn/list/tunnels", project)...)
	pages = append(pages, listAndCreate("Cloud VPN gateways", "/hybrid/vpn/list/gateways", project)...)
	pages = append(pages, listAndCreate("Peer VPN gateways", "/hybrid/vpn/list/peerGateways", project)...)
	pages = append(pages, listAndCreate("Physical connections", "/hybrid/interconnects/list/connections", project)...)
	pages = append(pages, listAndCreate("VLAN attachments", "/hybrid/interconnects/list/attachments", project)...)
	auditScreens(t, pages)
}

// TestOnPremSitesThroughTheBrowser2383 (#2383, round 2): Management tools
// > On-premises sites creates a site from its form (a static tunnel and a
// host), lists it with its tunnel and network, opens its page with its
// Tunnels and Hosts, and deletes it from its row's menu; the page and its
// create page meet WCAG.
func TestOnPremSitesThroughTheBrowser2383(t *testing.T) {
	needService(t, "onprem-sites")
	p := open(t)
	p.navigate("/onprem-sites")
	p.clickText("#view button", "Create on-premises site")
	p.submitForm(map[string]string{"name": "browser-site", "interfaces": "198.51.100.240", "network": "192.168.240.0/24",
		"tunnels": "t0 34.9.9.9 browser-site-secret 10.240.0.0/24", "hosts": "h1 192.168.240.10"}, "name")
	p.waitFor(`location.pathname === "/onprem-sites" && ` + rowReady("browser-site"))
	code, body := consoleDo(t, http.MethodGet, "/api/resources/onprem-sites", "")
	if code != http.StatusOK || !strings.Contains(body, `"Network":"192.168.240.0/24"`) || !strings.Contains(body, "t0: ") ||
		strings.Contains(body, "browser-site-secret") {
		t.Errorf("the site made on the page reads %d %s", code, body)
	}
	code, body = consoleDo(t, http.MethodGet, "/api/detail/onprem-sites?name=browser-site", "")
	if code != http.StatusOK || !strings.Contains(body, `"Tunnels"`) || !strings.Contains(body, `"h1"`) || strings.Contains(body, "browser-site-secret") {
		t.Errorf("the site's page reads %d %s", code, body)
	}
	auditScreens(t, listAndCreate("On-premises sites", "/onprem-sites", ""))
	p.navigate("/onprem-sites")
	vmRowMenu(p, "browser-site", "Delete", nil, byButton)
	p.waitFor(`!(` + rowReady("browser-site") + `)`)
}

// TestInterconnectSiteThroughTheBrowser2383 (#2383, round 3): a Dedicated
// connection ordered on the Interconnect page opens on its page
// Unprovisioned; an on-premises site made on its page, cross-connected to
// it with a VLAN attachment line, shows the attachment on its page, and
// the connection's page turns Active with its circuit up (its Circuits
// tab); both pages meet WCAG; both are deleted from their rows' menus.
func TestInterconnectSiteThroughTheBrowser2383(t *testing.T) {
	needService(t, "hybrid-interconnects")
	needService(t, "onprem-sites")
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	p := open(t)
	p.navigate("/hybrid/interconnects/list/connections" + q)
	p.clickText("#view button", "Order connection")
	p.submitForm(map[string]string{"name": "browser-ic3", "customerName": "Browser test"}, "name")
	p.waitFor(`location.pathname === "/hybrid/interconnects/list/connections" && ` + rowReady("browser-ic3"))
	detail := "/hybrid/interconnects/list/connections/browser-ic3" + q
	p.navigate(detail)
	p.waitFor(`document.querySelector("#view") && document.querySelector("#view").textContent.includes("Unprovisioned")`)

	att := "projects/" + project + "/regions/us-central1/interconnectAttachments/browser-vlan3"
	p.navigate("/onprem-sites")
	p.clickText("#view button", "Create on-premises site")
	p.submitForm(map[string]string{"name": "browser-dc", "network": "192.168.241.0/24",
		"crossConnects": "projects/" + project + "/global/interconnects/browser-ic3",
		"attachments":   "a0 " + att + " 100 169.254.241.2/29 169.254.241.1 64514"}, "name")
	p.waitFor(`location.pathname === "/onprem-sites" && ` + rowReady("browser-dc"))
	code, body := consoleDo(t, http.MethodGet, "/api/detail/onprem-sites?name=browser-dc", "")
	if code != http.StatusOK || !strings.Contains(body, `"VLAN attachments"`) || !strings.Contains(body, att) {
		t.Errorf("the site's page reads %d %s", code, body)
	}
	// The site's router starts: the connection is provisioned.
	for deadline := time.Now().Add(4 * time.Minute); ; time.Sleep(3 * time.Second) {
		code, body = consoleDo(t, http.MethodGet, "/api/detail/hybrid-interconnects?project="+url.QueryEscape(project)+"&name=browser-ic3", "")
		if code == http.StatusOK && strings.Contains(body, `"Circuits"`) && strings.Contains(body, "GCP-") && strings.Contains(body, "dBm (Ok)") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the connection's page reads %d %s", code, body)
		}
	}
	p.navigate(detail)
	p.waitFor(`document.querySelector("#view") && document.querySelector("#view").textContent.includes("GCP-")`)
	auditScreens(t, []a11yPage{screen("Interconnect connection details", "/hybrid/interconnects/list/connections/browser-ic3", project),
		screen("On-premises site details", "/onprem-sites/browser-dc", "")})
	p.navigate("/onprem-sites")
	vmRowMenu(p, "browser-dc", "Delete", nil, byButton)
	p.waitFor(`!(` + rowReady("browser-dc") + `)`)
	p.navigate("/hybrid/interconnects/list/connections" + q)
	vmRowMenu(p, "browser-ic3", "Delete", nil, byButton)
	p.waitFor(`!(` + rowReady("browser-ic3") + `)`)
}
