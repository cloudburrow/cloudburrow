//go:build compat

package compat

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

// covers: compute.addresses.insert, compute.routers.insert, compute.interconnectAttachments.insert, compute.interconnectAttachments.get, compute.vpnGateways.insert, compute.vpnGateways.get, compute.vpnTunnels.insert, compute.routers.update, compute.routers.getRouterStatus
//
// TestHAVPNOverInterconnectThroughTheGoClient2419 (#2419), the official
// compute/apiv1 REST clients, as network-connectivity/docs/interconnect's
// how-to/ha-vpn-interconnect-deploy-process and configure-ha-vpn-
// interconnect set up HA VPN over Cloud Interconnect: a Cloud Router made
// with encryptedInterconnectRouter, two IPSEC_INTERCONNECT ranges, two
// Dedicated attachments with encryption IPSEC on it (one on a plain router,
// and a tunnel on the encrypted one, refused), an HA VPN gateway bound to
// them taking its addresses from the ranges, and two tunnels to an
// on-premises site's VPN device addresses on a second Cloud Router. The
// site ends both attachments (their BGP exchanging the gateway's ranges
// and the VPN device's) and both tunnels, which run over them: the tunnels
// are ESTABLISHED, BGP over them comes up, and a VM and a host of the site
// reach each other in ESP inside the attachments' links.
func TestHAVPNOverInterconnectThroughTheGoClient2419(t *testing.T) {
	h := New(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	device := []string{"192.168.251.1", "192.168.251.2"} // the site's VPN device
	l := newOnPremLab(ctx, t, h, "ct-hvi", "10.95.1.0/24", 64595, device)
	opts := computeOpts(t, h)
	const lan = "192.168.95.0/24"
	addrs, _ := computeapi.NewAddressesRESTClient(ctx, opts...)
	ics, _ := computeapi.NewInterconnectsRESTClient(ctx, opts...)
	atts, _ := computeapi.NewInterconnectAttachmentsRESTClient(ctx, opts...)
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
	// The Cloud Interconnect tier: its encrypted router and ranges.
	enc := l.network + "-enc"
	l.wait(l.routers.Insert(ctx, &computepb.InsertRouterRequest{Project: l.p, Region: l.region, RouterResource: &computepb.Router{
		Name: proto.String(enc), Network: proto.String(l.netRel()), Bgp: &computepb.RouterBgp{Asn: proto.Uint32(64596)},
		EncryptedInterconnectRouter: proto.Bool(true)}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return l.routers.Delete(c, &computepb.DeleteRouterRequest{Project: l.p, Region: l.region, Router: enc})
	})
	ranges := []string{"192.168.240.0", "192.168.240.8"}
	for i, a := range ranges {
		n := fmt.Sprintf("%s-r%d", l.network, i)
		l.wait(addrs.Insert(ctx, &computepb.InsertAddressRequest{Project: l.p, Region: l.region, AddressResource: &computepb.Address{
			Name: proto.String(n), AddressType: proto.String("INTERNAL"), Purpose: proto.String("IPSEC_INTERCONNECT"),
			Address: proto.String(a), PrefixLength: proto.Int32(29), Network: proto.String(l.netRel())}}))
		later(func(c context.Context) (*computeapi.Operation, error) {
			return addrs.Delete(c, &computepb.DeleteAddressRequest{Project: l.p, Region: l.region, Address: n})
		})
	}
	if _, err := addrs.Insert(ctx, &computepb.InsertAddressRequest{Project: l.p, Region: l.region, AddressResource: &computepb.Address{
		Name: proto.String(l.network + "-r9"), AddressType: proto.String("INTERNAL"), Purpose: proto.String("IPSEC_INTERCONNECT"),
		Address: proto.String("192.168.241.0"), PrefixLength: proto.Int32(30), Network: proto.String(l.netRel())}}); err == nil ||
		!strings.Contains(err.Error(), "400") {
		t.Fatalf("a /30 range: %v", err)
	}
	ic := l.network
	icRel := "projects/" + l.p + "/global/interconnects/" + ic
	l.wait(ics.Insert(ctx, &computepb.InsertInterconnectRequest{Project: l.p, InterconnectResource: &computepb.Interconnect{
		Name: proto.String(ic), Location: proto.String("projects/" + l.p + "/global/interconnectLocations/ord-zone1-7"),
		LinkType: proto.String("LINK_TYPE_ETHERNET_10G_LR"), InterconnectType: proto.String("DEDICATED"), RequestedLinkCount: proto.Int32(1),
		CustomerName: proto.String("Compat Co")}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return ics.Delete(c, &computepb.DeleteInterconnectRequest{Project: l.p, Interconnect: ic})
	})
	attachment := func(name, router string, vlan int32, rng string) (*computeapi.Operation, error) {
		a := &computepb.InterconnectAttachment{Name: proto.String(name), Interconnect: proto.String(icRel), Router: proto.String(l.regional("routers", router)),
			Type: proto.String("DEDICATED"), VlanTag8021Q: proto.Int32(vlan), Encryption: proto.String("IPSEC")}
		if rng != "" {
			a.IpsecInternalAddresses = []string{l.regional("addresses", rng)}
		}
		return atts.Insert(ctx, &computepb.InsertInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachmentResource: a})
	}
	if _, err := attachment(l.network+"-bad", l.network, 300, ""); err == nil || !strings.Contains(err.Error(), "encryptedInterconnectRouter") {
		t.Fatalf("an encrypted attachment on a plain router: %v", err)
	}
	var names []string
	var got []*computepb.InterconnectAttachment
	for i := 0; i < 2; i++ {
		n := fmt.Sprintf("%s-a%d", l.network, i)
		names = append(names, n)
		l.wait(attachment(n, enc, int32(301+i), fmt.Sprintf("%s-r%d", l.network, i)))
		later(func(c context.Context) (*computeapi.Operation, error) {
			return atts.Delete(c, &computepb.DeleteInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachment: n})
		})
		a, err := atts.Get(ctx, &computepb.GetInterconnectAttachmentRequest{Project: l.p, Region: l.region, InterconnectAttachment: n})
		if err != nil || a.GetEncryption() != "IPSEC" || len(a.GetIpsecInternalAddresses()) != 1 || a.GetMtu() != 1440 {
			t.Fatalf("attachment %s: %v %v", n, a, err)
		}
		got = append(got, a)
	}
	// The HA VPN tier: a gateway on the attachments, its own router.
	gw := l.network + "-gw"
	l.wait(l.gws.Insert(ctx, &computepb.InsertVpnGatewayRequest{Project: l.p, Region: l.region, VpnGatewayResource: &computepb.VpnGateway{
		Name: proto.String(gw), Network: proto.String(l.netRel()), VpnInterfaces: []*computepb.VpnGatewayVpnGatewayInterface{
			{Id: proto.Uint32(0), InterconnectAttachment: proto.String(l.regional("interconnectAttachments", names[0]))},
			{Id: proto.Uint32(1), InterconnectAttachment: proto.String(l.regional("interconnectAttachments", names[1]))}}}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return l.gws.Delete(c, &computepb.DeleteVpnGatewayRequest{Project: l.p, Region: l.region, VpnGateway: gw})
	})
	g, err := l.gws.Get(ctx, &computepb.GetVpnGatewayRequest{Project: l.p, Region: l.region, VpnGateway: gw})
	if err != nil || len(g.GetVpnInterfaces()) != 2 || g.GetVpnInterfaces()[0].GetIpAddress() != ranges[0] || g.GetVpnInterfaces()[1].GetIpAddress() != ranges[1] ||
		!strings.HasSuffix(g.GetVpnInterfaces()[1].GetInterconnectAttachment(), "/interconnectAttachments/"+names[1]) || g.GetGatewayIpVersion() != "IPV4" {
		t.Fatalf("the gateway over Interconnect: %v %v", g, err)
	}
	gwIPs := []string{g.GetVpnInterfaces()[0].GetIpAddress(), g.GetVpnInterfaces()[1].GetIpAddress()}
	tunnel := func(name string, iface int32, router string) (*computeapi.Operation, error) {
		return l.tuns.Insert(ctx, &computepb.InsertVpnTunnelRequest{Project: l.p, Region: l.region, VpnTunnelResource: &computepb.VpnTunnel{
			Name: proto.String(name), IkeVersion: proto.Int32(2), VpnGateway: proto.String(l.regional("vpnGateways", gw)),
			VpnGatewayInterface: proto.Int32(iface), PeerExternalGateway: proto.String("projects/" + l.p + "/global/externalVpnGateways/" + l.network),
			PeerExternalGatewayInterface: proto.Int32(iface), SharedSecret: proto.String(fmt.Sprintf("hvi-secret-%d", iface)),
			Router: proto.String(l.regional("routers", router))}})
	}
	if _, err := tunnel(l.network+"-bad", 0, enc); err == nil || !strings.Contains(err.Error(), "encrypted") {
		t.Fatalf("a tunnel on the encrypted router: %v", err)
	}
	var tuns []string
	for i := int32(0); i < 2; i++ {
		n := fmt.Sprintf("%s-%d", l.network, i)
		tuns = append(tuns, n)
		l.wait(tunnel(n, i, l.network))
		later(func(c context.Context) (*computeapi.Operation, error) {
			return l.tuns.Delete(c, &computepb.DeleteVpnTunnelRequest{Project: l.p, Region: l.region, VpnTunnel: n})
		})
	}
	// The encrypted router's sessions over the attachments.
	r, err := l.routers.Get(ctx, &computepb.GetRouterRequest{Project: l.p, Region: l.region, Router: enc})
	if err != nil || !r.GetEncryptedInterconnectRouter() {
		t.Fatalf("the encrypted router: %v %v", r, err)
	}
	for i, a := range got {
		cu, _, _ := strings.Cut(a.GetCustomerRouterIpAddress(), "/")
		r.Interfaces = append(r.Interfaces, &computepb.RouterInterface{Name: proto.String(fmt.Sprintf("if-a%d", i)),
			LinkedInterconnectAttachment: proto.String(l.regional("interconnectAttachments", names[i]))})
		r.BgpPeers = append(r.BgpPeers, &computepb.RouterBgpPeer{Name: proto.String(fmt.Sprintf("peer-a%d", i)), InterfaceName: proto.String(fmt.Sprintf("if-a%d", i)),
			PeerIpAddress: proto.String(cu), PeerAsn: proto.Uint32(65095)})
	}
	l.wait(l.routers.Update(ctx, &computepb.UpdateRouterRequest{Project: l.p, Region: l.region, Router: enc, RouterResource: r}))
	cleanups = append(cleanups, func(c context.Context) {
		r, err := l.routers.Get(c, &computepb.GetRouterRequest{Project: l.p, Region: l.region, Router: enc})
		if err != nil {
			return
		}
		r.Interfaces, r.BgpPeers = nil, nil
		if op, err := l.routers.Update(c, &computepb.UpdateRouterRequest{Project: l.p, Region: l.region, Router: enc, RouterResource: r}); err == nil {
			_ = op.Wait(c)
		}
	})
	l.bgp(tuns, []string{"169.254.95", "169.254.96"}, 65095)

	// The site's network may reach the VM on 80.
	l.wait(l.fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: l.p, FirewallResource: &computepb.Firewall{
		Name: proto.String(l.network + "-allow"), Network: proto.String(l.netRel()), SourceRanges: []string{lan},
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"80", "22"}}}}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return l.fws.Delete(c, &computepb.DeleteFirewallRequest{Project: l.p, Firewall: l.network + "-allow"})
	})
	v := newVPCVMs(ctx, t, h, "us-central1-a")
	vm := "ct-hvivm-" + l.sfx
	ips := v.make(map[string]*computepb.NetworkInterface{vm: {Network: proto.String(l.netRel()),
		Subnetwork: proto.String(l.regional("subnetworks", l.network))}})

	// The site: cross-connected, both attachments, both tunnels to its VPN
	// device's addresses; it advertises its LAN and the device's range.
	var siteAtts []map[string]any
	for i, a := range got {
		cr, _, _ := strings.Cut(a.GetCloudRouterIpAddress(), "/")
		siteAtts = append(siteAtts, map[string]any{"name": fmt.Sprintf("a%d", i), "attachment": l.regional("interconnectAttachments", names[i]),
			"vlan": a.GetVlanTag8021Q(), "insideIp": a.GetCustomerRouterIpAddress(), "cloudRouterIp": cr, "bgpPeerAsn": 64596})
	}
	var siteTuns []map[string]any
	for i, in := range []string{"169.254.95", "169.254.96"} {
		siteTuns = append(siteTuns, map[string]any{"name": fmt.Sprintf("t%d", i), "interface": device[i], "peerIp": gwIPs[i],
			"sharedSecret": fmt.Sprintf("hvi-secret-%d", i), "insideIp": in + ".2/30", "bgpPeerIp": in + ".1", "bgpPeerAsn": 64595, "mtu": 1354})
	}
	l.site = map[string]any{"name": "ct-hvi-" + l.sfx, "interfaces": device, "network": lan, "asn": 65095,
		"advertise": []string{lan, "192.168.251.0/29"}, "crossConnects": []string{icRel}, "attachments": siteAtts, "tunnels": siteTuns,
		"hosts": []map[string]any{{"name": "web", "ip": "192.168.95.10", "command": onPremWeb}}}
	st := l.startSite()

	// The attachments' links and sessions: the site learns the gateway's
	// ranges over them, and nothing else.
	want := ranges[0] + "/29 " + ranges[1] + "/29"
	l.waitAttachments("both encrypted attachments up", 6*time.Minute, func(s siteAttachments) bool {
		n := 0
		for _, a := range s.Attachments {
			if a.Status == "ESTABLISHED" && a.BGP == "ESTABLISHED" && strings.Join(a.Learned, " ") == want {
				n++
			}
		}
		return n == 2
	})
	// The tunnels over them.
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
		learned := false
		for _, b := range rs.GetResult().GetBestRoutes() {
			learned = learned || (b.GetDestRange() == lan && b.GetNextHopVpnTunnel() != "")
		}
		if up == 2 && learned {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the sessions over the tunnels: %v; the site: %s", rs, l.siteJSON())
		}
	}
	// Traffic both ways: in the tunnels, inside the attachments.
	v.eventually("the VM reaches the site's host", vm, "curl -s -m 5 http://192.168.95.10/", "ONPREM-web")
	l.hostEventually(st, "the site's host reaches the VM", "web", "curl -s -m 5 http://"+ips[vm]+"/", "VM-"+vm)
	l.waitSite("ESP in the tunnels", time.Minute, func(st siteStatus) bool {
		var in, out uint64
		for _, tu := range st.Tunnels {
			in += tu.In
			out += tu.Out
		}
		return in > 10 && out > 10
	})
	l.waitAttachments("the tunnels' ESP inside the attachments' links", time.Minute, func(s siteAttachments) bool {
		var in, out uint64
		for _, a := range s.Attachments {
			in += a.In
			out += a.Out
		}
		return in > 10 && out > 10
	})
}

