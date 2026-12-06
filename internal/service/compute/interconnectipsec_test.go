package compute

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestHAVPNOverInterconnect (#2419): the encrypted router, the
// IPSEC_INTERCONNECT ranges, encrypted attachments and an HA VPN gateway
// bound to them, with Google's documented refusals; the encrypted router
// advertises the gateway's range only; the tunnel's endpoint reaches the
// site's VPN device from the gateway's address through the attachment's
// endpoint, which forwards the gateway's packets only; VMs never route
// over an encrypted attachment.
func TestHAVPNOverInterconnect(t *testing.T) {
	f := newVPNFixture(t)
	reg := "regions/" + f.region
	site := OnPremSite{Name: "dc", PublicIPs: []string{"192.168.250.1"}}
	f.s.UseOnPremSites(func() []OnPremSite { return []OnPremSite{site} })
	nw := "global/networks/net-a"
	// The encrypted router; it cannot change, nor serve a tunnel.
	f.must("POST", reg+"/routers", obj{"name": "enc", "network": nw, "bgp": obj{"asn": 65010.0}, "encryptedInterconnectRouter": true})
	if r := f.must("GET", reg+"/routers/enc", nil); r["encryptedInterconnectRouter"] != true {
		t.Fatalf("the encrypted router: %v", r)
	}
	if c := f.code("PATCH", reg+"/routers/enc", obj{"encryptedInterconnectRouter": false}); c != http.StatusBadRequest {
		t.Fatalf("unencrypting a router: %d", c)
	}
	f.must("PATCH", reg+"/routers/enc", obj{"description": "kept"})
	if r := f.must("GET", reg+"/routers/enc", nil); r["encryptedInterconnectRouter"] != true {
		t.Fatalf("a patch lost the flag: %v", r)
	}
	// The reserved ranges.
	rng := func(name, addr string, pl float64) int {
		return f.code("POST", reg+"/addresses", obj{"name": name, "addressType": "INTERNAL", "purpose": "IPSEC_INTERCONNECT",
			"network": nw, "address": addr, "prefixLength": pl})
	}
	for _, c := range []struct {
		addr string
		pl   float64
	}{{"192.168.1.0", 30}, {"192.168.1.0", 25}, {"192.168.1.4", 29}, {"8.8.8.0", 29}, {"10.1.0.0", 29}} {
		if got := rng("bad", c.addr, c.pl); got != http.StatusBadRequest {
			t.Fatalf("range %s/%v: %d", c.addr, c.pl, got)
		}
	}
	if rng("r0", "192.168.1.0", 29) != 200 || rng("r1", "192.168.1.8", 29) != 200 {
		t.Fatal("the ranges")
	}
	if got := rng("dup", "192.168.1.0", 28); got != http.StatusBadRequest {
		t.Fatalf("an overlapping range: %d", got)
	}
	f.must("POST", "global/interconnects", obj{"name": "ic", "location": "global/interconnectLocations/ord-zone1-7",
		"linkType": "LINK_TYPE_ETHERNET_10G_LR", "requestedLinkCount": 1.0, "customerName": "c"})
	att := func(name, router, enc string, extra obj) obj {
		b := obj{"name": name, "interconnect": "global/interconnects/ic", "router": reg + "/routers/" + router, "adminEnabled": true}
		if enc != "" {
			b["encryption"] = enc
		}
		for k, v := range extra {
			b[k] = v
		}
		return b
	}
	for _, c := range []struct {
		what string
		body obj
	}{
		{"IPSEC on a plain router", att("x", "r-a", "IPSEC", nil)},
		{"no encryption on the encrypted router", att("x", "enc", "", nil)},
		{"a custom MTU", att("x", "enc", "IPSEC", obj{"mtu": 1500.0})},
		{"a range of another purpose", att("x", "enc", "IPSEC", obj{"ipsecInternalAddresses": []any{reg + "/addresses/nope"}})},
		{"two ranges", att("x", "enc", "IPSEC", obj{"ipsecInternalAddresses": []any{reg + "/addresses/r0", reg + "/addresses/r1"}})},
		{"ranges unencrypted", att("x", "r-a", "", obj{"ipsecInternalAddresses": []any{reg + "/addresses/r0"}})},
	} {
		if got := f.code("POST", reg+"/interconnectAttachments", c.body); got == http.StatusOK || got == http.StatusNotImplemented {
			t.Fatalf("%s: %d", c.what, got)
		}
	}
	f.must("POST", reg+"/interconnectAttachments", att("a0", "enc", "IPSEC", obj{"ipsecInternalAddresses": []any{reg + "/addresses/r0"}, "vlanTag8021q": 200.0}))
	f.must("POST", reg+"/interconnectAttachments", att("a1", "enc", "IPSEC", obj{"ipsecInternalAddresses": []any{reg + "/addresses/r1"}, "vlanTag8021q": 201.0}))
	f.must("POST", reg+"/interconnectAttachments", att("plain", "r-a", "", obj{"vlanTag8021q": 202.0}))
	if got := f.code("POST", reg+"/interconnectAttachments", att("reuse", "enc", "IPSEC", obj{"ipsecInternalAddresses": []any{reg + "/addresses/r0"}})); got != http.StatusBadRequest {
		t.Fatalf("a range of another attachment: %d", got)
	}
	a0 := f.must("GET", reg+"/interconnectAttachments/a0", nil)
	if a0["encryption"] != "IPSEC" || a0["mtu"] != 1440.0 || len(sliceOf(a0["ipsecInternalAddresses"])) != 1 {
		t.Fatalf("the encrypted attachment: %v", a0)
	}
	if got := f.code("PATCH", reg+"/interconnectAttachments/plain", obj{"encryption": "IPSEC"}); got != http.StatusBadRequest {
		t.Fatalf("encrypting an attachment later: %d", got)
	}
	if got := f.code("PATCH", reg+"/interconnectAttachments/a0", obj{"mtu": 8896.0}); got != http.StatusBadRequest {
		t.Fatalf("an encrypted attachment's MTU: %d", got)
	}
	// The gateway on them.
	gw := func(name string, a, b string) obj {
		return obj{"name": name, "network": nw, "vpnInterfaces": []any{
			obj{"id": 0.0, "interconnectAttachment": reg + "/interconnectAttachments/" + a},
			obj{"id": 1.0, "interconnectAttachment": reg + "/interconnectAttachments/" + b}}}
	}
	if got := f.code("POST", reg+"/vpnGateways", gw("g", "a0", "plain")); got != http.StatusBadRequest {
		t.Fatalf("an unencrypted attachment: %d", got)
	}
	if got := f.code("POST", reg+"/vpnGateways", obj{"name": "g", "network": "global/networks/net-b", "vpnInterfaces": gw("g", "a0", "a1")["vpnInterfaces"]}); got != http.StatusBadRequest {
		t.Fatalf("another network's attachments: %d", got)
	}
	if got := f.code("POST", reg+"/vpnGateways", obj{"name": "g", "network": nw, "vpnInterfaces": []any{obj{"id": 0.0, "interconnectAttachment": reg + "/interconnectAttachments/a0"}}}); got != http.StatusBadRequest {
		t.Fatalf("one interface: %d", got)
	}
	f.must("POST", reg+"/vpnGateways", gw("g", "a0", "a1"))
	g := f.must("GET", reg+"/vpnGateways/g", nil)
	ifs := sliceOf(g["vpnInterfaces"])
	a0Rel, a1Rel := "projects/"+f.p+"/"+reg+"/interconnectAttachments/a0", "projects/"+f.p+"/"+reg+"/interconnectAttachments/a1"
	if objOf(ifs[0])["ipAddress"] != "192.168.1.0" || objOf(ifs[1])["ipAddress"] != "192.168.1.8" ||
		objOf(ifs[0])["interconnectAttachment"] != a0Rel || objOf(ifs[1])["interconnectAttachment"] != a1Rel {
		t.Fatalf("the gateway over Interconnect: %v", g)
	}
	f.must("POST", reg+"/vpnGateways", gw("g2", "a0", "a1"))
	if g2 := f.must("GET", reg+"/vpnGateways/g2", nil); objOf(sliceOf(g2["vpnInterfaces"])[0])["ipAddress"] != "192.168.1.1" {
		t.Fatalf("a second gateway's address: %v", g2)
	}
	if got := f.code("DELETE", reg+"/interconnectAttachments/a0", nil); got == http.StatusOK {
		t.Fatal("an attachment in use by a gateway was deleted")
	}
	// The encrypted router advertises the ranges only.
	f.s.mu.Lock()
	adv := f.s.advertisedLocked(f.s.res["projects/"+f.p+"/"+reg+"/routers/enc"])
	f.s.mu.Unlock()
	if strings.Join(adv, ",") != "192.168.1.0/29,192.168.1.8/29" {
		t.Fatalf("the encrypted router advertises %v", adv)
	}
	// The tunnel: not on the encrypted router.
	f.must("POST", "global/externalVpnGateways", obj{"name": "peer", "redundancyType": "SINGLE_IP_INTERNALLY_REDUNDANT",
		"interfaces": []any{obj{"id": 0.0, "ipAddress": "192.168.250.1"}}})
	tun := obj{"name": "t0", "vpnGateway": reg + "/vpnGateways/g", "vpnGatewayInterface": 0.0, "peerExternalGateway": "global/externalVpnGateways/peer",
		"peerExternalGatewayInterface": 0.0, "sharedSecret": "s3cret", "router": reg + "/routers/enc"}
	if got := f.code("POST", reg+"/vpnTunnels", tun); got != http.StatusBadRequest {
		t.Fatalf("a tunnel on the encrypted router: %d", got)
	}
	tun["router"] = reg + "/routers/r-a"
	f.must("POST", reg+"/vpnTunnels", tun)
	// The site's router ends both the attachment and the tunnel.
	f.s.mu.Lock()
	site.Addr, site.CrossConnects, site.Attachments = "172.18.0.60", []string{"projects/" + f.p + "/global/interconnects/ic"}, []string{a0Rel}
	f.s.mu.Unlock()
	tRel := "projects/" + f.p + "/" + reg + "/vpnTunnels/t0"
	hops := func() map[string]string {
		f.s.mu.Lock()
		defer f.s.mu.Unlock()
		return f.s.vpnHopsLocked()
	}()
	conf := f.endpoint(tRel, "10.244.1.40")
	c := ipsecConfOf(t, conf)
	if c.Remote != "192.168.250.1" || c.LocalID != "192.168.1.0" || c.MTU != vpnOverInterconnectMTU ||
		!strings.Contains(conf, "localaddr 192.168.1.0/32\n") || !strings.Contains(conf, "routevia 192.168.250.1 "+hops[a0Rel]+" 192.168.1.0\n") ||
		strings.Contains(conf, "ipsecpeer") {
		t.Fatalf("the tunnel's endpoint over the attachment:\n%s", conf)
	}
	aconf := f.endpoint(a0Rel, "10.244.1.41")
	if !strings.Contains(aconf, "routevia 192.168.1.0 "+hops[tRel]+"\n") ||
		!strings.Contains(aconf, `iifname "vpc0" oifname "vpn0" ip saddr { 192.168.1.0, 192.168.1.1, 192.168.1.8, 192.168.1.9 } accept`) {
		t.Fatalf("the encrypted attachment's endpoint:\n%s", aconf)
	}
	// A second tunnel on interface 0, to another peer interface (#2451):
	// both share the gateway's address, and the attachment's endpoint
	// sends each peer's packets to its own tunnel's endpoint.
	f.must("POST", "global/externalVpnGateways", obj{"name": "peer2", "redundancyType": "SINGLE_IP_INTERNALLY_REDUNDANT",
		"interfaces": []any{obj{"id": 0.0, "ipAddress": "192.168.250.2"}}})
	tun2 := deepCopy(tun).(obj)
	tun2["name"], tun2["peerExternalGateway"] = "t1", "global/externalVpnGateways/peer2"
	f.must("POST", reg+"/vpnTunnels", tun2)
	f.s.mu.Lock()
	site.PublicIPs = []string{"192.168.250.1", "192.168.250.2"}
	f.s.mu.Unlock()
	t1Rel := "projects/" + f.p + "/" + reg + "/vpnTunnels/t1"
	if c1 := ipsecConfOf(t, f.endpoint(t1Rel, "10.244.1.42")); c1.Remote != "192.168.250.2" || c1.LocalID != "192.168.1.0" {
		t.Fatalf("the second tunnel's endpoint: %+v", c1)
	}
	hops = func() map[string]string {
		f.s.mu.Lock()
		defer f.s.mu.Unlock()
		return f.s.vpnHopsLocked()
	}()
	aconf = f.endpoint(a0Rel, "10.244.1.41")
	if hops[t1Rel] == "" || hops[t1Rel] == hops[tRel] || !strings.Contains(aconf, "routevia 192.168.1.0 "+hops[tRel]+"\n") ||
		!strings.Contains(aconf, "routefrom 192.168.250.1 192.168.1.0 "+hops[tRel]+"\n") ||
		!strings.Contains(aconf, "routefrom 192.168.250.2 192.168.1.0 "+hops[t1Rel]+"\n") || strings.Count(aconf, "routevia 192.168.1.0 ") != 1 {
		t.Fatalf("two tunnels on one interface, the attachment's endpoint:\n%s", aconf)
	}
	// What the site advertises over the attachment reaches no VM.
	f.s.SetIKEState(a0Rel, IKEState{Status: "ESTABLISHED"})
	f.must("PATCH", reg+"/routers/enc", obj{
		"interfaces": []any{obj{"name": "ia", "linkedInterconnectAttachment": reg + "/interconnectAttachments/a0"}},
		"bgpPeers":   []any{obj{"name": "pa", "interfaceName": "ia", "peerIpAddress": strings.Split(str(a0, "customerRouterIpAddress"), "/")[0], "peerAsn": 65040.0}}})
	f.s.SetBGPState(a0Rel, BGPState{Neighbors: []BGPNeighbor{{Address: strings.Split(str(a0, "customerRouterIpAddress"), "/")[0], State: 6,
		Up: f.s.opts.Now().Add(-time.Minute), Learned: []BGPRoute{{Prefix: "192.168.250.0/29", NextHop: "x", MED: 100}}}}})
	vm := f.vm("vm-a", "net-a")
	if vc := f.conf(vm, "10.244.1.30"); strings.Contains(vc, "192.168.250.0/29") {
		t.Fatalf("a VM routes over the encrypted attachment:\n%s", vc)
	}
	if ac := f.endpoint(a0Rel, "10.244.1.41"); !strings.Contains(ac, "tunroute 192.168.250.0/29\n") {
		t.Fatalf("the attachment's endpoint lacks the site's VPN device route:\n%s", ac)
	}
	// Cloud DNS forwards to a target of the site over a tunnel, never over
	// an encrypted attachment, which carries the gateways' IPsec only
	// (#2451; the router "only exchanges routes for the VPN gateways over
	// the VLAN attachments, which ensures that only encrypted traffic
	// egresses the attachments", concepts/ha-vpn-interconnect).
	f.s.mu.Lock()
	linkUp := f.s.attachmentLinkUpLocked(a0Rel)
	_, viaAttachment := f.s.vpnSiteTargetLocked("projects/"+f.p+"/"+nw, "192.168.250.3")
	f.s.mu.Unlock()
	if !linkUp || viaAttachment {
		t.Fatalf("a DNS forwarding target over the encrypted attachment: link up %v, chosen %v", linkUp, viaAttachment)
	}
}

// TestIPSECInterconnectRefusals (#2419): a PARTNER_PROVIDER attachment
// takes no encryption; IPV6 gateways stay 501.
func TestIPSECInterconnectRefusals(t *testing.T) {
	f := newVPNFixture(t)
	reg := "regions/" + f.region
	if got := f.code("POST", reg+"/interconnectAttachments", obj{"name": "pp", "type": "PARTNER_PROVIDER", "encryption": "IPSEC",
		"pairingKey": "k/us-central1/1"}); got != http.StatusBadRequest {
		t.Fatalf("an encrypted provider attachment: %d", got)
	}
	if got := f.code("POST", reg+"/vpnGateways", obj{"name": "g6", "network": "global/networks/net-a", "gatewayIpVersion": "IPV6"}); got != http.StatusNotImplemented {
		t.Fatalf("an IPV6 gateway: %d", got)
	}
}
