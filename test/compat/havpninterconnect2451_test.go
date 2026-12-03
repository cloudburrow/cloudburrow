//go:build compat

package compat

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

// covers: compute.routers.insert, compute.interconnectAttachments.insert, compute.interconnectAttachments.patch, compute.interconnectAttachments.get, compute.vpnGateways.insert, compute.vpnGateways.get, compute.externalVpnGateways.insert, compute.vpnTunnels.insert, compute.routers.getRouterStatus
//
// TestHAVPNOverPartnerInterconnectThroughTheGoClient2451 (#2451), the
// official compute/apiv1 REST clients: HA VPN over Cloud Interconnect on
// two encrypted Partner attachments (a Layer 3 provider completes them by
// their pairing keys, as how-to/partner/creating-vlan-attachments has it,
// on an encrypted Cloud Router of ASN 16550), without
// ipsecInternalAddresses, so the gateway's interfaces take "two regional
// external IP addresses" (how-to/ha-vpn-interconnect-internal-ips), and
// three tunnels, two of them on interface 0 to two peer interfaces
// ("multiple tunnels to each interface ... as long as there are
// interfaces on the peer VPN gateway that have not yet been mapped",
// concepts/ha-vpn-interconnect). The site learns only the gateway's
// addresses over the attachments; every tunnel is ESTABLISHED with its
// BGP session UP; a VM and a host of the site reach each other, and ESP
// crosses each of the three tunnels.
func TestHAVPNOverPartnerInterconnectThroughTheGoClient2451(t *testing.T) {
	h := New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	device := []string{"192.168.253.1", "192.168.253.2", "192.168.253.3"} // the site's VPN device
	l := newOnPremLab(ctx, t, h, "ct-hvp", "10.96.1.0/24", 64597, device[:2])
	opts := computeOpts(t, h)
	const lan = "192.168.197.0/24"
	atts, _ := computeapi.NewInterconnectAttachmentsRESTClient(ctx, opts...)
	ext, _ := computeapi.NewExternalVpnGatewaysRESTClient(ctx, opts...)
	var cleanups []func(context.Context)
	t.Cleanup(func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i](context.Background())
		}
	})
	later := func(f func(c context.Context) (*computeapi.Operation, error)) {
		cleanups = append(cleanups, func(c context.Context) {
			if op, err := f(c); err == nil {
				_ = op.Wait(c)
			}
		})
	}
	// The Cloud Interconnect tier: Partner Interconnect's encrypted router
	// (ASN 16550) and two encrypted Partner attachments, one per edge
	// availability domain, without ranges.
	enc := l.network + "-enc"
	l.wait(l.routers.Insert(ctx, &computepb.InsertRouterRequest{Project: l.p, Region: l.region, RouterResource: &computepb.Router{
		Name: proto.String(enc), Network: proto.String(l.netRel()), Bgp: &computepb.RouterBgp{Asn: proto.Uint32(16550)},
		EncryptedInterconnectRouter: proto.Bool(true)}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return l.routers.Delete(c, &computepb.DeleteRouterRequest{Project: l.p, Region: l.region, Router: enc})
	})
	getAtt := func(n string) *computepb.InterconnectAttachment {
		t.Helper()
		a, err := atts.Get(ctx, &computepb.GetInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachment: n})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	var names []string
	var got []*computepb.InterconnectAttachment
	for i := 0; i < 2; i++ {
		n := fmt.Sprintf("%s-p%d", l.network, i)
		names = append(names, n)
		l.wait(atts.Insert(ctx, &computepb.InsertInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachmentResource: &computepb.InterconnectAttachment{
			Name: proto.String(n), Router: proto.String(l.regional("routers", enc)), Type: proto.String("PARTNER"),
			EdgeAvailabilityDomain: proto.String(fmt.Sprintf("AVAILABILITY_DOMAIN_%d", i+1)), Encryption: proto.String("IPSEC")}}))
		for _, x := range []string{n + "-prov", n} {
			later(func(c context.Context) (*computeapi.Operation, error) {
				return atts.Delete(c, &computepb.DeleteInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachment: x})
			})
		}
		pa := getAtt(n)
		if pa.GetState() != "PENDING_PARTNER" || pa.GetEncryption() != "IPSEC" || pa.GetMtu() != 1440 || pa.GetPairingKey() == "" {
			t.Fatalf("the encrypted Partner attachment %s: %v", n, pa)
		}
		// The Layer 3 provider completes it; the customer activates it.
		l.wait(atts.Insert(ctx, &computepb.InsertInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachmentResource: &computepb.InterconnectAttachment{
			Name: proto.String(n + "-prov"), Type: proto.String("PARTNER_PROVIDER"), PairingKey: proto.String(pa.GetPairingKey()),
			Bandwidth: proto.String("BPS_1G"), PartnerAsn: proto.Int64(65196),
			PartnerMetadata: &computepb.InterconnectAttachmentPartnerMetadata{PartnerName: proto.String("Compat provider"),
				InterconnectName: proto.String(fmt.Sprintf("compat-%d", i)), PortalUrl: proto.String("https://provider.invalid/")}}}))
		l.wait(atts.Patch(ctx, &computepb.PatchInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachment: n,
			InterconnectAttachmentResource: &computepb.InterconnectAttachment{AdminEnabled: proto.Bool(true)}}))
		if pa = getAtt(n); pa.GetState() != "ACTIVE" || pa.GetEncryption() != "IPSEC" {
			t.Fatalf("the Partner attachment %s, activated: %v", n, pa)
		}
		got = append(got, pa)
	}
	// The HA VPN tier: a gateway on them, its addresses external.
	gw := l.network + "-gw"
	l.wait(l.gws.Insert(ctx, &computepb.InsertVpnGatewayRequest{Project: l.p, Region: l.region, VpnGatewayResource: &computepb.VpnGateway{
		Name: proto.String(gw), Network: proto.String(l.netRel()), VpnInterfaces: []*computepb.VpnGatewayVpnGatewayInterface{
			{Id: proto.Uint32(0), InterconnectAttachment: proto.String(l.regional("interconnectAttachments", names[0]))},
			{Id: proto.Uint32(1), InterconnectAttachment: proto.String(l.regional("interconnectAttachments", names[1]))}}}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return l.gws.Delete(c, &computepb.DeleteVpnGatewayRequest{Project: l.p, Region: l.region, VpnGateway: gw})
	})
	g, err := l.gws.Get(ctx, &computepb.GetVpnGatewayRequest{Project: l.p, Region: l.region, VpnGateway: gw})
	if err != nil || len(g.GetVpnInterfaces()) != 2 || g.GetVpnInterfaces()[0].GetIpAddress() == "" ||
		strings.HasPrefix(g.GetVpnInterfaces()[0].GetIpAddress(), "192.168.") || strings.HasPrefix(g.GetVpnInterfaces()[0].GetIpAddress(), "10.") ||
		!strings.HasSuffix(g.GetVpnInterfaces()[1].GetInterconnectAttachment(), "/interconnectAttachments/"+names[1]) {
		t.Fatalf("the gateway over Partner Interconnect: %v %v", g, err)
	}
	gwIPs := []string{g.GetVpnInterfaces()[0].GetIpAddress(), g.GetVpnInterfaces()[1].GetIpAddress()}
	// A second peer gateway: the device's third address, for a second
	// tunnel on interface 0.
	peerB := l.network + "-b"
	l.wait(ext.Insert(ctx, &computepb.InsertExternalVpnGatewayRequest{Project: l.p, ExternalVpnGatewayResource: &computepb.ExternalVpnGateway{
		Name: proto.String(peerB), RedundancyType: proto.String("SINGLE_IP_INTERNALLY_REDUNDANT"),
		Interfaces: []*computepb.ExternalVpnGatewayInterface{{Id: proto.Uint32(0), IpAddress: proto.String(device[2])}}}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return ext.Delete(c, &computepb.DeleteExternalVpnGatewayRequest{Project: l.p, ExternalVpnGateway: peerB})
	})
	type tspec struct {
		iface, peerIface int32
		peer, device     string
	}
	specs := []tspec{{0, 0, l.network, device[0]}, {1, 1, l.network, device[1]}, {0, 0, peerB, device[2]}}
	var tuns []string
	for i, s := range specs {
		n := fmt.Sprintf("%s-%d", l.network, i)
		tuns = append(tuns, n)
		l.wait(l.tuns.Insert(ctx, &computepb.InsertVpnTunnelRequest{Project: l.p, Region: l.region, VpnTunnelResource: &computepb.VpnTunnel{
			Name: proto.String(n), IkeVersion: proto.Int32(2), VpnGateway: proto.String(l.regional("vpnGateways", gw)),
			VpnGatewayInterface: proto.Int32(s.iface), PeerExternalGateway: proto.String("projects/" + l.p + "/global/externalVpnGateways/" + s.peer),
			PeerExternalGatewayInterface: proto.Int32(s.peerIface), SharedSecret: proto.String(fmt.Sprintf("hvp-secret-%d", i)),
			Router: proto.String(l.regional("routers", l.network))}}))
		later(func(c context.Context) (*computeapi.Operation, error) {
			return l.tuns.Delete(c, &computepb.DeleteVpnTunnelRequest{Project: l.p, Region: l.region, VpnTunnel: n})
		})
	}
	inside := []string{"169.254.97", "169.254.98", "169.254.99"}
	l.bgp(tuns, inside, 65097)

	l.wait(l.fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: l.p, FirewallResource: &computepb.Firewall{
		Name: proto.String(l.network + "-allow"), Network: proto.String(l.netRel()), SourceRanges: []string{lan},
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"80", "22"}}}}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return l.fws.Delete(c, &computepb.DeleteFirewallRequest{Project: l.p, Firewall: l.network + "-allow"})
	})
	v := newVPCVMs(ctx, t, h, "us-central1-a")
	vm := "ct-hvpvm-" + l.sfx
	ips := v.make(map[string]*computepb.NetworkInterface{vm: {Network: proto.String(l.netRel()),
		Subnetwork: proto.String(l.regional("subnetworks", l.network))}})

	// The site: the provider's side of both attachments (its ASN), and
	// the three tunnels from the VPN device's addresses.
	var siteAtts []map[string]any
	for i, a := range got {
		cr, _, _ := strings.Cut(a.GetCloudRouterIpAddress(), "/")
		siteAtts = append(siteAtts, map[string]any{"name": fmt.Sprintf("p%d", i), "attachment": l.regional("interconnectAttachments", names[i]),
			"vlan": a.GetVlanTag8021Q(), "insideIp": a.GetCustomerRouterIpAddress(), "cloudRouterIp": cr, "bgpPeerAsn": 16550, "localAsn": 65196})
	}
	var siteTuns []map[string]any
	for i, s := range specs {
		siteTuns = append(siteTuns, map[string]any{"name": fmt.Sprintf("t%d", i), "interface": s.device, "peerIp": gwIPs[s.iface],
			"sharedSecret": fmt.Sprintf("hvp-secret-%d", i), "insideIp": inside[i] + ".2/30", "bgpPeerIp": inside[i] + ".1", "bgpPeerAsn": 64597, "mtu": 1354})
	}
	l.site = map[string]any{"name": "ct-hvp-" + l.sfx, "interfaces": device, "network": lan, "asn": 65097,
		"advertise": []string{lan, "192.168.253.0/29"}, "attachments": siteAtts, "tunnels": siteTuns,
		"hosts": []map[string]any{{"name": "web", "ip": "192.168.197.10", "command": onPremWeb}}}
	st := l.startSite()

	// The site learns the gateway's external addresses over the
	// attachments, and nothing else.
	want := []string{gwIPs[0] + "/32", gwIPs[1] + "/32"}
	sort.Strings(want)
	l.waitAttachments("both encrypted Partner attachments up", 6*time.Minute, func(s siteAttachments) bool {
		n := 0
		for _, a := range s.Attachments {
			if a.Status == "ESTABLISHED" && a.BGP == "ESTABLISHED" && strings.Join(a.Learned, " ") == strings.Join(want, " ") {
				n++
			}
		}
		return n == 2
	})
	for _, n := range tuns {
		if tu := l.waitTunnel(n, "ESTABLISHED", 5*time.Minute); tu.GetPeerIp() == "" {
			t.Fatalf("tunnel %s: %v", n, tu)
		}
	}
	for deadline := time.Now().Add(5 * time.Minute); ; time.Sleep(5 * time.Second) {
		rs, err := l.routers.GetRouterStatus(ctx, &computepb.GetRouterStatusRouterRequest{Project: l.p, Region: l.region, Router: l.network})
		if err != nil {
			t.Fatal(err)
		}
		up := 0
		for _, ps := range rs.GetResult().GetBgpPeerStatus() {
			if ps.GetStatus() == "UP" {
				up++
			}
		}
		if up == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the sessions over the three tunnels: %v; the site: %s", rs, l.siteJSON())
		}
	}
	v.eventually("the VM reaches the site's host", vm, "curl -s -m 5 http://192.168.197.10/", "ONPREM-web")
	l.hostEventually(st, "the site's host reaches the VM", "web", "curl -s -m 5 http://"+ips[vm]+"/", "VM-"+vm)
	// Each tunnel carries ESP both ways (BGP keepalives at least), the
	// two on interface 0 included.
	l.waitSite("ESP in each of the three tunnels", 2*time.Minute, func(st siteStatus) bool {
		n := 0
		for _, tu := range st.Tunnels {
			if tu.In > 3 && tu.Out > 3 {
				n++
			}
		}
		return n == 3
	})
}

