package main

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// TestConsoleHAVPNOverInterconnect2450 (#2450): HA VPN over Cloud
// Interconnect from the console's forms. Create a router's encryption
// option makes an encrypted Cloud Router (and its page says so);
// Reserve internal static IP address's IPsec Interconnect purpose reserves
// IPSEC_INTERCONNECT ranges (a /30 refused); Add VLAN attachments'
// Encryption IPsec makes encrypted Dedicated attachments on the encrypted
// router, each with its range, listed by the gateway form; an encrypted
// attachment on a plain router is refused with the API's words; Configure
// BGP session on an attachment's page adds the router's interface and
// peer; Create VPN gateway over Cloud Interconnect puts both interfaces on
// the attachments with addresses from the ranges, and its page lists them;
// an attachment of another region is refused.
func TestConsoleHAVPNOverInterconnect2450(t *testing.T) {
	ctx := context.Background()
	api, err := compute.New(compute.Options{})
	if err != nil {
		t.Fatal(err)
	}
	screen := computeScreen{svc: &computeService{api: api}}
	const project, region = "hvi-console", "us-central1"
	nets := computeNetworksProvider{screen}
	if _, err := nets.Create(ctx, project, map[string]string{"name": "net", "subnetMode": "Custom", "subnetName": "net", "subnetRegion": region,
		"subnetRange": "10.3.0.0/24", "routingMode": "Regional"}); err != nil {
		t.Fatal(err)
	}
	routers := computeRoutersProvider{screen}
	for _, r := range []map[string]string{
		{"name": "plain", "network": "net", "region": region, "asn": "64520"},
		{"name": "enc", "network": "net", "region": region, "asn": "64521", "encryptedInterconnectRouter": "true"},
	} {
		if _, err := routers.Create(ctx, project, r); err != nil {
			t.Fatal(err)
		}
	}
	if d, _ := routers.Detail(ctx, project, []string{region, "enc"}); detailProp(d, "Cloud Interconnect with encryption") != "Yes" {
		t.Fatalf("the encrypted router's page = %+v", d)
	}
	if d, _ := routers.Detail(ctx, project, []string{region, "plain"}); detailProp(d, "Cloud Interconnect with encryption") != "No" {
		t.Fatalf("the plain router's page = %+v", d)
	}

	addrs := computeAddressesProvider{screen}
	var reserve console.Action
	for _, a := range addrs.ListActions(ctx, project) {
		if a.ID == "reserve-internal" {
			reserve = a
		}
	}
	if got := vpcFieldNames(reserve.Fields); !strings.HasSuffix(got, "purpose,rangeAddress,prefixLength") {
		t.Fatalf("Reserve internal static IP address fields = %s", got)
	}
	reserveRange := func(name, a, pl string) error {
		return addrs.ActAt(ctx, project, nil, "reserve-internal", map[string]string{"name": name, "network": "net", "region": region,
			"purpose": "IPsec Interconnect", "rangeAddress": a, "prefixLength": pl})
	}
	if err := reserveRange("bad", "192.168.10.0", "30"); err == nil || !strings.Contains(err.Error(), "26 to 29") {
		t.Fatalf("a /30 range: %v", err)
	}
	for i, a := range []string{"192.168.10.0", "192.168.10.8"} {
		if err := reserveRange("range-"+string(rune('0'+i)), a, "29"); err != nil {
			t.Fatal(err)
		}
	}
	il, _ := computeInternalAddressesProvider{addrs}.List(ctx, project)
	if r := vpcRow(il, "range-1"); r == nil || r.Fields["Purpose"] != "IPSEC_INTERCONNECT" || r.Fields["IP address"] != "192.168.10.8/29" {
		t.Fatalf("range-1 row = %+v", r)
	}

	ics := computeInterconnectsProvider{screen}
	icForm := ics.CreateFormFor(ctx, project)
	if _, err := ics.Create(ctx, project, map[string]string{"name": "ic", "location": icForm[2].Options[0], "customerName": "c"}); err != nil {
		t.Fatal(err)
	}
	atts := computeAttachmentsProvider{screen}
	form := atts.CreateFormFor(ctx, project)
	// Encrypt interconnect first, as Google's section is; its encrypted
	// choice is the wizard (#2465), its last field the attachments' MTU.
	if got := vpcFieldNames(form); !strings.HasPrefix(got, "encryption,type,name,") || !strings.HasSuffix(got, "attachment2RangeName,attachment2RangeCidr,mtu") {
		t.Fatalf("Add VLAN attachments fields = %s", got)
	}
	if f := vpcField(form, "attachment1Range"); strings.Join(f.Options, ",") != region+"/range-0,"+region+"/range-1,"+haVPNWizardNew {
		t.Fatalf("the IPsec ranges offered = %v", f.Options)
	}
	att := func(name, router, vlan, rng string) error {
		_, err := atts.Create(ctx, project, map[string]string{"type": "DEDICATED", "name": name, "router": region + "/" + router, "interconnect": "ic",
			"vlanTag8021q": vlan, "mtu": "1440", "encryption": "IPSEC", "ipsecInternalAddresses": rng})
		return err
	}
	if err := att("bad", "plain", "300", ""); err == nil || !strings.Contains(err.Error(), "encryptedInterconnectRouter") {
		t.Fatalf("an encrypted attachment on a plain router: %v", err)
	}
	if err := att("bad", "enc", "300", "europe-west1/range-0"); err == nil || !strings.Contains(err.Error(), "is in europe-west1") {
		t.Fatalf("a range of another region: %v", err)
	}
	for i, n := range []string{"a0", "a1"} {
		if err := att(n, "enc", []string{"301", "302"}[i], region+"/range-"+string(rune('0'+i))); err != nil {
			t.Fatal(err)
		}
	}
	d, _ := atts.Detail(ctx, project, []string{region, "a0"})
	if detailProp(d, "Encryption") != "IPsec" || detailProp(d, "IPsec internal IP address ranges") != "range-0" || detailProp(d, "MTU") != "1440" {
		t.Fatalf("a0's page = %+v", d)
	}
	// Configure HA VPN (#2465) while no gateway uses it, then Configure
	// BGP session, then Delete.
	acts := atts.DetailActions(ctx, project, []string{region, "a0"})
	if len(acts) != 3 || acts[0].ID != "configureHaVpn" || acts[1].ID != "configureBgp" || acts[2].ID != "delete" {
		t.Fatalf("a0's actions = %+v", acts)
	}
	if err := atts.ActAt(ctx, project, []string{region, "a0"}, "configureBgp", map[string]string{"peerName": "p0", "peerAsn": "65020",
		"peerIpAddress": acts[1].Fields[2].Default, "priority": "100"}); err != nil {
		t.Fatal(err)
	}
	r, err := screen.call("GET", project, "regions/"+region+"/routers/enc", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ifs, peers := vmMaps(r, "interfaces"), vmMaps(r, "bgpPeers"); len(ifs) != 1 || !strings.HasSuffix(vpcStr(ifs[0], "linkedInterconnectAttachment"), "/interconnectAttachments/a0") ||
		len(peers) != 1 || vpcStr(peers[0], "peerAsn") != "65020" || vpcStr(peers[0], "peerIpAddress") == "" {
		t.Fatalf("the encrypted router after Configure BGP session = %v", r)
	}

	gws := computeVPNGatewaysProvider{screen}
	gform := gws.CreateFormFor(ctx, project)
	if f := gform[len(gform)-1]; f.Name != "attachment1" || strings.Join(f.Options, ",") != region+"/a0,"+region+"/a1" {
		t.Fatalf("the gateway form's attachments = %+v", f)
	}
	if _, err := gws.Create(ctx, project, map[string]string{"vpnType": "HA", "name": "bad", "network": "net", "region": "us-east1",
		"overInterconnect": "true", "attachment0": region + "/a0", "attachment1": region + "/a1"}); err == nil || !strings.Contains(err.Error(), "the gateway in us-east1") {
		t.Fatalf("attachments of another region: %v", err)
	}
	if _, err := gws.Create(ctx, project, map[string]string{"vpnType": "HA", "name": "gw", "network": "net", "region": region,
		"overInterconnect": "true", "attachment0": region + "/a0", "attachment1": region + "/a1"}); err != nil {
		t.Fatal(err)
	}
	gl, _ := gws.List(ctx, project)
	if row := vpcRow(gl, "gw"); row == nil || row.Fields["IP addresses"] != "0: 192.168.10.0, 1: 192.168.10.8" {
		t.Fatalf("gw row = %+v", row)
	}
	gd, _ := gws.Detail(ctx, project, []string{"vpnGateways", region, "gw"})
	if detailProp(gd, "VLAN attachments") != "interface 0: a0, interface 1: a1" || detailProp(gd, "HA VPN over Cloud Interconnect") != "Yes" {
		t.Fatalf("gw's page = %+v", gd)
	}
}

// TestOnPremSiteTunnelOptions2450 (#2450): an on-premises site's tunnel
// line takes interface= (another of its VPN device addresses) and mtu=
// (HA VPN over Cloud Interconnect's 1354), and refuses any other option.
func TestOnPremSiteTunnelOptions2450(t *testing.T) {
	sp, err := onPremSpecFromForm(map[string]string{"name": "s", "network": "192.168.1.0/24",
		"tunnels": "t1 192.168.10.8 sec 169.254.1.2/30 169.254.1.1 64520 interface=192.168.2.2 mtu=1354\nt0 34.1.2.3 sec 10.0.0.0/24"})
	if err != nil {
		t.Fatal(err)
	}
	if tu := sp.Tunnels[0]; tu.Interface != "192.168.2.2" || tu.MTU != 1354 || tu.InsideIP != "169.254.1.2/30" || tu.BGPPeerASN != 64520 {
		t.Fatalf("the tunnel over Interconnect = %+v", tu)
	}
	if tu := sp.Tunnels[1]; tu.Interface != "" || tu.MTU != 0 || strings.Join(tu.Routes, ",") != "10.0.0.0/24" {
		t.Fatalf("the static tunnel = %+v", tu)
	}
	for _, bad := range []string{"t0 1.2.3.4 s mtu=big", "t0 1.2.3.4 s via=1.2.3.4"} {
		if _, err := onPremSpecFromForm(map[string]string{"name": "s", "network": "192.168.1.0/24", "tunnels": bad}); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
}

// TestOnPremSiteKeepsLearnedHostRoutes2451 (#2451): the site's router
// keeps a learned /32 (an HA VPN over Cloud Interconnect gateway's
// external address), which "ip route show" prints as its bare address.
func TestOnPremSiteKeepsLearnedHostRoutes2451(t *testing.T) {
	got := strings.Join(wantedRoutes([]string{"10.96.1.0/24", "203.0.113.3/32"}), " ")
	if got != "10.96.1.0/24 203.0.113.3/32 203.0.113.3" {
		t.Fatalf("wanted routes: %q", got)
	}
}