// covers: compute.routers.insert, compute.addresses.insert, compute.interconnectAttachments.insert, compute.vpnGateways.insert, compute.vpnGateways.get
//
// TestGcloudHAVPNOverInterconnect2419 (#2419), gcloud's commands as
// how-to/configure-ha-vpn-interconnect runs them: routers create
// --encrypted-interconnect-router, addresses create
// --purpose=IPSEC_INTERCONNECT, interconnects attachments dedicated create
// --encryption=IPSEC --ipsec-internal-addresses, vpn-gateways create
// --interconnect-attachments; the gateway's interfaces are bound to the
// attachments with addresses from the ranges, and an attachment with
// encryption on a plain router is refused.
func TestGcloudHAVPNOverInterconnect2419(t *testing.T) {
	h := New(t)
	computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	gdir := t.TempDir()
	cfg := gcloudSetup(t, cli, gdir)
	run := func(args ...string) (string, error) {
		cmd := exec.Command(gcloud, append(args, "--quiet")...)
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+cfg)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	gc := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	p := h.Project()
	pr, rg := "--project="+p, "--region=us-central1"
	n := fmt.Sprintf("ghvi-%d", time.Now().UnixNano()%1e6)
	t.Cleanup(func() {
		_, _ = run("compute", "vpn-gateways", "delete", n, rg, pr)
		_, _ = run("compute", "interconnects", "attachments", "delete", n+"-a0", n+"-a1", rg, pr)
		_, _ = run("compute", "addresses", "delete", n+"-r0", n+"-r1", rg, pr)
		_, _ = run("compute", "interconnects", "delete", n, pr)
		_, _ = run("compute", "routers", "delete", n, n+"-enc", rg, pr)
		_, _ = run("compute", "networks", "subnets", "delete", n, rg, pr)
		_, _ = run("compute", "networks", "delete", n, pr)
	})
	gc("compute", "networks", "create", n, "--subnet-mode=custom", pr)
	gc("compute", "networks", "subnets", "create", n, "--network="+n, "--range=10.97.1.0/24", rg, pr)
	gc("compute", "routers", "create", n, "--network="+n, "--asn=64597", rg, pr)
	gc("compute", "routers", "create", n+"-enc", "--network="+n, "--asn=64598", "--encrypted-interconnect-router", rg, pr)
	if got := gc("compute", "routers", "describe", n+"-enc", "--format=value(encryptedInterconnectRouter)", rg, pr); !strings.Contains(got, "True") {
		t.Fatalf("routers describe: %q", got)
	}
	for i, a := range []string{"192.168.242.0", "192.168.242.8"} {
		gc("compute", "addresses", "create", fmt.Sprintf("%s-r%d", n, i), "--addresses="+a, "--prefix-length=29", "--network="+n,
			"--purpose=IPSEC_INTERCONNECT", rg, pr)
	}
	gc("compute", "interconnects", "create", n, "--customer-name=Compat Co", "--interconnect-type=DEDICATED",
		"--link-type=LINK_TYPE_ETHERNET_10G_LR", "--requested-link-count=1", "--location=ord-zone1-7", pr)
	if out, err := run("compute", "interconnects", "attachments", "dedicated", "create", n+"-bad", "--interconnect="+n, "--router="+n,
		"--encryption=IPSEC", rg, pr); err == nil || !strings.Contains(out, "encryptedInterconnectRouter") {
		t.Fatalf("an encrypted attachment on a plain router: %v\n%s", err, out)
	}
	for i := 0; i < 2; i++ {
		gc("compute", "interconnects", "attachments", "dedicated", "create", fmt.Sprintf("%s-a%d", n, i), "--interconnect="+n, "--router="+n+"-enc",
			"--encryption=IPSEC", fmt.Sprintf("--ipsec-internal-addresses=%s-r%d", n, i), rg, pr)
	}
	if got := gc("compute", "interconnects", "attachments", "describe", n+"-a0", "--format=value(encryption,ipsecInternalAddresses)", rg, pr); !strings.Contains(got, "IPSEC") ||
		!strings.Contains(got, "/addresses/"+n+"-r0") {
		t.Fatalf("attachments describe: %q", got)
	}
	gc("compute", "vpn-gateways", "create", n, "--network="+n, "--interconnect-attachments="+n+"-a0,"+n+"-a1", rg, pr)
	got := gc("compute", "vpn-gateways", "describe", n, "--format=value(vpnInterfaces[0].ipAddress,vpnInterfaces[1].ipAddress,vpnInterfaces[1].interconnectAttachment)", rg, pr)
	if !strings.Contains(got, "192.168.242.0") || !strings.Contains(got, "192.168.242.8") || !strings.Contains(got, "/interconnectAttachments/"+n+"-a1") {
		t.Fatalf("vpn-gateways describe: %q", got)
	}
}
