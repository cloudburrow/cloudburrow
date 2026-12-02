package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/ipsec"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

func testSite() OnPremSiteSpec {
	return OnPremSiteSpec{Name: "branch", Interfaces: []string{"198.51.100.10", "198.51.100.11"}, Network: "192.168.50.0/24", ASN: 65010,
		Tunnels: []OnPremTunnelSpec{
			{Name: "t0", PeerIP: "34.1.2.3", SharedSecret: "s3cret", InsideIP: "169.254.10.2/30", BGPPeerIP: "169.254.10.1", BGPPeerASN: 64514},
			{Name: "t1", Interface: "198.51.100.11", PeerIP: "34.1.2.4", SharedSecret: "s3cret", Routes: []string{"10.1.0.0/24"}}},
		Hosts: []OnPremHostSpec{{Name: "db", IP: "192.168.50.10", Command: "dnsd"}}}
}

// TestOnPremSiteSpec (#2383): a site's defaults and the configurations of
// its router: cbvpnd answering each tunnel with its interface as identity,
// gobgpd peering over the tunnels with BGP, the forward table between the
// site's network and its tunnels only.
func TestOnPremSiteSpec(t *testing.T) {
	sp := testSite()
	if err := sp.validate(); err != nil {
		t.Fatal(err)
	}
	if sp.Router != "192.168.50.254" || sp.Advertise[0] != "192.168.50.0/24" || sp.Tunnels[0].Interface != "198.51.100.10" {
		t.Fatalf("defaults: %+v", sp)
	}
	files := routerFiles(sp)
	var cfg ipsec.Config
	if err := json.Unmarshal([]byte(files["cbvpn.json"]), &cfg); err != nil || len(cfg.Tunnels) != 2 {
		t.Fatalf("cbvpn.json: %v\n%s", err, files["cbvpn.json"])
	}
	t1 := cfg.Tunnels[1]
	if t1.Initiator || t1.LocalID != "198.51.100.11" || t1.RemoteID != "34.1.2.4" || t1.PSK != "s3cret" || t1.Device != "vpn1" {
		t.Fatalf("t1: %+v", t1)
	}
	for _, want := range []string{"as = 65010", `neighbor-address = "169.254.10.1"`, "peer-as = 64514", `local-address = "169.254.10.2"`, "hold-time = 60"} {
		if !strings.Contains(files["gobgpd.toml"], want) {
			t.Fatalf("gobgpd.toml lacks %q:\n%s", want, files["gobgpd.toml"])
		}
	}
	if strings.Count(files["gobgpd.toml"], "[[neighbors]]") != 1 {
		t.Fatalf("t1 has no BGP:\n%s", files["gobgpd.toml"])
	}
	if !strings.Contains(files["site.nft"], `iifname "vpn*" ip daddr 192.168.50.0/24 accept`) || !strings.Contains(files["site.nft"], "policy drop") {
		t.Fatalf("site.nft:\n%s", files["site.nft"])
	}
	for _, bad := range []func(*OnPremSiteSpec){
		func(s *OnPremSiteSpec) { s.Name = "Branch" },
		func(s *OnPremSiteSpec) { s.Interfaces = nil },
		func(s *OnPremSiteSpec) { s.Network = "192.168.50.1/24" },
		func(s *OnPremSiteSpec) { s.Router = "192.168.50.1" },
		func(s *OnPremSiteSpec) { s.Tunnels[0].Interface = "203.0.113.1" },
		func(s *OnPremSiteSpec) { s.Tunnels[0].SharedSecret = "" },
		func(s *OnPremSiteSpec) { s.Tunnels[0].BGPPeerASN = 0 },
		func(s *OnPremSiteSpec) { s.Hosts[0].IP = "10.0.0.1" },
		func(s *OnPremSiteSpec) { s.Hosts[0].IP = "192.168.50.254" },
	} {
		s := testSite()
		bad(&s)
		if s.validate() == nil {
			t.Fatalf("accepted %+v", s)
		}
	}
}

