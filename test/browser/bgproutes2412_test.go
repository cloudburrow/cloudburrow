//go:build browser

package browser

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// bgpLab makes two networks joined by HA VPN with a BGP session over each
// of the two tunnels, through the Compute Engine API, and waits for all
// four sessions to come up with each other's subnet learned (#2412). The
// sessions of the first network's router are a-peer-0 and a-peer-1.
func bgpLab(t *testing.T, caddr, project string) {
	t.Helper()
	const region = "us-central1"
	type side struct {
		name, cidr, peer, prefix string
		asn                      int
	}
	sides := []side{{"bgp-a", "10.84.1.0/24", "bgp-b", "a", 64616}, {"bgp-b", "10.84.2.0/24", "bgp-a", "b", 64617}}
	rel := func(coll, n string) string {
		return "projects/" + project + "/regions/" + region + "/" + coll + "/" + n
	}
	for _, s := range sides {
		computeDo(t, caddr, "POST", project, "global/networks", map[string]any{"name": s.name, "autoCreateSubnetworks": false})
		computeDo(t, caddr, "POST", project, "regions/"+region+"/subnetworks", map[string]any{"name": s.name,
			"network": "projects/" + project + "/global/networks/" + s.name, "ipCidrRange": s.cidr})
		computeDo(t, caddr, "POST", project, "regions/"+region+"/routers", map[string]any{"name": s.name,
			"network": "projects/" + project + "/global/networks/" + s.name, "bgp": map[string]any{"asn": s.asn}})
		computeDo(t, caddr, "POST", project, "regions/"+region+"/vpnGateways", map[string]any{"name": s.name,
			"network": "projects/" + project + "/global/networks/" + s.name})
	}
	for _, s := range sides {
		for i := 0; i < 2; i++ {
			computeDo(t, caddr, "POST", project, "regions/"+region+"/vpnTunnels", map[string]any{"name": fmt.Sprintf("%s-%d", s.name, i),
				"ikeVersion": 2, "vpnGateway": rel("vpnGateways", s.name), "vpnGatewayInterface": i, "peerGcpGateway": rel("vpnGateways", s.peer),
				"sharedSecret": fmt.Sprintf("browser-bgp-secret-%d", i), "router": rel("routers", s.name)})
		}
	}
	for si, s := range sides {
		var ifs, peers []any
		for i := 0; i < 2; i++ {
			ifs = append(ifs, map[string]any{"name": fmt.Sprintf("if-%d", i), "linkedVpnTunnel": rel("vpnTunnels", fmt.Sprintf("%s-%d", s.name, i)),
				"ipRange": fmt.Sprintf("169.254.%d.%d/30", 84+i, si+1)})
			peers = append(peers, map[string]any{"name": fmt.Sprintf("%s-peer-%d", s.prefix, i), "interfaceName": fmt.Sprintf("if-%d", i),
				"peerIpAddress": fmt.Sprintf("169.254.%d.%d", 84+i, 2-si), "peerAsn": sides[1-si].asn})
		}
		computeDo(t, caddr, "PATCH", project, "regions/"+region+"/routers/"+s.name, map[string]any{"interfaces": ifs, "bgpPeers": peers})
	}
	deadline := time.Now().Add(8 * time.Minute)
	for {
		up := 0
		var got []string
		for _, s := range sides {
			st := computeDo(t, caddr, "GET", project, "regions/"+region+"/routers/"+s.name+"/getRouterStatus", nil)
			res, _ := st["result"].(map[string]any)
			ps, _ := res["bgpPeerStatus"].([]any)
			for _, e := range ps {
				m, _ := e.(map[string]any)
				got = append(got, fmt.Sprint(m["name"], "=", m["status"], "/", m["numLearnedRoutes"]))
				if m["status"] == "UP" && fmt.Sprint(m["numLearnedRoutes"]) == "1" {
					up++
				}
			}
		}
		if up == 4 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the BGP sessions did not come up: %v", got)
		}
		time.Sleep(5 * time.Second)
	}
}

