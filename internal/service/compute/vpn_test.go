package compute

import (
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// vpnFixture is two networks of one project, each with a subnet, a Cloud
// Router and a VM.
type vpnFixture struct {
	t      *testing.T
	s      *Server
	p      string
	region string
}

func (f vpnFixture) call(method, path string, body obj) (obj, error) {
	return f.s.Call(method, f.p, path, nil, body)
}

func (f vpnFixture) must(method, path string, body obj) obj {
	f.t.Helper()
	out, err := f.call(method, path, body)
	if err != nil {
		f.t.Fatalf("%s %s: %v", method, path, err)
	}
	return out
}

func (f vpnFixture) code(method, path string, body obj) int {
	f.t.Helper()
	_, err := f.call(method, path, body)
	if err == nil {
		return http.StatusOK
	}
	return ErrorStatus(err)
}

func (f vpnFixture) vm(name, network string) obj {
	f.t.Helper()
	zone := f.region + "-a"
	f.must("POST", "zones/"+zone+"/instances", obj{"name": name, "machineType": "zones/" + zone + "/machineTypes/e2-small",
		"disks":             []any{obj{"boot": true, "initializeParams": obj{"sourceImage": "projects/debian-cloud/global/images/family/debian-12"}}},
		"networkInterfaces": []any{obj{"network": "global/networks/" + network, "subnetwork": "regions/" + f.region + "/subnetworks/" + network}}})
	rel := "projects/" + f.p + "/zones/" + zone + "/instances/" + name
	waitFor(f.t, name+" RUNNING", func() bool {
		f.s.mu.Lock()
		defer f.s.mu.Unlock()
		return str(f.s.res[rel], "status") == "RUNNING"
	})
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	return f.s.res[rel]
}

// conf is inst's guest configuration, its pod reporting pod.
func (f vpnFixture) conf(inst obj, pod string) string {
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	c, _ := f.s.vpcConfigLocked(inst, pod)
	return c
}

// endpoint reports tunnel's endpoint pod at pod and returns its
// configuration.
func (f vpnFixture) endpoint(tunnel, pod string) string {
	f.t.Helper()
	for _, sp := range f.s.BGPSpeakers() {
		if sp.Key == tunnel {
			inst := obj{"selfLink": bgpRel(sp.Key), "name": "cloud-router", "zone": sp.Region + "-a", "status": stRunning,
				"_speaker": sp.Key, "_vpn": sp.Tunnel,
				"networkInterfaces": []any{obj{"network": sp.Network, "networkIP": sp.IP, "accessConfigs": []any{}}}}
			return f.conf(inst, pod)
		}
	}
	f.t.Fatalf("no endpoint for %s: %+v", tunnel, f.s.BGPSpeakers())
	return ""
}

func newVPNFixture(t *testing.T) vpnFixture {
	s, _ := newTestServer(t, Options{VMs: fakeVMs{}})
	f := vpnFixture{t: t, s: s, p: "vpn-p", region: "us-central1"}
	for i, n := range []string{"net-a", "net-b"} {
		f.must("POST", "global/networks", obj{"name": n, "autoCreateSubnetworks": false})
		f.must("POST", "regions/"+f.region+"/subnetworks", obj{"name": n, "network": "global/networks/" + n,
			"ipCidrRange": []string{"10.1.0.0/24", "10.2.0.0/24"}[i]})
		f.must("POST", "regions/"+f.region+"/routers", obj{"name": "r-" + n[4:], "network": "global/networks/" + n,
			"bgp": obj{"asn": []float64{64514, 64515}[i]}})
	}
	return f
}

// TestHAVPNBetweenTwoNetworks (#2383): HA VPN gateways with two
// interfaces and their addresses; tunnels refused without a router, with
// Classic fields or a bad peer; a pair that disagrees on the secret or
// the IKE version; a pair that agrees comes up once both endpoints run;
// getStatus's redundancy; Cloud Router interfaces and BGP peers on the
// tunnels (the peer's address the /30's other); the endpoints' gobgpd
// configuration and their vpn0; the routes each side learns over the
// tunnel reaching the other side's VMs through the endpoint; in-use
// refusals and quota.
func TestHAVPNBetweenTwoNetworks(t *testing.T) {
	f := newVPNFixture(t)
	reg := "regions/" + f.region
	va := f.vm("va", "net-a")
	f.vm("vb", "net-b")
	ga := f.must("POST", reg+"/vpnGateways", obj{"name": "ga", "network": "global/networks/net-a"})
	_ = ga
	f.must("POST", reg+"/vpnGateways", obj{"name": "gb", "network": "global/networks/net-b"})
	g := f.must("GET", reg+"/vpnGateways/ga", nil)
	ifs := sliceOf(g["vpnInterfaces"])
	if len(ifs) != 2 || objOf(ifs[0])["ipAddress"] == objOf(ifs[1])["ipAddress"] || g["stackType"] != "IPV4_ONLY" || g["kind"] != "compute#vpnGateway" {
		t.Fatalf("gateway: %v", g)
	}
	if c := f.code("POST", reg+"/vpnGateways", obj{"name": "g6", "network": "global/networks/net-a", "stackType": "IPV6_ONLY"}); c != http.StatusNotImplemented {
		t.Fatalf("an IPv6-only gateway: %d", c)
	}
	tunnel := func(name, gw, peer, router, secret string, iface float64, ike float64) obj {
		b := obj{"name": name, "vpnGateway": reg + "/vpnGateways/" + gw, "peerGcpGateway": reg + "/vpnGateways/" + peer,
			"vpnGatewayInterface": iface, "sharedSecret": secret, "router": reg + "/routers/" + router}
		if ike != 0 {
			b["ikeVersion"] = ike
		}
		return b
	}
	for name, b := range map[string]obj{
		"no router":  {"name": "x", "vpnGateway": reg + "/vpnGateways/ga", "peerGcpGateway": reg + "/vpnGateways/gb", "sharedSecret": "s"},
		"no secret":  {"name": "x", "vpnGateway": reg + "/vpnGateways/ga", "peerGcpGateway": reg + "/vpnGateways/gb", "router": reg + "/routers/r-a"},
		"peerIp":     {"name": "x", "vpnGateway": reg + "/vpnGateways/ga", "peerGcpGateway": reg + "/vpnGateways/gb", "sharedSecret": "s", "router": reg + "/routers/r-a", "peerIp": "1.2.3.4"},
		"interface":  tunnel("x", "ga", "gb", "r-a", "s", 2, 0),
		"ike 3":      tunnel("x", "ga", "gb", "r-a", "s", 0, 3),
		"other net":  tunnel("x", "ga", "gb", "r-b", "s", 0, 0),
		"both peers": {"name": "x", "vpnGateway": reg + "/vpnGateways/ga", "peerGcpGateway": reg + "/vpnGateways/gb", "peerExternalGateway": "global/externalVpnGateways/e", "sharedSecret": "s", "router": reg + "/routers/r-a"},
	} {
		if c := f.code("POST", reg+"/vpnTunnels", b); c != http.StatusBadRequest {
			t.Errorf("%s: %d", name, c)
		}
	}
	f.must("POST", reg+"/vpnTunnels", tunnel("a0", "ga", "gb", "r-a", "secret-1", 0, 0))
	status := func(name string) (string, string) {
		o := f.must("GET", reg+"/vpnTunnels/"+name, nil)
		return str(o, "status"), str(o, "detailedStatus")
	}
	if st, d := status("a0"); st != "FIRST_HANDSHAKE" || d != detailHandshake {
		t.Fatalf("a tunnel with no peer: %s %q", st, d)
	}
	o := f.must("GET", reg+"/vpnTunnels/a0", nil)
	if o["sharedSecret"] != nil || str(o, "sharedSecretHash") == "" || o["ikeVersion"] != 2.0 || str(o, "peerIp") == "" ||
		len(sliceOf(o["localTrafficSelector"])) != 1 {
		t.Fatalf("the tunnel: %v", o)
	}
	f.must("POST", reg+"/vpnTunnels", tunnel("b0", "gb", "ga", "r-b", "wrong", 0, 0))
	if st, _ := status("a0"); st != "AUTHORIZATION_ERROR" {
		t.Fatalf("secrets differ: %s", st)
	}
	f.must("DELETE", reg+"/vpnTunnels/b0", nil)
	f.must("POST", reg+"/vpnTunnels", tunnel("b0", "gb", "ga", "r-b", "secret-1", 0, 1))
	if st, _ := status("b0"); st != "NEGOTIATION_FAILURE" {
		t.Fatalf("IKE versions differ: %s", st)
	}
	f.must("DELETE", reg+"/vpnTunnels/b0", nil)
	f.must("POST", reg+"/vpnTunnels", tunnel("b0", "gb", "ga", "r-b", "secret-1", 0, 0))
	if st, d := status("a0"); st != "ALLOCATING_RESOURCES" || d != detailAllocating {
		t.Fatalf("a pair whose endpoints do not run yet: %s %q", st, d)
	}
	// Redundancy: interface 0 only.
	gs := f.must("GET", reg+"/vpnGateways/ga/getStatus", nil)
	vc := objOf(sliceOf(objOf(gs["result"])["vpnConnections"])[0])
	if objOf(vc["state"])["state"] != "CONNECTION_REDUNDANCY_NOT_MET" || objOf(vc["state"])["unsatisfiedReason"] != "INCOMPLETE_TUNNELS_COVERAGE" ||
		len(sliceOf(vc["tunnels"])) != 1 {
		t.Fatalf("one tunnel's status: %v", gs)
	}
	f.must("POST", reg+"/vpnTunnels", tunnel("a1", "ga", "gb", "r-a", "secret-2", 1, 0))
	f.must("POST", reg+"/vpnTunnels", tunnel("b1", "gb", "ga", "r-b", "secret-2", 1, 0))
	gs = f.must("GET", reg+"/vpnGateways/ga/getStatus", nil)
	vc = objOf(sliceOf(objOf(gs["result"])["vpnConnections"])[0])
	if objOf(vc["state"])["state"] != "CONNECTION_REDUNDANCY_MET" || !strings.HasSuffix(str(vc, "peerGcpGateway"), "/vpnGateways/gb") {
		t.Fatalf("both interfaces: %v", gs)
	}
	// BGP over the tunnels: interfaces linking them, peers at the /30's
	// other address.
	ra := f.must("GET", reg+"/routers/r-a", nil)
	ra["interfaces"] = []any{obj{"name": "if-a0", "linkedVpnTunnel": reg + "/vpnTunnels/a0", "ipRange": "169.254.0.1/30"},
		obj{"name": "if-a1", "linkedVpnTunnel": reg + "/vpnTunnels/a1"}}
	ra["bgpPeers"] = []any{obj{"name": "p-a0", "interfaceName": "if-a0", "peerAsn": 64515.0}, obj{"name": "p-a1", "interfaceName": "if-a1", "peerAsn": 64515.0}}
	f.must("PATCH", reg+"/routers/r-a", obj{"interfaces": ra["interfaces"], "bgpPeers": ra["bgpPeers"]})
	ra = f.must("GET", reg+"/routers/r-a", nil)
	p0, p1 := objOf(sliceOf(ra["bgpPeers"])[0]), objOf(sliceOf(ra["bgpPeers"])[1])
	if p0["ipAddress"] != "169.254.0.1" || p0["peerIpAddress"] != "169.254.0.2" || p1["ipAddress"] == nil || p1["peerIpAddress"] == nil {
		t.Fatalf("the peers: %v", ra["bgpPeers"])
	}
	a1ip, a1peer := str(p1, "ipAddress"), str(p1, "peerIpAddress")
	f.must("PATCH", reg+"/routers/r-b", obj{
		"interfaces": []any{obj{"name": "if-b0", "linkedVpnTunnel": reg + "/vpnTunnels/b0", "ipRange": "169.254.0.2/30"},
			obj{"name": "if-b1", "linkedVpnTunnel": reg + "/vpnTunnels/b1", "ipRange": a1peer + "/30"}},
		"bgpPeers": []any{obj{"name": "p-b0", "interfaceName": "if-b0", "peerAsn": 64514.0},
			obj{"name": "p-b1", "interfaceName": "if-b1", "peerAsn": 64514.0, "peerIpAddress": a1ip}}})
	if c := f.code("PATCH", reg+"/routers/r-b", obj{"interfaces": []any{obj{"name": "x", "linkedVpnTunnel": reg + "/vpnTunnels/a0"}}}); c != http.StatusBadRequest {
		t.Fatalf("an interface linking another network's tunnel: %d", c)
	}
	// The endpoints: speakers of the tunnels.
	var a0 BGPSpeaker
	for _, sp := range f.s.BGPSpeakers() {
		if strings.HasSuffix(sp.Key, "/vpnTunnels/a0") {
			a0 = sp
		}
	}
	a0rel := "projects/" + f.p + "/regions/" + f.region + "/vpnTunnels/a0"
	b0rel := "projects/" + f.p + "/regions/" + f.region + "/vpnTunnels/b0"
	if a0.Tunnel != a0rel || a0.PeerTunnel != b0rel || a0.Local != "169.254.0.1/30" || a0.NextHop != "169.254.0.1" ||
		!vpnHopNet.Contains(net.ParseIP(a0.IP)) || a0.ASN != 64514 {
		t.Fatalf("a0's endpoint: %+v", a0)
	}
	for _, want := range []string{`router-id = "169.254.0.1"`, `neighbor-address = "169.254.0.2"`, "peer-as = 64515", `local-address = "169.254.0.1"`,
		`ip-prefix = "10.1.0.0/24"`} {
		if !strings.Contains(a0.Config, want) {
			t.Fatalf("a0's gobgpd lacks %q:\n%s", want, a0.Config)
		}
	}
	// Until the peer endpoint reports, no vpn0.
	ca := f.endpoint(a0rel, "10.244.1.10")
	if strings.Contains(ca, "\ntunnel ") || !strings.Contains(ca, "forward\n") || !strings.Contains(ca, "addr "+a0.IP+"\n") ||
		!strings.Contains(ca, `oifname "vpn0" accept`) {
		t.Fatalf("a0's endpoint before its peer runs:\n%s", ca)
	}
	f.endpoint(b0rel, "10.244.2.20")
	ca = f.endpoint(a0rel, "10.244.1.10")
	// IKEv2 (round 2, vpnipsec.go): cbvpnd's configuration, a0 (the lower
	// name) initiating to b0's pod with the gateways' interface addresses
	// as identities.
	ga = f.must("GET", reg+"/vpnGateways/ga", nil)
	gb := f.must("GET", reg+"/vpnGateways/gb", nil)
	ipA, ipB := str(objOf(sliceOf(ga["vpnInterfaces"])[0]), "ipAddress"), str(objOf(sliceOf(gb["vpnInterfaces"])[0]), "ipAddress")
	conf := ipsecConfOf(t, ca)
	if !strings.Contains(ca, "ipsec 169.254.0.1/30\n") || !strings.Contains(ca, "ipsecpeer 10.244.2.20\n") ||
		!strings.Contains(ca, `ip saddr 10.244.2.20 udp dport { 500, 4500 } accept`) || strings.Contains(ca, "\ntunnel ") ||
		!conf.Initiator || conf.Remote != "10.244.2.20" || conf.LocalID != ipA || conf.RemoteID != ipB || conf.PSK != "secret-1" || conf.Device != "vpn0" {
		t.Fatalf("a0's endpoint with its peer running: %+v\n%s", conf, ca)
	}
	if cb := ipsecConfOf(t, f.endpoint(b0rel, "10.244.2.20")); cb.Initiator || cb.Remote != "" || cb.LocalID != ipB || cb.RemoteID != ipA {
		t.Fatalf("b0 answers: %+v", cb)
	}
	if st, d := status("a0"); st != "FIRST_HANDSHAKE" || d != detailHandshake {
		t.Fatalf("both endpoints run, IKE not done: %s %q", st, d)
	}
	f.s.SetIKEState(a0rel, IKEState{Status: "ESTABLISHED"})
	f.s.SetIKEState(b0rel, IKEState{Status: "ESTABLISHED"})
	if st, d := status("a0"); st != "ESTABLISHED" || d != detailEstablished {
		t.Fatalf("both daemons have their SAs: %s %q", st, d)
	}
	if st, _ := status("a1"); st != "ALLOCATING_RESOURCES" {
		t.Fatalf("a1's endpoints do not run: %s", st)
	}
	// What each side learns over the tunnel: through its endpoint.
	up := f.s.opts.Now().Add(-time.Minute)
	f.s.SetBGPState(a0rel, BGPState{Neighbors: []BGPNeighbor{{Address: "169.254.0.2", State: 6, Up: up,
		Learned: []BGPRoute{{Prefix: "10.2.0.0/24", NextHop: "169.254.0.2", MED: 100, ASPath: []uint32{64515}}}}}})
	if c := f.conf(va, "10.244.1.50"); !strings.Contains(c, "routevia 10.2.0.0/24 "+a0.IP+"\n") || !strings.Contains(c, "peer "+a0.IP+" ") {
		t.Fatalf("va's routes:\n%s", c)
	}
	if ca := f.endpoint(a0rel, "10.244.1.10"); !strings.Contains(ca, "tunroute 10.2.0.0/24\n") {
		t.Fatalf("a0's endpoint routes:\n%s", ca)
	}
	rs := objOf(f.must("GET", reg+"/routers/r-a/getRouterStatus", nil)["result"])
	ps := objOf(sliceOf(rs["bgpPeerStatus"])[0])
	best := objOf(sliceOf(rs["bestRoutes"])[0])
	if ps["status"] != "UP" || !strings.HasSuffix(str(ps, "linkedVpnTunnel"), "/vpnTunnels/a0") || !strings.HasSuffix(str(best, "nextHopVpnTunnel"), "/vpnTunnels/a0") {
		t.Fatalf("r-a's status: %v", rs)
	}
	// In use: the gateway by its tunnels, the router by them too.
	if c := f.code("DELETE", reg+"/vpnGateways/ga", nil); c != http.StatusBadRequest {
		t.Fatalf("deleting a gateway in use: %d", c)
	}
	if c := f.code("DELETE", reg+"/routers/r-a", nil); c != http.StatusBadRequest {
		t.Fatalf("deleting a router in use: %d", c)
	}
	if c := f.code("DELETE", "global/networks/net-a", nil); c != http.StatusBadRequest {
		t.Fatalf("deleting a network with a gateway: %d", c)
	}
	// A static route cannot go to an HA tunnel.
	if c := f.code("POST", "global/routes", obj{"name": "r", "network": "global/networks/net-a", "destRange": "10.9.0.0/16",
		"nextHopVpnTunnel": reg + "/vpnTunnels/a0"}); c != http.StatusBadRequest {
		t.Fatalf("a static route through an HA tunnel: %d", c)
	}
	// Labels, under their fingerprint.
	lf := str(f.must("GET", reg+"/vpnTunnels/a0", nil), "labelFingerprint")
	f.must("POST", reg+"/vpnTunnels/a0/setLabels", obj{"labels": obj{"env": "test"}, "labelFingerprint": lf})
	if c := f.code("POST", reg+"/vpnTunnels/a0/setLabels", obj{"labels": obj{}, "labelFingerprint": lf}); c != http.StatusPreconditionFailed {
		t.Fatalf("a stale label fingerprint: %d", c)
	}
	// Aggregated list.
	agg := f.must("GET", "aggregated/vpnTunnels", nil)
	if l := sliceOf(objOf(objOf(agg["items"])[reg])["vpnTunnels"]); len(l) != 4 {
		t.Fatalf("aggregated: %v", agg)
	}
	// Quota: VPN_GATEWAYS.
	for i := 0; i < quotaVPNGateways-2; i++ {
		f.must("POST", reg+"/vpnGateways", obj{"name": "q" + string(rune('a'+i)), "network": "global/networks/net-a"})
	}
	if c := f.code("POST", reg+"/vpnGateways", obj{"name": "over", "network": "global/networks/net-a"}); c != http.StatusForbidden {
		t.Fatalf("over the quota: %d", c)
	}
}

// ipsecConfOf is the cbvpnd configuration in an endpoint's guest
// configuration.
func ipsecConfOf(t *testing.T, conf string) ikeTunnelConfig {
	t.Helper()
	for _, l := range strings.Split(conf, "\n") {
		if b64, ok := strings.CutPrefix(l, "ipsecconf "); ok {
			raw, err := base64.StdEncoding.DecodeString(b64)
			var c struct{ Tunnels []ikeTunnelConfig }
			if err != nil || json.Unmarshal(raw, &c) != nil || len(c.Tunnels) != 1 {
				t.Fatalf("ipsecconf %q: %v", b64, err)
			}
			return c.Tunnels[0]
		}
	}
	t.Fatalf("no ipsecconf in:\n%s", conf)
	return ikeTunnelConfig{}
}

// TestExternalAndClassicVPN (#2383): external VPN gateways' redundancy
// types and interfaces; a Classic VPN pair, STOPPED until each gateway has
// its ESP, UDP 500 and UDP 4500 forwarding rules, then up; a static route
// through a Classic tunnel reaching the VMs and the endpoint; Cloud DNS's
// private forwarding target across the tunnel, once the peer network
// routes 35.199.192.0/19 back.
func TestExternalAndClassicVPN(t *testing.T) {
	f := newVPNFixture(t)
	reg := "regions/" + f.region
	if c := f.code("POST", "global/externalVpnGateways", obj{"name": "e", "redundancyType": "TWO_IPS_REDUNDANCY",
		"interfaces": []any{obj{"id": 0.0, "ipAddress": "192.0.2.1"}}}); c != http.StatusBadRequest {
		t.Fatalf("two-IP redundancy with one interface: %d", c)
	}
	e := f.must("POST", "global/externalVpnGateways", obj{"name": "e", "redundancyType": "SINGLE_IP_INTERNALLY_REDUNDANT",
		"interfaces": []any{obj{"id": 0.0, "ipAddress": "192.0.2.1"}}})
	_ = e
	f.must("POST", reg+"/vpnGateways", obj{"name": "ga", "network": "global/networks/net-a"})
	f.must("POST", reg+"/vpnTunnels", obj{"name": "ext", "vpnGateway": reg + "/vpnGateways/ga", "peerExternalGateway": "global/externalVpnGateways/e",
		"peerExternalGatewayInterface": 0.0, "sharedSecret": "s", "router": reg + "/routers/r-a"})
	if o := f.must("GET", reg+"/vpnTunnels/ext", nil); o["peerIp"] != "192.0.2.1" || o["status"] != "FIRST_HANDSHAKE" {
		t.Fatalf("a tunnel to an external gateway: %v", o)
	}
	if c := f.code("DELETE", "global/externalVpnGateways/e", nil); c != http.StatusBadRequest {
		t.Fatalf("deleting an external gateway in use: %d", c)
	}

	va := f.vm("va", "net-a")
	f.vm("vb", "net-b")
	ips := map[string]string{}
	for _, side := range []string{"a", "b"} {
		f.must("POST", reg+"/targetVpnGateways", obj{"name": "c" + side, "network": "global/networks/net-" + side})
		f.must("POST", reg+"/addresses", obj{"name": "c" + side})
		ips[side] = str(f.must("GET", reg+"/addresses/c"+side, nil), "address")
	}
	if c := f.code("POST", reg+"/forwardingRules", obj{"name": "x", "target": reg + "/targetVpnGateways/ca", "IPProtocol": "ESP"}); c != http.StatusBadRequest {
		t.Fatalf("a VPN forwarding rule without an address: %d", c)
	}
	f.must("POST", reg+"/vpnTunnels", obj{"name": "ca", "targetVpnGateway": reg + "/targetVpnGateways/ca", "peerIp": ips["b"], "sharedSecret": "c"})
	f.must("POST", reg+"/vpnTunnels", obj{"name": "cb", "targetVpnGateway": reg + "/targetVpnGateways/cb", "peerIp": ips["a"], "sharedSecret": "c"})
	if o := f.must("GET", reg+"/vpnTunnels/ca", nil); o["status"] != "STOPPED" {
		t.Fatalf("a Classic tunnel without forwarding rules: %v", o)
	}
	for _, side := range []string{"a", "b"} {
		for _, r := range []obj{{"IPProtocol": "ESP"}, {"IPProtocol": "UDP", "portRange": "500"}, {"IPProtocol": "UDP", "portRange": "4500"}} {
			r["name"] = "c" + side + "-" + strings.ToLower(str(r, "IPProtocol")) + str(r, "portRange")
			r["target"], r["IPAddress"] = reg+"/targetVpnGateways/c"+side, ips[side]
			f.must("POST", reg+"/forwardingRules", r)
		}
	}
	tg := f.must("GET", reg+"/targetVpnGateways/ca", nil)
	if len(sliceOf(tg["tunnels"])) != 1 || len(sliceOf(tg["forwardingRules"])) != 3 || tg["status"] != "READY" {
		t.Fatalf("the Classic gateway: %v", tg)
	}
	if o := f.must("GET", reg+"/vpnTunnels/ca", nil); o["status"] != "ALLOCATING_RESOURCES" {
		t.Fatalf("a Classic pair: %v", o)
	}
	carel := "projects/" + f.p + "/" + reg + "/vpnTunnels/ca"
	cbrel := "projects/" + f.p + "/" + reg + "/vpnTunnels/cb"
	f.endpoint(carel, "10.244.1.11")
	f.endpoint(cbrel, "10.244.2.21")
	if c := ipsecConfOf(t, f.endpoint(carel, "10.244.1.11")); !c.Initiator || c.LocalID != ips["a"] || c.RemoteID != ips["b"] ||
		len(c.LocalTS) != 1 || c.LocalTS[0] != "0.0.0.0/0" {
		t.Fatalf("ca's daemon: %+v", c)
	}
	f.s.SetIKEState(carel, IKEState{Status: "ESTABLISHED"})
	f.s.SetIKEState(cbrel, IKEState{Status: "ESTABLISHED"})
	if o := f.must("GET", reg+"/vpnTunnels/ca", nil); o["status"] != "ESTABLISHED" {
		t.Fatalf("a Classic pair running: %v", o)
	}
	// Static routes through the tunnels.
	f.must("POST", "global/routes", obj{"name": "to-b", "network": "global/networks/net-a", "destRange": "10.2.0.0/24",
		"nextHopVpnTunnel": reg + "/vpnTunnels/ca"})
	if c := f.code("POST", "global/routes", obj{"name": "x", "network": "global/networks/net-b", "destRange": "10.1.0.0/24",
		"nextHopVpnTunnel": reg + "/vpnTunnels/ca"}); c != http.StatusBadRequest {
		t.Fatalf("a route through another network's tunnel: %d", c)
	}
	hops := func() map[string]string {
		f.s.mu.Lock()
		defer f.s.mu.Unlock()
		return f.s.vpnHopsLocked()
	}()
	if c := f.conf(va, "10.244.1.50"); !strings.Contains(c, "routevia 10.2.0.0/24 "+hops[carel]+"\n") {
		t.Fatalf("va's static route through the tunnel:\n%s", c)
	}
	if c := f.endpoint(carel, "10.244.1.11"); !strings.Contains(c, "tunroute 10.2.0.0/24\n") {
		t.Fatalf("ca's endpoint:\n%s", c)
	}
	// Cloud DNS across the tunnel: net-b must route 35.199.192.0/19 back.
	target := func() (string, bool) {
		f.s.mu.Lock()
		defer f.s.mu.Unlock()
		return f.s.vpnTargetNetworkLocked("projects/"+f.p+"/global/networks/net-a", "10.2.0.5")
	}
	if _, ok := target(); ok {
		t.Fatal("a target whose network has no route back")
	}
	f.must("POST", "global/routes", obj{"name": "dns-back", "network": "global/networks/net-b", "destRange": "35.199.192.0/19",
		"nextHopVpnTunnel": reg + "/vpnTunnels/cb"})
	if nw, ok := target(); !ok || !strings.HasSuffix(nw, "/networks/net-b") {
		t.Fatalf("the target across the tunnel: %q %v", nw, ok)
	}
	// Deleting a rule stops the tunnel.
	f.must("DELETE", reg+"/forwardingRules/ca-esp", nil)
	if o := f.must("GET", reg+"/vpnTunnels/cb", nil); o["status"] != "FIRST_HANDSHAKE" {
		t.Fatalf("the peer of a stopped tunnel: %v", o["status"])
	}
}

// TestInterconnectPartnerFlow (#2383): an Interconnect connection stays
// UNPROVISIONED; a Dedicated attachment takes a VLAN tag and link-local
// addresses; a Partner attachment's pairing key, completed by a provider
// attachment in another project (PENDING_CUSTOMER, the router's
// attachment-managed interface and BGP peer), activated by its customer
// (ACTIVE both), deleted (the provider's DEFUNCT, the router's managed
// interface gone).
func TestInterconnectPartnerFlow(t *testing.T) {
	f := newVPNFixture(t)
	reg := "regions/" + f.region
	if c := f.code("POST", "global/interconnects", obj{"name": "ic", "location": "global/interconnectLocations/nowhere",
		"linkType": "LINK_TYPE_ETHERNET_10G_LR", "requestedLinkCount": 1.0, "customerName": "c"}); c != http.StatusNotFound {
		t.Fatalf("an unknown location: %d", c)
	}
	f.must("POST", "global/interconnects", obj{"name": "ic", "location": "global/interconnectLocations/ord-zone1-7",
		"linkType": "LINK_TYPE_ETHERNET_10G_LR", "requestedLinkCount": 2.0, "customerName": "c"})
	ic := f.must("GET", "global/interconnects/ic", nil)
	if ic["state"] != "UNPROVISIONED" || ic["operationalStatus"] != "OS_UNPROVISIONED" || ic["provisionedLinkCount"] != 0.0 {
		t.Fatalf("the interconnect: %v", ic)
	}
	f.must("POST", reg+"/interconnectAttachments", obj{"name": "ded", "interconnect": "global/interconnects/ic", "router": reg + "/routers/r-a"})
	d := f.must("GET", reg+"/interconnectAttachments/ded", nil)
	if d["vlanTag8021q"] != 2.0 || str(d, "cloudRouterIpAddress") == "" || d["state"] != "UNPROVISIONED" || d["type"] != "DEDICATED" {
		t.Fatalf("a Dedicated attachment: %v", d)
	}
	if l := f.must("GET", "global/interconnects/ic", nil); len(sliceOf(l["interconnectAttachments"])) != 1 {
		t.Fatalf("the interconnect's attachments: %v", l)
	}
	// A Partner attachment's Cloud Router has the ASN 16550 (#2383, round 3).
	if c := f.code("POST", reg+"/interconnectAttachments", obj{"name": "pa", "type": "PARTNER", "router": reg + "/routers/r-b"}); c != http.StatusBadRequest {
		t.Fatalf("a Partner attachment on a router of ASN 64515: %d", c)
	}
	f.must("PATCH", reg+"/routers/r-b", obj{"bgp": obj{"asn": 16550.0}})
	f.must("POST", reg+"/interconnectAttachments", obj{"name": "pa", "type": "PARTNER", "router": reg + "/routers/r-b",
		"edgeAvailabilityDomain": "AVAILABILITY_DOMAIN_1"})
	pa := f.must("GET", reg+"/interconnectAttachments/pa", nil)
	key := str(pa, "pairingKey")
	if pa["state"] != "PENDING_PARTNER" || !strings.HasSuffix(key, "/"+f.region+"/1") || pa["adminEnabled"] != false {
		t.Fatalf("a Partner attachment: %v", pa)
	}
	prov := func(method, path string, body obj) (obj, error) {
		return f.s.Call(method, "provider-p", path, nil, body)
	}
	pp := obj{"name": "pp", "type": "PARTNER_PROVIDER", "pairingKey": key, "bandwidth": "BPS_1G", "partnerAsn": "65100",
		"partnerMetadata": obj{"partnerName": "Local provider", "interconnectName": "local-1", "portalUrl": "https://provider.local/"}}
	if _, err := prov("POST", "regions/us-east4/interconnectAttachments", pp); ErrorStatus(err) != http.StatusBadRequest {
		t.Fatalf("a pairing key of another region: %v", err)
	}
	if _, err := prov("POST", reg+"/interconnectAttachments", pp); err != nil {
		t.Fatal(err)
	}
	pa = f.must("GET", reg+"/interconnectAttachments/pa", nil)
	if pa["state"] != "PENDING_CUSTOMER" || pa["bandwidth"] != "BPS_1G" || pa["partnerAsn"] != "65100" || str(pa, "customerRouterIpAddress") == "" {
		t.Fatalf("a Partner attachment its provider completed: %v", pa)
	}
	rb := f.must("GET", reg+"/routers/r-b", nil)
	if len(sliceOf(rb["interfaces"])) != 1 || len(sliceOf(rb["bgpPeers"])) != 1 ||
		objOf(sliceOf(rb["bgpPeers"])[0])["managementType"] != "MANAGED_BY_ATTACHMENT" {
		t.Fatalf("the router Google configured: %v", rb)
	}
	if _, err := prov("POST", reg+"/interconnectAttachments", obj{"name": "pp2", "type": "PARTNER_PROVIDER", "pairingKey": key, "bandwidth": "BPS_1G",
		"partnerMetadata": pp["partnerMetadata"]}); ErrorStatus(err) != http.StatusBadRequest {
		t.Fatalf("a used pairing key: %v", err)
	}
	f.must("PATCH", reg+"/interconnectAttachments/pa", obj{"adminEnabled": true})
	ppo, _ := prov("GET", reg+"/interconnectAttachments/pp", nil)
	if pa = f.must("GET", reg+"/interconnectAttachments/pa", nil); pa["state"] != "ACTIVE" || ppo["state"] != "ACTIVE" {
		t.Fatalf("activated: %v / %v", pa["state"], ppo["state"])
	}
	if c := f.code("DELETE", reg+"/routers/r-b", nil); c != http.StatusBadRequest {
		t.Fatalf("deleting a router an attachment uses: %d", c)
	}
	f.must("DELETE", reg+"/interconnectAttachments/pa", nil)
	ppo, _ = prov("GET", reg+"/interconnectAttachments/pp", nil)
	rb = f.must("GET", reg+"/routers/r-b", nil)
	if ppo["state"] != "DEFUNCT" || rb["interfaces"] != nil || rb["bgpPeers"] != nil {
		t.Fatalf("after the customer deleted it: %v / %v", ppo["state"], rb)
	}
	locs := f.must("GET", "global/interconnectLocations", nil)
	if len(sliceOf(locs["items"])) != len(interconnectLocations) {
		t.Fatalf("locations: %v", locs)
	}
}

// TestTunnelsToAnOnPremSite (#2383, round 2): an HA tunnel to an external
// gateway whose interface is an on-premises site's has an endpoint that
// initiates IKEv2 to the site's router with its interface's address as
// identity; its status is its daemon's; it carries what the router learned
// over it, and a Cloud DNS forwarding target on the site's network is
// reached through it once ESTABLISHED; an IKEv1 tunnel to the site stays
// FIRST_HANDSHAKE; cipherSuite becomes the daemon's proposals.
func TestTunnelsToAnOnPremSite(t *testing.T) {
	f := newVPNFixture(t)
	reg := "regions/" + f.region
	site := OnPremSite{Name: "branch", PublicIPs: []string{"198.51.100.10", "198.51.100.11"}}
	f.s.UseOnPremSites(func() []OnPremSite { return []OnPremSite{site} })
	f.must("POST", "global/externalVpnGateways", obj{"name": "e", "redundancyType": "TWO_IPS_REDUNDANCY",
		"interfaces": []any{obj{"id": 0.0, "ipAddress": "198.51.100.10"}, obj{"id": 1.0, "ipAddress": "198.51.100.11"}}})
	f.must("POST", reg+"/vpnGateways", obj{"name": "ga", "network": "global/networks/net-a"})
	ga := f.must("GET", reg+"/vpnGateways/ga", nil)
	tun := func(name string, iface float64, ike float64, cs obj) {
		b := obj{"name": name, "vpnGateway": reg + "/vpnGateways/ga", "vpnGatewayInterface": iface, "peerExternalGateway": "global/externalVpnGateways/e",
			"peerExternalGatewayInterface": iface, "sharedSecret": "s3cret", "ikeVersion": ike, "router": reg + "/routers/r-a"}
		if cs != nil {
			b["cipherSuite"] = cs
		}
		f.must("POST", reg+"/vpnTunnels", b)
	}
	tun("t0", 0, 2, nil)
	tun("t1", 1, 1, nil)
	rel := func(n string) string { return "projects/" + f.p + "/" + reg + "/vpnTunnels/" + n }
	f.must("PATCH", reg+"/routers/r-a", obj{
		"interfaces": []any{obj{"name": "if0", "linkedVpnTunnel": reg + "/vpnTunnels/t0", "ipRange": "169.254.10.1/30"}},
		"bgpPeers":   []any{obj{"name": "p0", "interfaceName": "if0", "peerIpAddress": "169.254.10.2", "peerAsn": 65010.0}}})
	var sp BGPSpeaker
	for _, x := range f.s.BGPSpeakers() {
		if x.Key == rel("t0") {
			sp = x
		}
	}
	if sp.Site != "branch" || !sp.IPsec || sp.Local != "169.254.10.1/30" || !strings.Contains(sp.Config, "on-premises site branch") {
		t.Fatalf("t0's endpoint: %+v", sp)
	}
	// The site is not running: nothing to initiate to.
	c := ipsecConfOf(t, f.endpoint(rel("t0"), "10.244.1.12"))
	if !c.Initiator || c.Remote != "" || c.RemoteID != "198.51.100.10" || c.LocalID != str(objOf(sliceOf(ga["vpnInterfaces"])[0]), "ipAddress") {
		t.Fatalf("t0's daemon, the site stopped: %+v", c)
	}
	site.Addr = "172.18.0.40"
	conf := f.endpoint(rel("t0"), "10.244.1.12")
	if c := ipsecConfOf(t, conf); c.Remote != "172.18.0.40" || !strings.Contains(conf, "ipsecpeer 172.18.0.40\n") ||
		!strings.Contains(conf, "localaddr "+tunnelDNSSource(rel("t0"))+"/32\n") || !dnsSourceNet.Contains(net.ParseIP(tunnelDNSSource(rel("t0")))) {
		t.Fatalf("t0's endpoint, the site running:\n%s", conf)
	}
	status := func(n string) string { return str(f.must("GET", reg+"/vpnTunnels/"+n, nil), "status") }
	if st := status("t0"); st != "FIRST_HANDSHAKE" {
		t.Fatalf("before the daemon reports: %s", st)
	}
	f.s.SetIKEState(rel("t0"), IKEState{Status: "AUTHORIZATION_ERROR"})
	if o := f.must("GET", reg+"/vpnTunnels/t0", nil); o["status"] != "AUTHORIZATION_ERROR" || o["detailedStatus"] != detailAuth {
		t.Fatalf("the site refused the secret: %v", o)
	}
	f.s.SetIKEState(rel("t0"), IKEState{Status: "ESTABLISHED"})
	if st := status("t0"); st != "ESTABLISHED" {
		t.Fatalf("the daemon has its SAs: %s", st)
	}
	// IKEv1: the site's router speaks IKEv2 only.
	f.endpoint(rel("t1"), "10.244.1.13")
	f.s.SetIKEState(rel("t1"), IKEState{Status: "ESTABLISHED"})
	if st := status("t1"); st != "FIRST_HANDSHAKE" {
		t.Fatalf("an IKEv1 tunnel to the site: %s", st)
	}
	// What the router learns over t0 is carried by it; a forwarding
	// target there is reached through it.
	f.s.SetBGPState(rel("t0"), BGPState{Neighbors: []BGPNeighbor{{Address: "169.254.10.2", State: 6, Up: f.s.opts.Now().Add(-time.Minute),
		Learned: []BGPRoute{{Prefix: "192.168.50.0/24", NextHop: "169.254.10.2", ASPath: []uint32{65010}}}}}})
	if conf := f.endpoint(rel("t0"), "10.244.1.12"); !strings.Contains(conf, "tunroute 192.168.50.0/24\n") {
		t.Fatalf("t0's routes:\n%s", conf)
	}
	f.s.mu.Lock()
	k, ok := f.s.vpnSiteTargetLocked("projects/"+f.p+"/global/networks/net-a", "192.168.50.53")
	_, other := f.s.vpnSiteTargetLocked("projects/"+f.p+"/global/networks/net-a", "192.168.60.53")
	f.s.mu.Unlock()
	if !ok || k != rel("t0") || other {
		t.Fatalf("the forwarding target's tunnel: %s %v %v", k, ok, other)
	}
	// cipherSuite: Google's names become the daemon's proposals.
	if p := ikeProposals(obj{"phase1": obj{"encryption": []any{"AES-GCM-16-256", "AES-CBC-128"}, "prf": []any{"PRF-HMAC-SHA2-256"}, "dh": []any{"Group-14"}}}); strings.Join(p, ",") != "aes256gcm16-prfsha256-modp2048,aes128-sha256-modp2048" {
		t.Fatalf("phase1 proposals: %v", p)
	}
	if p := ikeProposals(obj{"phase1": obj{"dh": []any{"Group-2"}}}); len(p) != 1 || p[0] != "unserved-cipher-suite" {
		t.Fatalf("an unserved group: %v", p)
	}
	if p := espProposals(obj{"phase2": obj{"encryption": []any{"AES-CBC-256", "AES-GCM-16-128"}}}); strings.Join(p, ",") != "aes256-sha256,aes128gcm16" {
		t.Fatalf("phase2 proposals: %v", p)
	}
	if ikeProposals(nil) != nil || espProposals(obj{}) != nil {
		t.Fatal("no cipherSuite: the daemon's defaults")
	}
}