// TestOnPremSitesAPI: /admin/onprem/sites puts, lists, gets and deletes
// sites, refuses an interface or range another site has, persists them,
// and hands Compute Engine their interfaces.
func TestOnPremSitesAPI(t *testing.T) {
	file := filepath.Join(t.TempDir(), "onprem.json")
	svc := &computeService{cfg: config.Config{Name: "t"}}
	svc.onprem = newOnPremSites(svc, file)
	mux := http.NewServeMux()
	onPremRoutes(mux, func(h http.HandlerFunc) http.HandlerFunc { return h }, svc)
	do := func(method, path, body string) (int, string) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	raw, _ := json.Marshal(testSite())
	if c, b := do("PUT", "/admin/onprem/sites/branch", string(raw)); c != 200 || !strings.Contains(b, `"state":"PROVISIONING"`) {
		t.Fatalf("put: %d %s", c, b)
	}
	other := testSite()
	other.Name, other.Network, other.Hosts = "hq", "192.168.60.0/24", nil
	raw2, _ := json.Marshal(other)
	if c, b := do("PUT", "/admin/onprem/sites/hq", string(raw2)); c != 400 || !strings.Contains(b, "is site branch's") {
		t.Fatalf("a taken interface: %d %s", c, b)
	}
	if c, _ := do("PUT", "/admin/onprem/sites/other", string(raw)); c != 400 {
		t.Fatalf("a name not the path's: %d", c)
	}
	if c, b := do("GET", "/admin/onprem/sites", ""); c != 200 || !strings.Contains(b, `"name":"branch"`) {
		t.Fatalf("list: %d %s", c, b)
	}
	if got := svc.onprem.computeSites(); len(got) != 1 || got[0].Name != "branch" || len(got[0].PublicIPs) != 2 || got[0].Addr != "" {
		t.Fatalf("Compute Engine's sites: %+v", got)
	}
	if again := newOnPremSites(svc, file); len(again.list()) != 1 {
		t.Fatal("not persisted")
	}
	if c, _ := do("DELETE", "/admin/onprem/sites/branch", ""); c != 200 {
		t.Fatalf("delete: %d", c)
	}
	if c, _ := do("GET", "/admin/onprem/sites/branch", ""); c != 404 {
		t.Fatalf("get after delete: %d", c)
	}
}

// TestCBVPNDImage: the GoBGP image builds cbvpnd from the sources this
// binary embeds, and its tag hashes them; an IKEv2 endpoint's pod runs it
// beside the agent, sharing /run/cbvpn; its state file is the tunnel's.
func TestCBVPNDImage(t *testing.T) {
	ctx := cbvpndContext()
	if !strings.Contains(string(ctx["go.mod"]), "module github.com/cloudburrow/cloudburrow") || len(ctx["internal/ipsec/daemon.go"]) == 0 ||
		ctx["internal/ipsec/ipsec_test.go"] != nil || !strings.Contains(string(ctx["cmd/cbvpnd/main.go"]), "ipsec.Main()") {
		t.Fatalf("cbvpnd's context: %d files", len(ctx))
	}
	if !strings.HasPrefix(gobgpImageRef(), "cloudburrow-gobgp:") || !strings.Contains(gobgpDockerfile, "/go/bin/cbvpnd /usr/bin/") {
		t.Fatal(gobgpImageRef())
	}
	sp := compute.BGPSpeaker{Key: "k", IPsec: true}
	m := bgpPodManifest("ns", "p", sp, "vm:1", "bgp:1", "guest")
	if !strings.Contains(m, `"name":"ike"`) || !strings.Contains(m, "/run/cbvpn/state.json") || !strings.Contains(m, `"emptyDir"`) {
		t.Fatalf("an IPsec endpoint's pod: %s", m)
	}
	if m := bgpPodManifest("ns", "p", compute.BGPSpeaker{Key: "k"}, "vm:1", "bgp:1", "guest"); strings.Contains(m, `"name":"ike"`) {
		t.Fatalf("a VXLAN endpoint's pod: %s", m)
	}
	st, err := parseIKEState(`{"tunnels":{"t":{"status":"ESTABLISHED","ike":"aes256gcm16-prfsha256-ecp256","inPackets":3}}}`)
	if err != nil || st.Status != "ESTABLISHED" || st.IKE != "aes256gcm16-prfsha256-ecp256" || st.InPackets != 3 {
		t.Fatalf("state: %+v %v", st, err)
	}
	if _, err := parseIKEState(`{"tunnels":{}}`); err == nil {
		t.Fatal("no tunnel")
	}
}
