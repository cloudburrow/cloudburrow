package main

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// TestConsoleHAVPNWizard2465 (#2465): HA VPN over Cloud Interconnect as
// Google's console makes it. Add VLAN attachments' Set up HA VPN over
// Interconnect is one wizard for both attachments: it creates the
// encrypted interconnect router (Create new router), each attachment's IP
// address range (Add new IP address range) and VLAN attachment 1 and 2,
// and goes on to the first one's Configure HA VPN; a Partner router of
// another ASN and a /30 range are refused. Configure HA VPN makes the
// peer VPN gateway, the tunnels' Cloud Router, the HA VPN gateway on both
// attachments, a tunnel from each interface with its BGP session, and the
// Dedicated attachments' BGP sessions; it is then gone from the page.
func TestConsoleHAVPNWizard2465(t *testing.T) {
	ctx := context.Background()
	api, err := compute.New(compute.Options{})
	if err != nil {
		t.Fatal(err)
	}
	screen := computeScreen{svc: &computeService{api: api}}
	const project, region = "hvw-console", "us-central1"
	if _, err := (computeNetworksProvider{screen}).Create(ctx, project, map[string]string{"name": "net", "subnetMode": "Custom", "subnetName": "net",
		"subnetRegion": region, "subnetRange": "10.4.0.0/24", "routingMode": "Regional"}); err != nil {
		t.Fatal(err)
	}
	ics := computeInterconnectsProvider{screen}
	icForm := ics.CreateFormFor(ctx, project)
	if _, err := ics.Create(ctx, project, map[string]string{"name": "ic", "location": icForm[2].Options[0], "customerName": "c"}); err != nil {
		t.Fatal(err)
	}
	atts := computeAttachmentsProvider{screen}
	form := atts.CreateFormFor(ctx, project)
	for _, n := range []string{"network", "encryptedRouter", "attachment1Name", "attachment2Name", "gatewayAddresses", "attachment1Range", "attachment2RangeCidr"} {
		if f := vpcField(form, n); f == nil || f.VisibleWhen["encryption"] != "IPSEC" {
			t.Fatalf("the wizard's %s = %+v", n, f)
		}
	}
	if f := vpcField(form, "encryptedRouter"); strings.Join(f.Options, ",") != haVPNWizardNew || f.OptionLabels[haVPNWizardNew] != "Create new router" {
		t.Fatalf("Encrypted interconnect router = %+v", f)
	}
	if f := vpcField(form, "attachment1Range"); f.Default != haVPNWizardNew || f.OptionLabels[haVPNWizardNew] != "Add new IP address range" {
		t.Fatalf("attachment 1's range = %+v", f)
	}
	wizard := func(over map[string]string) map[string]string {
		v := map[string]string{"encryption": "IPSEC", "type": "DEDICATED", "network": "net", "encryptedRouter": haVPNWizardNew,
			"newRouterName": "enc", "newRouterRegion": region, "newRouterAsn": "64531",
			"attachment1Name": "a1", "attachment1Interconnect": "ic", "attachment1Vlan": "501",
			"attachment2Name": "a2", "attachment2Interconnect": "ic", "attachment2Vlan": "502",
			"gatewayAddresses": "INTERNAL", "attachment1Range": haVPNWizardNew, "attachment1RangeName": "r1", "attachment1RangeCidr": "192.168.20.0/29",
			"attachment2Range": haVPNWizardNew, "attachment2RangeName": "r2", "attachment2RangeCidr": "192.168.20.8/29", "mtu": "1440"}
		for k, x := range over {
			v[k] = x
		}
		return v
	}
	if _, err := atts.Create(ctx, project, wizard(map[string]string{"type": "PARTNER", "newRouterName": "bad"})); err == nil || !strings.Contains(err.Error(), "16550") {
		t.Fatalf("a Partner pair on ASN 64531: %v", err)
	}
	if _, err := atts.Create(ctx, project, wizard(map[string]string{"newRouterName": "enc0", "attachment2RangeCidr": "192.168.20.8/30"})); err == nil || !strings.Contains(err.Error(), "26 to 29") {
		t.Fatalf("a /30 range: %v", err)
	}
	// Refused before anything was made.
	if _, err := screen.call("GET", project, "regions/"+region+"/routers/enc0", nil, nil); err == nil {
		t.Fatal("the refused wizard left its router behind")
	}
	if _, err := atts.Create(ctx, project, wizard(nil)); err != nil {
		t.Fatal(err)
	}
	name := "a1"
	if path, action := atts.CreateNext(wizard(nil), name); strings.Join(path, "/") != region+"/a1" || action != "configureHaVpn" {
		t.Fatalf("the wizard goes on to %v %q", path, action)
	}
	if path, _ := atts.CreateNext(map[string]string{"encryption": "NONE"}, "plain"); path != nil {
		t.Fatalf("a plain attachment goes on to %v", path)
	}
	r, err := screen.call("GET", project, "regions/"+region+"/routers/enc", nil, nil)
	if err != nil || r["encryptedInterconnectRouter"] != true {
		t.Fatalf("the wizard's router = %v, %v", r, err)
	}
	for i, n := range []string{"a1", "a2"} {
		a, err := atts.attachment(project, []string{region, n})
		if err != nil {
			t.Fatal(err)
		}
		rs := vpcStrs(a, "ipsecInternalAddresses")
		if vpcStr(a, "encryption") != "IPSEC" || len(rs) != 1 || vpcLast(rs[0]) != []string{"r1", "r2"}[i] || vpcStr(a, "vlanTag8021q") != []string{"501", "502"}[i] {
			t.Fatalf("attachment %s = %v", n, a)
		}
	}

	acts := atts.DetailActions(ctx, project, []string{region, "a1"})
	if len(acts) != 3 || acts[0].ID != "configureHaVpn" || !acts[0].Page {
		t.Fatalf("a1's actions = %+v", acts)
	}
	if f := vpcField(acts[0].Fields, "attachment1"); f == nil || f.Default != region+"/a2" || strings.Join(f.Options, ",") != region+"/a2" {
		t.Fatalf("Configure HA VPN's interface 1 = %+v", f)
	}
	for _, n := range []string{"tunnel0PeerInterface", "tunnel1IkeVersion", "tunnel1Secret", "bgpPeerAsn", "attachmentPeerAsn"} {
		if vpcField(acts[0].Fields, n) == nil {
			t.Fatalf("Configure HA VPN has no %s: %s", n, vpcFieldNames(acts[0].Fields))
		}
	}
	if err := atts.ActAt(ctx, project, []string{region, "a1"}, "configureHaVpn", map[string]string{"attachment0": region + "/a1", "gatewayName": "gw",
		"attachment1": region + "/a2", "peerGateway": haVPNWizardNew, "peerName": "peer", "peerIp0": "192.168.30.1", "peerIp1": "192.168.30.2",
		"tunnelRouter": haVPNWizardNew, "newTunnelRouterName": "vpn-router", "newTunnelRouterAsn": "64532",
		"tunnel0Name": "t0", "tunnel0PeerInterface": "0", "tunnel0IkeVersion": "2", "tunnel0Secret": "s0",
		"tunnel1Name": "t1", "tunnel1PeerInterface": "1", "tunnel1IkeVersion": "2", "tunnel1Secret": "s1",
		"bgpPeerAsn": "65030", "tunnel0BgpIp": "169.254.70.1", "tunnel0PeerBgpIp": "169.254.70.2", "attachmentPeerAsn": "65030"}); err != nil {
		t.Fatal(err)
	}
	g, err := screen.call("GET", project, "regions/"+region+"/vpnGateways/gw", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ifs := vmMaps(g, "vpnInterfaces")
	if len(ifs) != 2 || vpcLast(vpcStr(ifs[0], "interconnectAttachment")) != "a1" || vpcLast(vpcStr(ifs[1], "interconnectAttachment")) != "a2" ||
		vpcStr(ifs[0], "ipAddress") != "192.168.20.0" || vpcStr(ifs[1], "ipAddress") != "192.168.20.8" {
		t.Fatalf("the gateway Configure HA VPN made = %v", g)
	}
	for i, n := range []string{"t0", "t1"} {
		tu, err := screen.call("GET", project, "regions/"+region+"/vpnTunnels/"+n, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if vpcStr(tu, "vpnGatewayInterface") != []string{"0", "1"}[i] || vpcStr(tu, "peerExternalGatewayInterface") != []string{"0", "1"}[i] ||
			vpcLast(vpcStr(tu, "router")) != "vpn-router" || vpcLast(vpcStr(tu, "peerExternalGateway")) != "peer" {
			t.Fatalf("tunnel %s = %v", n, tu)
		}
	}
	vr, _ := screen.call("GET", project, "regions/"+region+"/routers/vpn-router", nil, nil)
	if peers := vmMaps(vr, "bgpPeers"); len(peers) != 2 || vpcStr(peers[0], "peerIpAddress") != "169.254.70.2" || vpcStr(peers[1], "peerAsn") != "65030" {
		t.Fatalf("the tunnels' router = %v", vr)
	}
	er, _ := screen.call("GET", project, "regions/"+region+"/routers/enc", nil, nil)
	if ifs, peers := vmMaps(er, "interfaces"), vmMaps(er, "bgpPeers"); len(ifs) != 2 || len(peers) != 2 {
		t.Fatalf("the encrypted router's BGP sessions = %v", er)
	}
	if acts := atts.DetailActions(ctx, project, []string{region, "a1"}); len(acts) != 2 || acts[0].ID != "configureBgp" {
		t.Fatalf("a1's actions on a gateway = %+v", acts)
	}
	if err := atts.ActAt(ctx, project, []string{region, "a1"}, "configureHaVpn", map[string]string{"gatewayName": "gw2"}); err == nil || !strings.Contains(err.Error(), "already on an HA VPN gateway") {
		t.Fatalf("Configure HA VPN twice: %v", err)
	}
}
