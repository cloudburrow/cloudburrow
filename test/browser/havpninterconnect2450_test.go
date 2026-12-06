//go:build browser

package browser

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TestHAVPNOverInterconnectThroughTheBrowser2450 (#2450), in the vpcvms
// shard: HA VPN over Cloud Interconnect made on the console's pages only.
// Create a router makes a plain Cloud Router and an encrypted one (Only use
// this Cloud Router for Cloud Interconnect with encryption); IP addresses'
// Reserve internal static IP address reserves two IPsec Interconnect
// ranges; the Interconnect page orders a Dedicated connection and adds two
// IPsec VLAN attachments on the encrypted router, each with its range (the
// encrypted wizard, one attachment a form, #2465), and
// each attachment's page configures its BGP session; Create VPN gateway
// puts an HA VPN gateway on the two attachments; a peer VPN gateway names
// the on-premises site's VPN device addresses; Create VPN connection makes
// a tunnel from each interface, and each tunnel's page configures its BGP
// session; On-premises sites makes the site that ends the attachments and
// the tunnels. Then, through the console's API and the Compute Engine API,
// both tunnels are Established with their BGP sessions up, the site's
// network learned over them; the pages of the gateway, an attachment and the
// encrypted router show what was made and meet WCAG; everything is deleted.
func TestHAVPNOverInterconnectThroughTheBrowser2450(t *testing.T) {
	needService(t, "hybrid-vpn-tunnels")
	needService(t, "onprem-sites")
	caddr := endpoint(t, envBDRCompute)
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	const region = "us-central1"
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e5)
	site := "hvi-site-" + sfx
	const lan = "192.168.62.0/24"
	device := []string{"192.168.236.1", "192.168.236.2"}
	const siteASN, plainASN, encASN = 65062, 64662, 64663
	act := func(provider, action string, path []string, values map[string]string) (int, string) {
		b, _ := json.Marshal(map[string]any{"Path": path, "Action": action, "Values": values})
		return consoleDo(t, http.MethodPost, "/api/actions/"+provider+q, string(b))
	}
	t.Cleanup(func() { act("onprem-sites", "delete", []string{site}, nil) })
	list := func(service string) string {
		t.Helper()
		code, body := consoleDo(t, http.MethodGet, "/api/resources/"+service+q, "")
		if code != http.StatusOK {
			t.Fatalf("list %s = %d: %s", service, code, body)
		}
		return body
	}
	p := open(t)

	// Cloud Routers: the tunnels' router and the attachments' encrypted one.
	p.navigate("/hybrid/routers/list" + q)
	p.clickText("#view button", "Create router")
	p.submitForm(map[string]string{"name": "hvi-router", "network": "default", "region": region, "asn": fmt.Sprint(plainASN)}, "name")
	p.waitFor(`location.pathname === "/hybrid/routers/list" && ` + rowReady("hvi-router"))
	p.clickText("#view button", "Create router")
	p.submitForm(map[string]string{"name": "hvi-enc", "network": "default", "region": region, "asn": fmt.Sprint(encASN),
		"encryptedInterconnectRouter": "true"}, "name")
	p.waitFor(`location.pathname === "/hybrid/routers/list" && ` + rowReady("hvi-enc"))
	if r := computeDo(t, caddr, "GET", project, "regions/"+region+"/routers/hvi-enc", nil); r["encryptedInterconnectRouter"] != true {
		t.Fatalf("the encrypted router made on the page reads %v", r)
	}
	if r := computeDo(t, caddr, "GET", project, "regions/"+region+"/routers/hvi-router", nil); r["encryptedInterconnectRouter"] == true {
		t.Fatalf("the plain router made on the page reads %v", r)
	}

	// IP addresses: the two IPsec Interconnect ranges.
	p.navigate("/networking/addresses/internal" + q)
	ranges := []string{"192.168.237.0", "192.168.237.8"}
	for i, a := range ranges {
		vpcListAction(p, "reserve-internal", map[string]string{"name": fmt.Sprintf("hvi-range-%d", i), "network": "default", "region": region,
			"purpose": "IPsec Interconnect", "rangeAddress": a, "prefixLength": "29"})
	}
	p.waitFor(rowReady("hvi-range-0") + " && " + rowReady("hvi-range-1"))
	if body := list("vpc-addresses-internal"); strings.Count(body, `"Purpose":"IPSEC_INTERCONNECT"`) != 2 || !strings.Contains(body, ranges[1]+"/29") {
		t.Fatalf("the ranges reserved on the page read %s", body)
	}

	// Interconnect: a Dedicated connection and its two encrypted attachments.
	p.navigate("/hybrid/interconnects/list/connections" + q)
	p.clickText("#view button", "Order connection")
	p.submitForm(map[string]string{"name": "hvi-ic", "customerName": "Browser test"}, "name")
	p.waitFor(`location.pathname === "/hybrid/interconnects/list/connections" && ` + rowReady("hvi-ic"))
	atts := []string{"hvi-att-0", "hvi-att-1"}
	p.navigate("/hybrid/interconnects/list/attachments" + q)
	// One attachment a form (#2465: the encrypted wizard's VLAN attachment
	// 2 left blank), on the router and the ranges made on their own pages;
	// each goes on to its Configure HA VPN, left for Create VPN gateway.
	for i, n := range atts {
		p.navigate("/hybrid/interconnects/list/attachments" + q)
		p.clickText("#view button", "Add VLAN attachment")
		p.waitFor(`document.querySelector('input[name="f-encryption-choice"][value="IPSEC"]') !== null`)
		p.eval(`(() => { document.querySelector('input[name="f-encryption-choice"][value="IPSEC"]').click(); return true; })()`, nil)
		p.submitForm(map[string]string{"type": "DEDICATED", "network": "default", "encryptedRouter": region + "/hvi-enc", "attachment1Name": n,
			"attachment1Interconnect": "hvi-ic", "attachment1Vlan": fmt.Sprint(461 + i), "attachment2Name": "", "mtu": "1440", "encryption": "IPSEC",
			"gatewayAddresses": "INTERNAL", "attachment1Range": fmt.Sprintf("%s/hvi-range-%d", region, i)}, "network")
		p.waitForWithin(fmt.Sprintf(`location.pathname === %q && document.querySelector("#f-gatewayName") !== null`,
			"/hybrid/interconnects/list/attachments/"+region+"/"+n), time.Minute)
	}
	type attachment struct{ customer, cloudRouter, vlan string }
	var got []attachment
	for i, n := range atts {
		a := computeDo(t, caddr, "GET", project, "regions/"+region+"/interconnectAttachments/"+n, nil)
		rs, _ := a["ipsecInternalAddresses"].([]any)
		if a["encryption"] != "IPSEC" || len(rs) != 1 || !strings.HasSuffix(fmt.Sprint(rs[0]), fmt.Sprintf("/addresses/hvi-range-%d", i)) {
			t.Fatalf("attachment %s made on the page reads %v", n, a)
		}
		cr, _, _ := strings.Cut(fmt.Sprint(a["cloudRouterIpAddress"]), "/")
		got = append(got, attachment{fmt.Sprint(a["customerRouterIpAddress"]), cr, fmt.Sprint(a["vlanTag8021q"])})
		// The attachment's page: Configure BGP session, to the site's router.
		p.navigate("/hybrid/interconnects/list/attachments/" + region + "/" + n + q)
		p.waitFor(`document.querySelector("#view") && document.querySelector("#view").textContent.includes("IPsec")`)
		p.pageAction("Configure BGP session", map[string]string{"peerName": "hvi-att-peer-" + fmt.Sprint(i), "peerAsn": fmt.Sprint(siteASN)}, "")
	}

	// Cloud VPN gateways: the HA VPN gateway on the two attachments.
	p.navigate("/hybrid/vpn/list/gateways" + q)
	p.clickText("#view button", "Create VPN gateway")
	p.submitForm(map[string]string{"name": "hvi-gw", "network": "default", "region": region, "overInterconnect": "true",
		"attachment0": region + "/" + atts[0], "attachment1": region + "/" + atts[1]}, "name")
	p.waitFor(`location.pathname === "/hybrid/vpn/list/gateways" && ` + rowReady("hvi-gw"))
	g := computeDo(t, caddr, "GET", project, "regions/"+region+"/vpnGateways/hvi-gw", nil)
	var gwIPs []string
	for i, e := range g["vpnInterfaces"].([]any) {
		in, _ := e.(map[string]any)
		if !strings.HasSuffix(fmt.Sprint(in["interconnectAttachment"]), "/interconnectAttachments/"+atts[i]) || in["ipAddress"] != ranges[i] {
			t.Fatalf("the gateway made on the page reads %v", g)
		}
		gwIPs = append(gwIPs, fmt.Sprint(in["ipAddress"]))
	}

	// The peer VPN gateway: the site's VPN device addresses.
	p.navigate("/hybrid/vpn/list/peerGateways" + q)
	p.clickText("#view button", "Create peer VPN gateway")
	p.submitForm(map[string]string{"name": "hvi-peer", "interfaces": "2", "ip0": device[0], "ip1": device[1]}, "name")
	p.waitFor(`location.pathname === "/hybrid/vpn/list/peerGateways" && ` + rowReady("hvi-peer"))

	// Cloud VPN tunnels: one from each interface, each with its BGP session.
	tuns := []string{"hvi-tunnel-0", "hvi-tunnel-1"}
	p.navigate("/hybrid/vpn/list/tunnels" + q)
	for i, n := range tuns {
		p.clickText("#view button", "Create VPN connection")
		p.submitForm(map[string]string{"name": n, "gateway": region + "/hvi-gw", "interface": fmt.Sprint(i), "peerType": "external",
			"peerExternalGateway": "hvi-peer", "peerExternalGatewayInterface": fmt.Sprint(i), "router": region + "/hvi-router",
			"sharedSecret": fmt.Sprintf("hvi-browser-secret-%d", i)}, "name")
		p.waitFor(`location.pathname === "/hybrid/vpn/list/tunnels" && ` + rowReady(n))
	}
	for i, n := range tuns {
		p.navigate("/hybrid/vpn/list/tunnels/" + region + "/" + n + q)
		p.waitFor(`document.querySelector("#view") && document.querySelector("#view").textContent.includes("VPN tunnel details")`)
		p.pageAction("Configure BGP session", map[string]string{"peerName": "hvi-tun-peer-" + fmt.Sprint(i), "peerAsn": fmt.Sprint(siteASN),
			"ipAddress": fmt.Sprintf("169.254.%d.1", 62+i), "peerIpAddress": fmt.Sprintf("169.254.%d.2", 62+i)}, "")
	}

	// On-premises sites: the site's router ends both attachments and both
	// tunnels, from its VPN device addresses, at Google's smallest payload MTU.
	var attLines, tunLines []string
	for i, a := range got {
		attLines = append(attLines, fmt.Sprintf("a%d projects/%s/regions/%s/interconnectAttachments/%s %s %s %s %d", i, project, region, atts[i],
			a.vlan, a.customer, a.cloudRouter, encASN))
		tunLines = append(tunLines, fmt.Sprintf("t%d %s hvi-browser-secret-%d 169.254.%d.2/30 169.254.%d.1 %d interface=%s mtu=1354", i, gwIPs[i], i,
			62+i, 62+i, plainASN, device[i]))
	}
	p.navigate("/onprem-sites")
	p.clickText("#view button", "Create on-premises site")
	p.submitForm(map[string]string{"name": site, "interfaces": strings.Join(device, ","), "network": lan, "asn": fmt.Sprint(siteASN),
		"advertise": lan + ",192.168.236.0/29", "crossConnects": "projects/" + project + "/global/interconnects/hvi-ic",
		"attachments": strings.Join(attLines, "\n"), "tunnels": strings.Join(tunLines, "\n"), "hosts": "web 192.168.62.10"}, "name")
	p.waitFor(`location.pathname === "/onprem-sites" && ` + rowReady(site))

	// Both tunnels Established and their BGP sessions up, the site's
	// network learned over them.
	for deadline := time.Now().Add(10 * time.Minute); ; time.Sleep(5 * time.Second) {
		body := list("hybrid-vpn-tunnels")
		st := computeDo(t, caddr, "GET", project, "regions/"+region+"/routers/hvi-router/getRouterStatus", nil)
		res, _ := st["result"].(map[string]any)
		up := 0
		ps, _ := res["bgpPeerStatus"].([]any)
		for _, e := range ps {
			if m, _ := e.(map[string]any); m["status"] == "UP" {
				up++
			}
		}
		learned := false
		br, _ := res["bestRoutes"].([]any)
		for _, e := range br {
			m, _ := e.(map[string]any)
			learned = learned || (m["destRange"] == lan && fmt.Sprint(m["nextHopVpnTunnel"]) != "" && m["nextHopVpnTunnel"] != nil)
		}
		if strings.Count(body, `"VPN tunnel status":"Established"`) == 2 && strings.Count(body, `"BGP session status":"BGP established"`) == 2 && up == 2 && learned {
			break
		}
		if time.Now().After(deadline) {
			_, sb := consoleDo(t, http.MethodGet, "/api/detail/onprem-sites?name="+site, "")
			t.Fatalf("the tunnels made on the pages: %s; the router's status: %v; the site: %s", body, st, sb)
		}
	}
	p.navigate("/hybrid/vpn/list/tunnels" + q)
	p.waitFor(fmt.Sprintf(`[...document.querySelectorAll("#view tbody tr")].filter((r) => r.textContent.includes("hvi-tunnel-") && r.textContent.includes("BGP established")).length === 2`))

	// The pages show what was made, and meet WCAG.
	code, body := consoleDo(t, http.MethodGet, "/api/detail/hybrid-vpn-gateways"+q+"&name=vpnGateways&name="+region+"&name=hvi-gw", "")
	if code != http.StatusOK || !strings.Contains(body, "interface 0: "+atts[0]) || !strings.Contains(body, "interface 1: "+atts[1]) || !strings.Contains(body, ranges[0]) {
		t.Errorf("the gateway's page reads %d %s", code, body)
	}
	code, body = consoleDo(t, http.MethodGet, "/api/detail/hybrid-interconnect-attachments"+q+"&name="+region+"&name="+atts[0], "")
	if code != http.StatusOK || !strings.Contains(body, `"IPsec"`) || !strings.Contains(body, "hvi-range-0") {
		t.Errorf("the attachment's page reads %d %s", code, body)
	}
	code, body = consoleDo(t, http.MethodGet, "/api/detail/hybrid-routers"+q+"&name="+region+"&name=hvi-enc", "")
	if code != http.StatusOK || !strings.Contains(body, `"Cloud Interconnect with encryption","value":"Yes"`) && !strings.Contains(body, `"Cloud Interconnect with encryption","Value":"Yes"`) {
		t.Errorf("the encrypted router's page reads %d %s", code, body)
	}
	auditScreens(t, []a11yPage{
		screen("an HA VPN gateway over Cloud Interconnect", "/hybrid/vpn/list/gateways/vpnGateways/"+region+"/hvi-gw", project),
		screen("an encrypted VLAN attachment", "/hybrid/interconnects/list/attachments/"+region+"/"+atts[0], project),
		screen("an encrypted Cloud Router", "/hybrid/routers/list/"+region+"/hvi-enc", project),
		screen("IP addresses with IPsec Interconnect ranges", "/networking/addresses/internal", project),
	})

	// Everything, deleted from its row's menu.
	p.navigate("/onprem-sites")
	vmRowMenu(p, site, "Delete", nil, byButton)
	p.waitFor(`!(` + rowReady(site) + `)`)
	p.navigate("/hybrid/vpn/list/tunnels" + q)
	for _, n := range tuns {
		vmRowMenu(p, n, "Delete", nil, byButton)
		p.waitFor(`!(` + rowReady(n) + `)`)
	}
	p.navigate("/hybrid/vpn/list/gateways" + q)
	vmRowMenu(p, "hvi-gw", "Delete", nil, byButton)
	p.waitFor(`!(` + rowReady("hvi-gw") + `)`)
	p.navigate("/hybrid/vpn/list/peerGateways" + q)
	vmRowMenu(p, "hvi-peer", "Delete", nil, byButton)
	p.waitFor(`!(` + rowReady("hvi-peer") + `)`)
	p.navigate("/hybrid/interconnects/list/attachments" + q)
	for _, n := range atts {
		vmRowMenu(p, n, "Delete", nil, byButton)
		p.waitFor(`!(` + rowReady(n) + `)`)
	}
	p.navigate("/hybrid/interconnects/list/connections" + q)
	vmRowMenu(p, "hvi-ic", "Delete", nil, byButton)
	p.waitFor(`!(` + rowReady("hvi-ic") + `)`)
}

