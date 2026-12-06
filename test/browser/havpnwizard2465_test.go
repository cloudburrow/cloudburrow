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

// TestHAVPNOverInterconnectWizardThroughTheBrowser2465 (#2465), in the
// vpcvms shard: HA VPN over Cloud Interconnect made as Google's console
// makes it. Add VLAN attachments' Set up HA VPN over Interconnect is one
// wizard for both Dedicated attachments: VPC Network, the Encrypted
// interconnect router made there (Create new router), VLAN attachment 1
// and 2, and VPN Gateway IP addresses' Internal regional IP addresses,
// each range made there (Add new IP address range). It goes on to the
// first attachment's Configure HA VPN page, which makes the HA VPN
// gateway on both attachments, a new peer VPN gateway, a new Cloud Router
// for the tunnels, a tunnel from each interface (Associated peer VPN
// gateway interface, IKE version, IKE pre-shared key), their BGP sessions,
// and the attachments' BGP sessions. An on-premises site ends it all, and
// both tunnels are Established with their BGP sessions UP, the site's
// network learned over them; the attachment's page then offers Configure
// HA VPN no more. Configure HA VPN's page meets WCAG.
func TestHAVPNOverInterconnectWizardThroughTheBrowser2465(t *testing.T) {
	needService(t, "hybrid-vpn-tunnels")
	needService(t, "onprem-sites")
	caddr := endpoint(t, envBDRCompute)
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	const region = "us-central1"
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e5)
	site := "hvw-site-" + sfx
	const lan = "192.168.63.0/24"
	device := []string{"192.168.238.1", "192.168.238.2"}
	const siteASN, plainASN, encASN = 65063, 64664, 64665
	act := func(provider, action string, path []string, values map[string]string) (int, string) {
		b, _ := json.Marshal(map[string]any{"Path": path, "Action": action, "Values": values})
		return consoleDo(t, http.MethodPost, "/api/actions/"+provider+q, string(b))
	}
	t.Cleanup(func() { act("onprem-sites", "delete", []string{site}, nil) })
	p := open(t)

	// The Dedicated connection the attachments are on.
	p.navigate("/hybrid/interconnects/list/connections" + q)
	p.clickText("#view button", "Order connection")
	p.submitForm(map[string]string{"name": "hvw-ic", "customerName": "Browser test"}, "name")
	p.waitFor(`location.pathname === "/hybrid/interconnects/list/connections" && ` + rowReady("hvw-ic"))

	// Add VLAN attachments, encrypted: the one wizard for both.
	atts := []string{"hvw-att-1", "hvw-att-2"}
	ranges := []string{"192.168.239.0", "192.168.239.8"}
	p.navigate("/hybrid/interconnects/list/attachments" + q)
	p.clickText("#view button", "Add VLAN attachment")
	p.waitFor(`document.querySelector('input[name="f-encryption-choice"][value="IPSEC"]') !== null`)
	p.eval(`(() => { document.querySelector('input[name="f-encryption-choice"][value="IPSEC"]').click(); return true; })()`, nil)
	p.submitForm(map[string]string{"encryption": "IPSEC", "type": "DEDICATED", "network": "default",
		"encryptedRouter": "_new", "newRouterName": "hvw-enc", "newRouterRegion": region, "newRouterAsn": fmt.Sprint(encASN),
		"attachment1Name": atts[0], "attachment1Interconnect": "hvw-ic", "attachment1Vlan": "471",
		"attachment2Name": atts[1], "attachment2Interconnect": "hvw-ic", "attachment2Vlan": "472",
		"gatewayAddresses": "INTERNAL", "attachment1Range": "_new", "attachment1RangeName": "hvw-range-1", "attachment1RangeCidr": ranges[0] + "/29",
		"attachment2Range": "_new", "attachment2RangeName": "hvw-range-2", "attachment2RangeCidr": ranges[1] + "/29", "mtu": "1440"}, "network")

	// It goes on to the first attachment's Configure HA VPN.
	p.waitForWithin(fmt.Sprintf(`location.pathname === %q && document.querySelector("#f-gatewayName") !== null`,
		"/hybrid/interconnects/list/attachments/"+region+"/"+atts[0]), time.Minute)
	if r := computeDo(t, caddr, "GET", project, "regions/"+region+"/routers/hvw-enc", nil); r["encryptedInterconnectRouter"] != true {
		t.Fatalf("the router the wizard made reads %v", r)
	}
	type attachment struct{ customer, cloudRouter, vlan string }
	var got []attachment
	for i, n := range atts {
		a := computeDo(t, caddr, "GET", project, "regions/"+region+"/interconnectAttachments/"+n, nil)
		rs, _ := a["ipsecInternalAddresses"].([]any)
		if a["encryption"] != "IPSEC" || len(rs) != 1 || !strings.HasSuffix(fmt.Sprint(rs[0]), fmt.Sprintf("/addresses/hvw-range-%d", i+1)) {
			t.Fatalf("attachment %s the wizard made reads %v", n, a)
		}
		cr, _, _ := strings.Cut(fmt.Sprint(a["cloudRouterIpAddress"]), "/")
		got = append(got, attachment{fmt.Sprint(a["customerRouterIpAddress"]), cr, fmt.Sprint(a["vlanTag8021q"])})
	}
	// Configure HA VPN, a page of its own, meets WCAG.
	cfg := screen("Configure HA VPN", "/hybrid/interconnects/list/attachments/"+region+"/"+atts[0]+"?action=configureHaVpn", project)
	cfg.ready += ` && document.querySelector("#f-gatewayName") !== null`
	auditScreens(t, []a11yPage{cfg})
	var other string
	p.eval(`document.querySelector("#f-attachment1").value`, &other)
	if other != region+"/"+atts[1] {
		t.Fatalf("Configure HA VPN's interface 1 offers %q", other)
	}
	p.submitForm(map[string]string{"gatewayName": "hvw-gw", "peerGateway": "_new", "peerName": "hvw-peer", "peerIp0": device[0], "peerIp1": device[1],
		"tunnelRouter": "_new", "newTunnelRouterName": "hvw-router", "newTunnelRouterAsn": fmt.Sprint(plainASN),
		"tunnel0Name": "hvw-tunnel-0", "tunnel0PeerInterface": "0", "tunnel0Secret": "hvw-browser-secret-0",
		"tunnel1Name": "hvw-tunnel-1", "tunnel1PeerInterface": "1", "tunnel1Secret": "hvw-browser-secret-1",
		"bgpPeerAsn": fmt.Sprint(siteASN), "tunnel0BgpIp": "169.254.64.1", "tunnel0PeerBgpIp": "169.254.64.2",
		"tunnel1BgpIp": "169.254.65.1", "tunnel1PeerBgpIp": "169.254.65.2", "attachmentPeerAsn": fmt.Sprint(siteASN)}, "gatewayName")
	p.waitForWithin(fmt.Sprintf(`location.pathname === %q && document.querySelector("#f-gatewayName") === null && document.querySelector("#view h1") !== null`,
		"/hybrid/interconnects/list/attachments/"+region+"/"+atts[0]), time.Minute)
	g := computeDo(t, caddr, "GET", project, "regions/"+region+"/vpnGateways/hvw-gw", nil)
	var gwIPs []string
	for i, e := range g["vpnInterfaces"].([]any) {
		in, _ := e.(map[string]any)
		if !strings.HasSuffix(fmt.Sprint(in["interconnectAttachment"]), "/interconnectAttachments/"+atts[i]) || in["ipAddress"] != ranges[i] {
			t.Fatalf("the gateway Configure HA VPN made reads %v", g)
		}
		gwIPs = append(gwIPs, fmt.Sprint(in["ipAddress"]))
	}
	if r := computeDo(t, caddr, "GET", project, "regions/"+region+"/routers/hvw-enc", nil); len(r["bgpPeers"].([]any)) != 2 {
		t.Fatalf("the encrypted router's BGP sessions read %v", r)
	}

	// On-premises sites: the site's router ends both attachments and both
	// tunnels, from its VPN device addresses, at Google's smallest payload MTU.
	var attLines, tunLines []string
	for i, a := range got {
		attLines = append(attLines, fmt.Sprintf("a%d projects/%s/regions/%s/interconnectAttachments/%s %s %s %s %d", i, project, region, atts[i],
			a.vlan, a.customer, a.cloudRouter, encASN))
		tunLines = append(tunLines, fmt.Sprintf("t%d %s hvw-browser-secret-%d 169.254.%d.2/30 169.254.%d.1 %d interface=%s mtu=1354", i, gwIPs[i], i,
			64+i, 64+i, plainASN, device[i]))
	}
	p.navigate("/onprem-sites")
	p.clickText("#view button", "Create on-premises site")
	p.submitForm(map[string]string{"name": site, "interfaces": strings.Join(device, ","), "network": lan, "asn": fmt.Sprint(siteASN),
		"advertise": lan + ",192.168.238.0/29", "crossConnects": "projects/" + project + "/global/interconnects/hvw-ic",
		"attachments": strings.Join(attLines, "\n"), "tunnels": strings.Join(tunLines, "\n"), "hosts": "web 192.168.63.10"}, "name")
	p.waitFor(`location.pathname === "/onprem-sites" && ` + rowReady(site))

	// Both tunnels Established and their BGP sessions up, the site's
	// network learned over them.
	for deadline := time.Now().Add(10 * time.Minute); ; time.Sleep(5 * time.Second) {
		_, body := consoleDo(t, http.MethodGet, "/api/resources/hybrid-vpn-tunnels"+q, "")
		st := computeDo(t, caddr, "GET", project, "regions/"+region+"/routers/hvw-router/getRouterStatus", nil)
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
			learned = learned || (m["destRange"] == lan && m["nextHopVpnTunnel"] != nil && fmt.Sprint(m["nextHopVpnTunnel"]) != "")
		}
		if strings.Count(body, `"VPN tunnel status":"Established"`) == 2 && strings.Count(body, `"BGP session status":"BGP established"`) == 2 && up == 2 && learned {
			break
		}
		if time.Now().After(deadline) {
			_, sb := consoleDo(t, http.MethodGet, "/api/detail/onprem-sites?name="+site, "")
			t.Fatalf("the tunnels Configure HA VPN made: %s; the router's status: %v; the site: %s", body, st, sb)
		}
	}
	p.navigate("/hybrid/vpn/list/tunnels" + q)
	p.waitFor(`[...document.querySelectorAll("#view tbody tr")].filter((r) => r.textContent.includes("hvw-tunnel-") && r.textContent.includes("BGP established")).length === 2`)

	// The attachment, on its gateway now, offers Configure HA VPN no more.
	p.navigate("/hybrid/interconnects/list/attachments/" + region + "/" + atts[0] + q)
	p.waitFor(`document.querySelector("#view") && document.querySelector("#view").textContent.includes("IPsec")`)
	if p.findAction("Configure HA VPN") != "" {
		t.Error("the attachment on a gateway still offers Configure HA VPN")
	}

	// Everything, deleted.
	act("onprem-sites", "delete", []string{site}, nil)
	for _, path := range []string{"regions/" + region + "/vpnTunnels/hvw-tunnel-0", "regions/" + region + "/vpnTunnels/hvw-tunnel-1",
		"regions/" + region + "/vpnGateways/hvw-gw", "global/externalVpnGateways/hvw-peer", "regions/" + region + "/routers/hvw-router",
		"regions/" + region + "/interconnectAttachments/" + atts[0], "regions/" + region + "/interconnectAttachments/" + atts[1],
		"regions/" + region + "/addresses/hvw-range-1", "regions/" + region + "/addresses/hvw-range-2", "regions/" + region + "/routers/hvw-enc",
		"global/interconnects/hvw-ic"} {
		computeDo(t, caddr, "DELETE", project, path, nil)
	}
}

// TestHAVPNOverInterconnectWizardMeetsWCAG2465 (#2465): Add VLAN
// attachments with Set up HA VPN over Interconnect chosen (the wizard,
// with Create new router and Add new IP address range shown) meets WCAG
// (contrast in both themes, keyboard, names, motion, reflow at 320px).
func TestHAVPNOverInterconnectWizardMeetsWCAG2465(t *testing.T) {
	needService(t, "hybrid-vpn-tunnels")
	project := servedProject(t)
	radio := `{ const r = document.querySelector('input[name="f-%s-choice"][value="%s"]'); if (r && !r.checked) { r.click(); } }`
	s := screen("Add VLAN attachments, Set up HA VPN over Interconnect", "/hybrid/interconnects/list/attachments/create", project)
	s.ready += ` && document.querySelector("#f-encryption") !== null`
	s.then = fmt.Sprintf(radio, "encryption", "IPSEC") + fmt.Sprintf(radio, "type", "DEDICATED") +
		`{ const r = document.querySelector("#f-encryptedRouter"); if (r) { r.value = "_new"; r.dispatchEvent(new Event("change", { bubbles: true })); } }`
	auditScreens(t, []a11yPage{s})
}
