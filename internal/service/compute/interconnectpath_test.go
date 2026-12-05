package compute

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestInterconnectToAnOnPremSite (#2383, round 3): a Dedicated
// connection is UNPROVISIONED until a running site is cross-connected to
// it, then ACTIVE with its links, circuits and diagnostics, and its
// attachment ACTIVE; the attachment's endpoint exists only while the site
// names it, initiating to the site with the attachment's addresses and
// VLAN-keyed link; BGP over the attachment gives the network routes with
// nextHopInterconnectAttachment, through the endpoint, and a forwarding
// target there is reached over it; a disabled attachment carries nothing.
func TestInterconnectToAnOnPremSite(t *testing.T) {
	f := newVPNFixture(t)
	reg := "regions/" + f.region
	site := OnPremSite{Name: "dc"}
	f.s.UseOnPremSites(func() []OnPremSite { return []OnPremSite{site} })
	f.must("POST", "global/interconnects", obj{"name": "ic", "location": "global/interconnectLocations/ord-zone1-7",
		"linkType": "LINK_TYPE_ETHERNET_10G_LR", "requestedLinkCount": 2.0, "customerName": "c"})
	f.must("POST", reg+"/interconnectAttachments", obj{"name": "ded", "interconnect": "global/interconnects/ic", "router": reg + "/routers/r-a",
		"vlanTag8021q": 100.0, "candidateSubnets": []any{"169.254.40.0/29"}, "adminEnabled": true})
	icRel := "projects/" + f.p + "/global/interconnects/ic"
	aRel := "projects/" + f.p + "/" + reg + "/interconnectAttachments/ded"
	a := f.must("GET", reg+"/interconnectAttachments/ded", nil)
	if a["state"] != "UNPROVISIONED" || a["cloudRouterIpAddress"] != "169.254.40.1/29" || a["customerRouterIpAddress"] != "169.254.40.2/29" {
		t.Fatalf("before the cross-connect: %v", a)
	}
	speaker := func() (BGPSpeaker, bool) {
		for _, sp := range f.s.BGPSpeakers() {
			if sp.Key == aRel {
				return sp, true
			}
		}
		return BGPSpeaker{}, false
	}
	// Named by the site but not cross-connected: nothing.
	site.Attachments, site.Addr = []string{aRel}, "172.18.0.50"
	if _, ok := speaker(); ok {
		t.Fatal("an endpoint without the cross-connect")
	}
	diag := f.must("GET", "global/interconnects/ic/getDiagnostics", nil)
	if objOf(diag["result"])["bundleOperationalStatus"] != "BUNDLE_OPERATIONAL_STATUS_DOWN" {
		t.Fatalf("diagnostics before the cross-connect: %v", diag)
	}
	site.CrossConnects = []string{icRel}
	ic := f.must("GET", "global/interconnects/ic", nil)
	if ic["state"] != "ACTIVE" || ic["operationalStatus"] != "OS_ACTIVE" || ic["provisionedLinkCount"] != 2.0 || len(sliceOf(ic["circuitInfos"])) != 2 {
		t.Fatalf("cross-connected: %v", ic)
	}
	// ACTIVE, but not turned up until its link is (#2383, round 4).
	if a = f.must("GET", reg+"/interconnectAttachments/ded", nil); a["state"] != "ACTIVE" || a["operationalStatus"] != "OS_UNPROVISIONED" {
		t.Fatalf("the attachment, its connection provisioned: %v", a)
	}
	sp, ok := speaker()
	if !ok || !sp.Attachment || !sp.IPsec || sp.Site != "dc" || sp.Local != "169.254.40.1/29" || sp.NextHop != "169.254.40.1" ||
		!strings.Contains(sp.Config, "VLAN 100") {
		t.Fatalf("the attachment's endpoint: %+v", sp)
	}
	conf := f.endpoint(aRel, "10.244.1.20")
	c := ipsecConfOf(t, conf)
	if !c.Initiator || c.Remote != "172.18.0.50" || c.LocalID != "169.254.40.1" || c.RemoteID != "169.254.40.2" || c.PSK != AttachmentLinkKey(aRel, 100) ||
		c.PSK == AttachmentLinkKey(aRel, 101) || !strings.Contains(conf, "ipsec 169.254.40.1/29\n") {
		t.Fatalf("the attachment's link:\n%s", conf)
	}
	// The link's MTU is the attachment's (#2383, round 4): 1440 by default.
	if c.MTU != 1440 {
		t.Fatalf("the link's MTU: %d", c.MTU)
	}
	f.must("PATCH", reg+"/interconnectAttachments/ded", obj{"mtu": 8896.0})
	if c := ipsecConfOf(t, f.endpoint(aRel, "10.244.1.20")); c.MTU != 8896 {
		t.Fatalf("a jumbo attachment's link MTU: %d", c.MTU)
	}
	// BGP over it: an interface linking it, a peer at the customer router.
	f.must("PATCH", reg+"/routers/r-a", obj{
		"interfaces": []any{obj{"name": "ia", "linkedInterconnectAttachment": reg + "/interconnectAttachments/ded"}},
		"bgpPeers":   []any{obj{"name": "pa", "interfaceName": "ia", "peerIpAddress": "169.254.40.2", "peerAsn": 65040.0}}})
	sp, _ = speaker()
	if sp.Interface != "ia" || sp.Peers["pa"] != "169.254.40.2" || !strings.Contains(sp.Config, `neighbor-address = "169.254.40.2"`) {
		t.Fatalf("the endpoint's sessions: %+v", sp)
	}
	f.s.SetIKEState(aRel, IKEState{Status: "AUTHORIZATION_ERROR"})
	if a = f.must("GET", reg+"/interconnectAttachments/ded", nil); a["operationalStatus"] != "OS_UNPROVISIONED" {
		t.Fatalf("the link down (a VLAN mismatch): %v", a)
	}
	f.s.SetIKEState(aRel, IKEState{Status: "ESTABLISHED"})
	if a = f.must("GET", reg+"/interconnectAttachments/ded", nil); a["state"] != "ACTIVE" || a["operationalStatus"] != "OS_ACTIVE" {
		t.Fatalf("the link up: %v", a)
	}
	f.s.SetBGPState(aRel, BGPState{Neighbors: []BGPNeighbor{{Address: "169.254.40.2", State: 6, Up: f.s.opts.Now().Add(-time.Minute),
		Learned: []BGPRoute{{Prefix: "192.168.40.0/24", NextHop: "169.254.40.2", MED: 100, ASPath: []uint32{65040}}}}}})
	rs := f.must("GET", reg+"/routers/r-a/getRouterStatus", nil)
	res := objOf(rs["result"])
	ps := objOf(sliceOf(res["bgpPeerStatus"])[0])
	best := sliceOf(res["bestRoutes"])
	if ps["status"] != "UP" || ps["numLearnedRoutes"] != 1.0 || len(best) != 1 ||
		objOf(best[0])["nextHopInterconnectAttachment"] != aRel || objOf(best[0])["nextHopVpnTunnel"] != nil {
		t.Fatalf("getRouterStatus: %v", rs)
	}
	vm := f.vm("vm-a", "net-a")
	if conf := f.conf(vm, "10.244.1.30"); !strings.Contains(conf, "routevia 192.168.40.0/24 "+sp.IP+"\n") {
		t.Fatalf("the VM's route over the attachment:\n%s", conf)
	}
	if conf := f.endpoint(aRel, "10.244.1.20"); !strings.Contains(conf, "tunroute 192.168.40.0/24\n") {
		t.Fatalf("the endpoint's route:\n%s", conf)
	}
	f.s.mu.Lock()
	k, ok := f.s.vpnSiteTargetLocked("projects/"+f.p+"/global/networks/net-a", "192.168.40.53")
	f.s.mu.Unlock()
	if !ok || k != aRel {
		t.Fatalf("a forwarding target over the attachment: %s %v", k, ok)
	}
	d := objOf(f.must("GET", "global/interconnects/ic/getDiagnostics", nil)["result"])
	if d["bundleOperationalStatus"] != "BUNDLE_OPERATIONAL_STATUS_UP" || len(sliceOf(d["links"])) != 2 || len(sliceOf(d["arpCaches"])) != 1 ||
		objOf(sliceOf(d["arpCaches"])[0])["ipAddress"] != "169.254.40.2" ||
		objOf(sliceOf(d["links"])[0])["operationalStatus"] != "LINK_OPERATIONAL_STATUS_UP" {
		t.Fatalf("diagnostics: %v", d)
	}
	// Disabled, it carries nothing.
	f.must("PATCH", reg+"/interconnectAttachments/ded", obj{"adminEnabled": false})
	if _, ok := speaker(); ok {
		t.Fatal("a disabled attachment's endpoint")
	}
	if a = f.must("GET", reg+"/interconnectAttachments/ded", nil); a["operationalStatus"] != "OS_ACTIVE" {
		t.Fatalf("disabled, still turned up: %v", a)
	}
	f.must("PATCH", reg+"/interconnectAttachments/ded", obj{"adminEnabled": true})
	f.must("PATCH", "global/interconnects/ic", obj{"adminEnabled": false})
	if _, ok := speaker(); ok {
		t.Fatal("an attachment of a disabled connection")
	}
	f.must("PATCH", "global/interconnects/ic", obj{"adminEnabled": true})
	// The site gone: unprovisioned again.
	site.Addr = ""
	if ic = f.must("GET", "global/interconnects/ic", nil); ic["state"] != "UNPROVISIONED" || ic["provisionedLinkCount"] != 0.0 {
		t.Fatalf("the site stopped: %v", ic)
	}
	if a = f.must("GET", reg+"/interconnectAttachments/ded", nil); a["state"] != "UNPROVISIONED" || a["operationalStatus"] != "OS_UNPROVISIONED" {
		t.Fatalf("the site stopped, the attachment: %v", a)
	}
	if c := f.code("GET", "global/interconnects/ic/getDiagnostics", nil); c != http.StatusOK {
		t.Fatalf("getDiagnostics: %d", c)
	}
}