// TestHAVPNOverInterconnectMeetWCAG2450 (#2450): the create pages HA VPN
// over Cloud Interconnect adds to (Create a router with its encryption
// option, Add VLAN attachments with Encryption and the IPsec range, Create
// a VPN gateway with its VLAN attachments), each with its new fields
// shown, meet WCAG (contrast in both themes, keyboard, names, motion,
// reflow at 320px).
func TestHAVPNOverInterconnectMeetWCAG2450(t *testing.T) {
	needService(t, "hybrid-vpn-tunnels")
	project := servedProject(t)
	show := func(name, path, js string) a11yPage {
		s := screen(name, path, project)
		s.ready += ` && document.querySelector("#f-name") !== null`
		s.then = js
		return s
	}
	check := `{ const c = document.querySelector("#f-%s"); if (c && !c.checked) { c.click(); } }`
	radio := `{ const r = document.querySelector('input[name="f-%s-choice"][value="%s"]'); if (r && !r.checked) { r.click(); } }`
	auditScreens(t, []a11yPage{
		show("Create a router, encrypted", "/hybrid/routers/list/create", fmt.Sprintf(check, "encryptedInterconnectRouter")),
		show("Add VLAN attachments, IPsec", "/hybrid/interconnects/list/attachments/create",
			fmt.Sprintf(radio, "type", "DEDICATED")+fmt.Sprintf(radio, "encryption", "IPSEC")),
		show("Create a VPN gateway over Cloud Interconnect", "/hybrid/vpn/list/gateways/create", fmt.Sprintf(check, "overInterconnect")),
	})
}
