package main

import (
	"context"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// TestConsoleVPNAndInterconnect2383 (#2383): Create a VPN's gateway step
// (HA and Classic) and tunnel step (HA to a Google Cloud gateway, with its
// IKE pre-shared key), the tunnels tab's status and BGP session status,
// Configure BGP session from a tunnel's page, a gateway's page with its
// tunnels and redundancy, a peer VPN gateway, Create route to a Classic
// tunnel, the Cloud Routers page's sessions; Interconnect's Order a
// connection and Add VLAN attachments (Partner), with a pairing key and
// Activate.
func TestConsoleVPNAndInterconnect2383(t *testing.T) {
	ctx := context.Background()
	api, err := compute.New(compute.Options{})
	if err != nil {
		t.Fatal(err)
	}
	screen := computeScreen{svc: &computeService{api: api}}
	const project, region = "vpn-console", "us-central1"
	nets := computeNetworksProvider{screen}
	routers := computeRoutersProvider{screen}
	for i, n := range []string{"net-a", "net-b"} {
		if _, err := nets.Create(ctx, project, map[string]string{"name": n, "subnetMode": "Custom", "subnetName": n, "subnetRegion": region,
			"subnetRange": []string{"10.1.0.0/24", "10.2.0.0/24"}[i], "routingMode": "Regional"}); err != nil {
			t.Fatal(err)
		}
		if _, err := routers.Create(ctx, project, map[string]string{"name": "r-" + n, "network": n, "region": region,
			"asn": []string{"64514", "64515"}[i]}); err != nil {
			t.Fatal(err)
		}
	}
	gws := computeVPNGatewaysProvider{screen}
	if got := vpcFieldNames(gws.CreateFormFor(ctx, project)); got != "vpnType,name,description,network,region,stackType,overInterconnect,attachment0,attachment1" {
		t.Fatalf("Create a VPN gateway fields = %s", got)
	}
	for _, n := range []string{"a", "b"} {
		if _, err := gws.Create(ctx, project, map[string]string{"vpnType": "HA", "name": "gw-" + n, "network": "net-" + n, "region": region}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := gws.Create(ctx, project, map[string]string{"vpnType": "CLASSIC", "name": "classic", "network": "net-a", "region": region}); err != nil {
		t.Fatal(err)
	}
	gl, _ := gws.List(ctx, project)
	if r := vpcRow(gl, "gw-a"); r == nil || r.Fields["VPN gateway type"] != "High availability" || !strings.Contains(r.Fields["IP addresses"], "1: ") {
		t.Fatalf("gw-a row = %+v", r)
	}
	if r := vpcRow(gl, "classic"); r == nil || r.Fields["VPN gateway type"] != "Classic" {
		t.Fatalf("classic row = %+v", r)
	}

	tuns := computeVPNTunnelsProvider{screen}
	form := tuns.CreateFormFor(ctx, project)
	if got := vpcFieldNames(form); !strings.Contains(got, "gateway,interface,peerType,peerGcpGateway,peerExternalGateway") || !strings.HasSuffix(got, "ikeVersion,sharedSecret") {
		t.Fatalf("Create a VPN tunnel fields = %s", got)
	}
	for _, side := range [][2]string{{"a", "b"}, {"b", "a"}} {
		if _, err := tuns.Create(ctx, project, map[string]string{"vpnType": "HA", "name": "t-" + side[0], "gateway": region + "/gw-" + side[0], "interface": "0",
			"peerType": "gcp", "peerGcpGateway": region + "/gw-" + side[1], "router": region + "/r-net-" + side[0], "ikeVersion": "2", "sharedSecret": "console-secret"}); err != nil {
			t.Fatal(err)
		}
	}
	tl, _ := tuns.List(ctx, project)
	if r := vpcRow(tl, "t-a"); r == nil || r.Status != "Established" || r.Fields["BGP session status"] != "BGP not configured" || r.Fields["Peer VPN gateway"] != "gw-b" {
		t.Fatalf("t-a row = %+v", r)
	}
	acts := tuns.DetailActions(ctx, project, []string{region, "t-a"})
	if len(acts) != 2 || acts[0].ID != "configureBgp" {
		t.Fatalf("a tunnel's actions = %+v", acts)
	}
	if err := tuns.ActAt(ctx, project, []string{region, "t-a"}, "configureBgp", map[string]string{"peerName": "bgp-a", "peerAsn": "64515",
		"ipAddress": "169.254.0.1", "priority": "100"}); err != nil {
		t.Fatal(err)
	}
	if err := tuns.ActAt(ctx, project, []string{region, "t-b"}, "configureBgp", map[string]string{"peerName": "bgp-b", "peerAsn": "64514",
		"ipAddress": "169.254.0.2", "peerIpAddress": "169.254.0.1"}); err != nil {
		t.Fatal(err)
	}
	tl, _ = tuns.List(ctx, project)
	if r := vpcRow(tl, "t-a"); r == nil || r.Fields["BGP session status"] != "BGP not established" {
		t.Fatalf("t-a with a session = %+v", r)
	}
	d, _ := tuns.Detail(ctx, project, []string{region, "t-a"})
	if d.Unavailable != "" || !strings.Contains(vpcProps(d), "Tunnel is up and running.") {
		t.Fatalf("t-a's page = %+v", d)
	}
	rl, _ := routers.List(ctx, project)
	if r := vpcRow(rl, "r-net-a"); r == nil || r.Fields["Interconnect / VPN gateway"] != "t-a" || r.Fields["BGP sessions"] != "1 down" {
		t.Fatalf("r-net-a row = %+v", r)
	}
	gd, _ := gws.Detail(ctx, project, []string{"vpnGateways", region, "gw-a"})
	if len(gd.Sections) != 2 || gd.Sections[1].Listing.Total != 1 || !strings.Contains(vpcProps(gd), "gw-b: redundancy not met") {
		t.Fatalf("gw-a's page = %+v", gd)
	}

	peers := computePeerVPNGatewaysProvider{screen}
	if _, err := peers.Create(ctx, project, map[string]string{"name": "onprem", "interfaces": "2", "ip0": "192.0.2.1", "ip1": "192.0.2.2"}); err != nil {
		t.Fatal(err)
	}
	pl, _ := peers.List(ctx, project)
	if r := vpcRow(pl, "onprem"); r == nil || r.Fields["Interfaces"] != "2" {
		t.Fatalf("onprem row = %+v", r)
	}

	// Classic tunnel and a route to it.
	if _, err := tuns.Create(ctx, project, map[string]string{"vpnType": "CLASSIC", "name": "ct", "targetVpnGateway": region + "/classic",
		"peerIp": "192.0.2.50", "sharedSecret": "s"}); err != nil {
		t.Fatal(err)
	}
	routes := computeRoutesProvider{screen}
	if _, err := routes.Create(ctx, project, map[string]string{"name": "to-onprem", "network": "net-a", "destRange": "192.168.50.0/24",
		"priority": "1000", "nextHop": hopVPN, "nextHopVpnTunnel": region + "/ct"}); err != nil {
		t.Fatal(err)
	}
	if _, err := routes.Create(ctx, project, map[string]string{"name": "to-ha", "network": "net-a", "destRange": "192.168.51.0/24",
		"priority": "1000", "nextHop": hopVPN, "nextHopVpnTunnel": region + "/t-a"}); err == nil {
		t.Fatal("a static route to an HA tunnel")
	}

	// Interconnect.
	ics := computeInterconnectsProvider{screen}
	icForm := ics.CreateFormFor(ctx, project)
	if icForm[2].Name != "location" || len(icForm[2].Options) == 0 {
		t.Fatalf("Order connection's locations = %+v", icForm[2])
	}
	if _, err := ics.Create(ctx, project, map[string]string{"name": "ic", "location": icForm[2].Options[0], "customerName": "c"}); err != nil {
		t.Fatal(err)
	}
	il, _ := ics.List(ctx, project)
	if r := vpcRow(il, "ic"); r == nil || r.Status != "Unprovisioned" {
		t.Fatalf("ic row = %+v", r)
	}
	if _, err := routers.Create(ctx, project, map[string]string{"name": "r-partner", "network": "net-b", "region": region, "asn": "16550"}); err != nil {
		t.Fatal(err)
	}
	atts := computeAttachmentsProvider{screen}
	if _, err := atts.Create(ctx, project, map[string]string{"type": "PARTNER", "name": "pa", "router": region + "/r-partner",
		"edgeAvailabilityDomain": "AVAILABILITY_DOMAIN_1", "mtu": "1500"}); err != nil {
		t.Fatal(err)
	}
	al, _ := atts.List(ctx, project)
	r := vpcRow(al, "pa")
	if r == nil || r.Status != "Pending partner" || !strings.HasSuffix(r.Fields["Pairing key"], "/"+region+"/1") {
		t.Fatalf("pa row = %+v", r)
	}
	if _, err := api.Call("POST", "provider-p", "regions/"+region+"/interconnectAttachments", nil, map[string]any{"name": "pp", "type": "PARTNER_PROVIDER",
		"pairingKey": r.Fields["Pairing key"], "bandwidth": "BPS_1G",
		"partnerMetadata": map[string]any{"partnerName": "P", "interconnectName": "i", "portalUrl": "https://p.invalid/"}}); err != nil {
		t.Fatal(err)
	}
	acts = atts.DetailActions(ctx, project, []string{region, "pa"})
	if len(acts) != 2 || acts[0].ID != "activate" {
		t.Fatalf("pa's actions = %+v", acts)
	}
	if err := atts.ActAt(ctx, project, []string{region, "pa"}, "activate", nil); err != nil {
		t.Fatal(err)
	}
	al, _ = atts.List(ctx, project)
	if r := vpcRow(al, "pa"); r == nil || r.Status != "Active" {
		t.Fatalf("pa activated = %+v", r)
	}
	// Deleting.
	if err := gws.ActAt(ctx, project, []string{"vpnGateways", region, "gw-a"}, "delete", nil); err == nil {
		t.Fatal("deleted a gateway with a tunnel")
	}
	if err := atts.ActAt(ctx, project, []string{region, "pa"}, "delete", nil); err != nil {
		t.Fatal(err)
	}
	if acts := peers.DetailActions(ctx, project, []string{"onprem"}); len(acts) != 1 || acts[0].ID != "delete" {
		t.Fatalf("a peer gateway's actions = %+v", acts)
	}
	if acts := ics.DetailActions(ctx, project, []string{"ic"}); len(acts) != 1 || acts[0].ID != "delete" {
		t.Fatalf("a connection's actions = %+v", acts)
	}
	if err := ics.ActAt(ctx, project, []string{"ic"}, "delete", nil); err != nil {
		t.Fatal(err)
	}
	if err := peers.ActAt(ctx, project, []string{"onprem"}, "delete", nil); err != nil {
		t.Fatal(err)
	}
}

// TestConsoleInterconnectDetail2383 (#2383, round 3): a Dedicated
// connection's page is Unprovisioned with no circuits until an on-premises
// site is cross-connected to it, then Active with its circuits up and
// their light levels.
func TestConsoleInterconnectDetail2383(t *testing.T) {
	ctx := context.Background()
	api, err := compute.New(compute.Options{})
	if err != nil {
		t.Fatal(err)
	}
	const project = "ic-console"
	site := compute.OnPremSite{Name: "dc"}
	api.UseOnPremSites(func() []compute.OnPremSite { return []compute.OnPremSite{site} })
	p := computeInterconnectsProvider{computeScreen{svc: &computeService{api: api}}}
	if _, err := p.Create(ctx, project, map[string]string{"name": "ic", "location": "ord-zone1-7", "requestedLinkCount": "2", "customerName": "c"}); err != nil {
		t.Fatal(err)
	}
	val := func(name string) (map[string]string, int) {
		d, err := p.Detail(ctx, project, []string{"ic"})
		if err != nil || d.Unavailable != "" || len(d.Sections) != 3 {
			t.Fatalf("detail: %+v %v", d, err)
		}
		m := map[string]string{}
		for _, pr := range d.Sections[0].Groups[0].Properties {
			m[pr.Label] = pr.Value
		}
		return m, len(d.Sections[1].Listing.Items)
	}
	if m, n := val("ic"); m["Status"] != "Unprovisioned" || m["Provisioned circuits"] != "0" || n != 0 || m["Bundle status"] != "Down" {
		t.Fatalf("before the cross-connect: %v %d", m, n)
	}
	site.Addr, site.CrossConnects = "172.18.0.9", []string{"projects/" + project + "/global/interconnects/ic"}
	m, n := val("ic")
	if m["Status"] != "Active" || m["Provisioned circuits"] != "2" || n != 2 || m["Bundle status"] != "Up" || !strings.Contains(m["Circuit IDs"], "GCP-") {
		t.Fatalf("cross-connected: %v %d", m, n)
	}
	d, _ := p.Detail(ctx, project, []string{"ic"})
	for _, r := range d.Sections[1].Listing.Items {
		if r.Status != "Up" || !strings.Contains(r.Fields["Receive light level"], "dBm (Ok)") || r.Fields["LACP"] != "Active" {
			t.Fatalf("circuit = %+v", r)
		}
	}
}