// TestTerraformHAVPNOverInterconnect2451 (#2451), the Google provider as
// how-to/ha-vpn-interconnect-terraform writes it: google_compute_router
// with encrypted_interconnect_router, google_compute_address with purpose
// IPSEC_INTERCONNECT, google_compute_interconnect_attachment with
// encryption IPSEC and ipsec_internal_addresses, and
// google_compute_ha_vpn_gateway whose vpn_interfaces name an
// interconnect_attachment each; an on-premises site is cross-connected to
// the connection, so the provider's wait for the attachments to leave
// UNPROVISIONED ends. The gateway takes its addresses from the ranges, a
// second plan is empty and destroy removes everything.
func TestTerraformHAVPNOverInterconnect2451(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	gws, _ := computeapi.NewVpnGatewaysRESTClient(ctx, opts...)
	atts, _ := computeapi.NewInterconnectAttachmentsRESTClient(ctx, opts...)
	m := newTFModule(t)
	name := fmt.Sprintf("tfhvi-%d", time.Now().UnixNano()%1e6)
	l := &onPremLab{t: t, ctx: ctx, control: h.Endpoint(EnvControl),
		site: map[string]any{"name": name, "network": "192.168.93.0/24", "asn": 65093, "interfaces": []string{"198.51.100.93"},
			"crossConnects": []string{"projects/" + m.project + "/global/interconnects/" + name}}}
	l.startSite()
	m.write(fmt.Sprintf(`
resource "google_compute_network" "n" {
  project                 = %[1]q
  name                    = %[2]q
  auto_create_subnetworks = false
}
resource "google_compute_subnetwork" "s" {
  project       = %[1]q
  region        = "us-central1"
  name          = %[2]q
  network       = google_compute_network.n.id
  ip_cidr_range = "10.93.1.0/24"
}
resource "google_compute_router" "enc" {
  project                       = %[1]q
  region                        = "us-central1"
  name                          = "%[2]s-enc"
  network                       = google_compute_network.n.name
  encrypted_interconnect_router = true
  bgp {
    asn = 64593
  }
}
resource "google_compute_address" "r" {
  count         = 2
  project       = %[1]q
  region        = "us-central1"
  name          = "%[2]s-r${count.index}"
  address_type  = "INTERNAL"
  purpose       = "IPSEC_INTERCONNECT"
  address       = count.index == 0 ? "192.168.243.0" : "192.168.243.8"
  prefix_length = 29
  network       = google_compute_network.n.self_link
}
resource "google_compute_interconnect" "ic" {
  project              = %[1]q
  name                 = %[2]q
  customer_name        = "Compat Co"
  interconnect_type    = "DEDICATED"
  link_type            = "LINK_TYPE_ETHERNET_10G_LR"
  location             = "https://www.googleapis.com/compute/v1/projects/%[1]s/global/interconnectLocations/ord-zone1-7"
  requested_link_count = 1
}
resource "google_compute_interconnect_attachment" "a" {
  count                    = 2
  project                  = %[1]q
  region                   = "us-central1"
  name                     = "%[2]s-a${count.index}"
  type                     = "DEDICATED"
  interconnect             = google_compute_interconnect.ic.id
  router                   = google_compute_router.enc.id
  vlan_tag8021q            = 310 + count.index
  encryption               = "IPSEC"
  ipsec_internal_addresses = [google_compute_address.r[count.index].self_link]
}
resource "google_compute_ha_vpn_gateway" "g" {
  project = %[1]q
  region  = "us-central1"
  name    = %[2]q
  network = google_compute_network.n.id
  vpn_interfaces {
    id                      = 0
    interconnect_attachment = google_compute_interconnect_attachment.a[0].self_link
  }
  vpn_interfaces {
    id                      = 1
    interconnect_attachment = google_compute_interconnect_attachment.a[1].self_link
  }
}
`, m.project, name))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	a, err := atts.Get(ctx, &computepb.GetInterconnectAttachmentRequest{Project: m.project, Region: "us-central1", InterconnectAttachment: name + "-a1"})
	if err != nil || a.GetEncryption() != "IPSEC" || len(a.GetIpsecInternalAddresses()) != 1 || !strings.HasSuffix(a.GetIpsecInternalAddresses()[0], "/addresses/"+name+"-r1") {
		t.Fatalf("the attachment Terraform made: %v %v", a, err)
	}
	g, err := gws.Get(ctx, &computepb.GetVpnGatewayRequest{Project: m.project, Region: "us-central1", VpnGateway: name})
	if err != nil || len(g.GetVpnInterfaces()) != 2 || g.GetVpnInterfaces()[0].GetIpAddress() != "192.168.243.0" || g.GetVpnInterfaces()[1].GetIpAddress() != "192.168.243.8" ||
		!strings.HasSuffix(g.GetVpnInterfaces()[0].GetInterconnectAttachment(), "/interconnectAttachments/"+name+"-a0") {
		t.Fatalf("the gateway Terraform made: %v %v", g, err)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := gws.Get(ctx, &computepb.GetVpnGatewayRequest{Project: m.project, Region: "us-central1", VpnGateway: name}); err == nil {
		t.Fatal("the gateway outlived destroy")
	}
}