// TestBGPSessionRoutesThroughTheBrowser2412 (#2412), in the vpcvms
// shard: with two networks' Cloud Routers peering over HA VPN, the Cloud
// Router page's BGP sessions tab lists their four sessions Up; selecting
// a-peer-0 opens its BGP session details page, whose Advertised routes
// list the first network's subnet with the default priority as the MED
// and whose Learned routes list the second's from its ASN; the table's
// filter narrows it; the router's own BGP sessions section opens the same
// page. Needs CLOUDBURROW_TEST_COMPUTE.
func TestBGPSessionRoutesThroughTheBrowser2412(t *testing.T) {
	needService(t, "hybrid-router-bgp-sessions")
	caddr := endpoint(t, envBDRCompute)
	project := uniqueProject(t)
	q := "?project=" + url.QueryEscape(project)
	bgpLab(t, caddr, project)
	code, body := consoleDo(t, http.MethodGet, "/api/resources/hybrid-router-bgp-sessions"+q, "")
	if code != http.StatusOK || strings.Count(body, `"BGP session status":"Up"`) != 4 {
		t.Fatalf("the BGP sessions tab = %d %s", code, body)
	}
	p := open(t)
	p.navigate("/hybrid/routers/bgpSessions" + q)
	p.waitFor(rowReady("a-peer-0") + ` && ` + rowReady("b-peer-1"))
	p.clickExpr(`[...document.querySelectorAll("#view tbody tr a")].find((a) => a.textContent.trim() === "a-peer-0")`)
	p.waitFor(`location.pathname === "/hybrid/routers/list/us-central1/bgp-a/bgpSessions/a-peer-0" && document.querySelector("#view").textContent.includes("BGP session details")`)
	p.waitFor(`document.querySelector("#view").textContent.includes("64617")`)

	p.navigate("/hybrid/routers/list/us-central1/bgp-a/bgpSessions/a-peer-0" + q + "&tab=advertised")
	p.waitFor(rowReady("10.84.1.0/24"))
	var adv string
	p.eval(`[...document.querySelectorAll("#view tbody tr")].map((r) => r.textContent).join("|")`, &adv)
	if !strings.Contains(adv, "64616") || !strings.Contains(adv, "100") || strings.Contains(adv, "10.84.2.0/24") {
		t.Errorf("Advertised routes = %q", adv)
	}
	p.navigate("/hybrid/routers/list/us-central1/bgp-a/bgpSessions/a-peer-0" + q + "&tab=learned")
	p.waitFor(rowReady("10.84.2.0/24"))
	var learned string
	p.eval(`[...document.querySelectorAll("#view tbody tr")].map((r) => r.textContent).join("|")`, &learned)
	if !strings.Contains(learned, "64617") || strings.Contains(learned, "10.84.1.0/24") {
		t.Errorf("Learned routes = %q", learned)
	}
	// The table's filter: a prefix that is not there empties it.
	p.eval(`(() => { const i = document.querySelector("#view input.filter"); i.value = "10.99."; i.dispatchEvent(new Event("input", { bubbles: true })); return true; })()`, nil)
	p.waitFor(`!(` + rowReady("10.84.2.0/24") + `)`)
	p.eval(`(() => { const i = document.querySelector("#view input.filter"); i.value = "10.84.2"; i.dispatchEvent(new Event("input", { bubbles: true })); return true; })()`, nil)
	p.waitFor(rowReady("10.84.2.0/24"))

	// The router's BGP sessions section opens the same page.
	p.navigate("/hybrid/routers/list/us-central1/bgp-b" + q + "&tab=bgp")
	p.waitFor(rowReady("b-peer-1"))
	p.clickExpr(`[...document.querySelectorAll("#view tbody tr a")].find((a) => a.textContent.trim() === "b-peer-1")`)
	p.waitFor(`location.pathname === "/hybrid/routers/list/us-central1/bgp-b/bgpSessions/b-peer-1"`)
	p.waitFor(`document.querySelector("#view").textContent.includes("BGP session details")`)
}

// TestBGPSessionRoutesMeetWCAG2412 (#2412): the Cloud Router page's BGP
// sessions tab and a session's BGP session details page, its Advertised
// routes and Learned routes, meet WCAG (contrast in both themes, keyboard,
// names, motion, reflow at 320px).
func TestBGPSessionRoutesMeetWCAG2412(t *testing.T) {
	needService(t, "hybrid-router-bgp-sessions")
	caddr := endpoint(t, envBDRCompute)
	project := uniqueProject(t)
	bgpLab(t, caddr, project)
	base := "/hybrid/routers/list/us-central1/bgp-a/bgpSessions/a-peer-0"
	tabList := screen("the Cloud Router page's BGP sessions tab", "/hybrid/routers/bgpSessions", project)
	tabList.ready += ` && ` + rowReady("a-peer-0")
	details := screen("BGP session details", base, project)
	details.ready += ` && document.querySelector("#view").textContent.includes("BGP session details")`
	adv := screen("a BGP session's Advertised routes", base+"?tab=advertised", project)
	adv.ready += ` && ` + rowReady("10.84.1.0/24")
	learned := screen("a BGP session's Learned routes", base+"?tab=learned", project)
	learned.ready += ` && ` + rowReady("10.84.2.0/24")
	auditScreens(t, []a11yPage{tabList, details, adv, learned})
}
