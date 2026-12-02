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
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"
)

// vpnWait waits for a Compute Engine operation, failing t.
func vpnWait(ctx context.Context, t *testing.T) func(*computeapi.Operation, error) {
	return func(op *computeapi.Operation, err error) {
		t.Helper()
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// covers: compute.vpnGateways.insert, compute.vpnGateways.get, compute.vpnGateways.getStatus, compute.vpnGateways.delete, compute.vpnTunnels.insert, compute.vpnTunnels.get, compute.vpnTunnels.list, compute.vpnTunnels.delete, compute.routers.patch, compute.routers.getRouterStatus
//
// TestHAVPNCarriesVMTrafficThroughTheGoClient2383 (#2383), the official
// compute/apiv1 REST clients, as network-connectivity/docs/vpn/how-to/
// creating-ha-vpn2 sets up HA VPN between two VPC networks: two networks
// with a subnet, a Cloud Router (ASNs 64514 and 64515) and a VM each; an
// HA VPN gateway on each; four tunnels (each side's interfaces 0 and 1 to
// the other's), IKEv2 with a shared secret; on each router an interface
// per tunnel with a 169.254.0.0/30 range and a BGP peer at the range's
// other address. The tunnels become ESTABLISHED ("Tunnel is up and
// running."), getStatus says CONNECTION_REDUNDANCY_MET, each router's BGP
// sessions come UP with the other network's subnet learned over the
// tunnel. The VM on the first network reaches the second's on TCP 80 and
// 22 through the tunnel (the second network's ingress rule allows only
// the first's subnet, so the source address is kept); once a higher-priority rule on
// the second network denies TCP 80 from it, HTTP fails while TCP 22 still
// passes. A tunnel with the wrong shared secret is AUTHORIZATION_ERROR.
func TestHAVPNCarriesVMTrafficThroughTheGoClient2383(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	sfx := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	fws, _ := computeapi.NewFirewallsRESTClient(ctx, opts...)
	routers, _ := computeapi.NewRoutersRESTClient(ctx, opts...)
	gws, _ := computeapi.NewVpnGatewaysRESTClient(ctx, opts...)
	tuns, _ := computeapi.NewVpnTunnelsRESTClient(ctx, opts...)
	wait := vpnWait(ctx, t)
	type side struct{ name, cidr, peer string }
	sides := []side{{"ct-vpna-" + sfx, "10.83.1.0/24", "ct-vpnb-" + sfx}, {"ct-vpnb-" + sfx, "10.83.2.0/24", "ct-vpna-" + sfx}}
	asn := map[string]uint32{sides[0].name: 64514, sides[1].name: 64515}
	var cleanups []func(context.Context)
	t.Cleanup(func() {
		c := context.Background()
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i](c)
		}
	})
	network := func(n string) string { return "projects/" + p + "/global/networks/" + n }
	subnet := func(n string) string { return "projects/" + p + "/regions/" + region + "/subnetworks/" + n }
	for _, s := range sides {
		wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
			Name: proto.String(s.name), AutoCreateSubnetworks: proto.Bool(false)}}))
		cleanups = append(cleanups, func(c context.Context) {
			if op, err := nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: s.name}); err == nil {
				_ = op.Wait(c)
			}
		})
		wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
			Name: proto.String(s.name), Network: proto.String(network(s.name)), IpCidrRange: proto.String(s.cidr)}}))
		cleanups = append(cleanups, func(c context.Context) {
			if op, err := subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: s.name}); err == nil {
				_ = op.Wait(c)
			}
		})
		wait(routers.Insert(ctx, &computepb.InsertRouterRequest{Project: p, Region: region, RouterResource: &computepb.Router{
			Name: proto.String(s.name), Network: proto.String(network(s.name)), Bgp: &computepb.RouterBgp{Asn: proto.Uint32(asn[s.name])}}}))
		cleanups = append(cleanups, func(c context.Context) {
			if op, err := routers.Delete(c, &computepb.DeleteRouterRequest{Project: p, Region: region, Router: s.name}); err == nil {
				_ = op.Wait(c)
			}
		})
		wait(gws.Insert(ctx, &computepb.InsertVpnGatewayRequest{Project: p, Region: region, VpnGatewayResource: &computepb.VpnGateway{
			Name: proto.String(s.name), Network: proto.String(network(s.name))}}))
		cleanups = append(cleanups, func(c context.Context) {
			if op, err := gws.Delete(c, &computepb.DeleteVpnGatewayRequest{Project: p, Region: region, VpnGateway: s.name}); err == nil {
				_ = op.Wait(c)
			}
		})
	}
	// The second network lets the first's subnet in: TCP 80 and 22 (the
	// image has no ping).
	wait(fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: &computepb.Firewall{
		Name: proto.String(sides[1].name + "-allow"), Network: proto.String(network(sides[1].name)), SourceRanges: []string{sides[0].cidr},
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"80", "22"}}}}}))
	cleanups = append(cleanups, func(c context.Context) {
		for _, n := range []string{sides[1].name + "-allow", sides[1].name + "-deny"} {
			if op, err := fws.Delete(c, &computepb.DeleteFirewallRequest{Project: p, Firewall: n}); err == nil {
				_ = op.Wait(c)
			}
		}
	})
	g, err := gws.Get(ctx, &computepb.GetVpnGatewayRequest{Project: p, Region: region, VpnGateway: sides[0].name})
	if err != nil || len(g.GetVpnInterfaces()) != 2 || g.GetVpnInterfaces()[0].GetIpAddress() == "" || g.GetStackType() != "IPV4_ONLY" {
		t.Fatalf("the HA VPN gateway: %v, %v", g, err)
	}
	// The VMs boot while the tunnels come up.
	v := newVPCVMs(ctx, t, h, zone)
	vmA, vmB := "vpna-"+sfx, "vpnb-"+sfx
	ips := v.make(map[string]*computepb.NetworkInterface{
		vmA: {Network: proto.String(network(sides[0].name)), Subnetwork: proto.String(subnet(sides[0].name))},
		vmB: {Network: proto.String(network(sides[1].name)), Subnetwork: proto.String(subnet(sides[1].name))}})
	// A tunnel whose secret its peer does not share.
	tunnel := func(s side, iface int32, secret string) *computepb.VpnTunnel {
		return &computepb.VpnTunnel{Name: proto.String(fmt.Sprintf("%s-%d", s.name, iface)), IkeVersion: proto.Int32(2),
			VpnGateway:          proto.String("projects/" + p + "/regions/" + region + "/vpnGateways/" + s.name),
			VpnGatewayInterface: proto.Int32(iface), PeerGcpGateway: proto.String("projects/" + p + "/regions/" + region + "/vpnGateways/" + s.peer),
			SharedSecret: proto.String(secret), Router: proto.String("projects/" + p + "/regions/" + region + "/routers/" + s.name)}
	}
	for _, s := range sides {
		for _, i := range []int32{0, 1} {
			secret := fmt.Sprintf("test-secret-%d", i)
			if s == sides[1] && i == 0 {
				secret = "not-the-secret"
			}
			wait(tuns.Insert(ctx, &computepb.InsertVpnTunnelRequest{Project: p, Region: region, VpnTunnelResource: tunnel(s, i, secret)}))
			name := fmt.Sprintf("%s-%d", s.name, i)
			cleanups = append(cleanups, func(c context.Context) {
				if op, err := tuns.Delete(c, &computepb.DeleteVpnTunnelRequest{Project: p, Region: region, VpnTunnel: name}); err == nil {
					_ = op.Wait(c)
				}
			})
		}
	}
	getTunnel := func(name string) *computepb.VpnTunnel {
		t.Helper()
		tu, err := tuns.Get(ctx, &computepb.GetVpnTunnelRequest{Project: p, Region: region, VpnTunnel: name})
		if err != nil {
			t.Fatal(err)
		}
		return tu
	}
	if tu := getTunnel(sides[0].name + "-0"); tu.GetStatus() != "AUTHORIZATION_ERROR" || tu.GetSharedSecret() != "" || tu.GetSharedSecretHash() == "" {
		t.Fatalf("a tunnel whose peer has another secret: %v", tu)
	}
	wait(tuns.Delete(ctx, &computepb.DeleteVpnTunnelRequest{Project: p, Region: region, VpnTunnel: sides[1].name + "-0"}))
	wait(tuns.Insert(ctx, &computepb.InsertVpnTunnelRequest{Project: p, Region: region, VpnTunnelResource: tunnel(sides[1], 0, "test-secret-0")}))

	// BGP over each tunnel: 169.254.0.0/30 and 169.254.1.0/30.
	for si, s := range sides {
		var ifs []*computepb.RouterInterface
		var peers []*computepb.RouterBgpPeer
		for i := 0; i < 2; i++ {
			ifs = append(ifs, &computepb.RouterInterface{Name: proto.String(fmt.Sprintf("if-%d", i)),
				LinkedVpnTunnel: proto.String(fmt.Sprintf("projects/%s/regions/%s/vpnTunnels/%s-%d", p, region, s.name, i)),
				IpRange:         proto.String(fmt.Sprintf("169.254.%d.%d/30", i, si+1))})
			peers = append(peers, &computepb.RouterBgpPeer{Name: proto.String(fmt.Sprintf("peer-%d", i)), InterfaceName: proto.String(fmt.Sprintf("if-%d", i)),
				PeerIpAddress: proto.String(fmt.Sprintf("169.254.%d.%d", i, 2-si)), PeerAsn: proto.Uint32(asn[s.peer])})
		}
		wait(routers.Patch(ctx, &computepb.PatchRouterRequest{Project: p, Region: region, Router: s.name,
			RouterResource: &computepb.Router{Interfaces: ifs, BgpPeers: peers}}))
	}
	deadline := time.Now().Add(8 * time.Minute)
	for {
		up := 0
		var states []string
		it := tuns.List(ctx, &computepb.ListVpnTunnelsRequest{Project: p, Region: region})
		for {
			tu, err := it.Next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(tu.GetName(), "ct-vpn") || !strings.Contains(tu.GetName(), sfx) {
				continue
			}
			states = append(states, tu.GetName()+"="+tu.GetStatus())
			if tu.GetStatus() == "ESTABLISHED" && tu.GetDetailedStatus() == "Tunnel is up and running." {
				up++
			}
		}
		if up == 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the tunnels did not come up: %v", states)
		}
		time.Sleep(5 * time.Second)
	}
	st, err := gws.GetStatus(ctx, &computepb.GetStatusVpnGatewayRequest{Project: p, Region: region, VpnGateway: sides[0].name})
	if err != nil {
		t.Fatal(err)
	}
	if vc := st.GetResult().GetVpnConnections(); len(vc) != 1 || vc[0].GetState().GetState() != "CONNECTION_REDUNDANCY_MET" || len(vc[0].GetTunnels()) != 2 ||
		!strings.HasSuffix(vc[0].GetPeerGcpGateway(), "/vpnGateways/"+sides[1].name) {
		t.Fatalf("getStatus: %v", st)
	}
	// The sessions come up, each router learning the other's subnet.
	for _, s := range sides {
		other := sides[0].cidr
		if s == sides[0] {
			other = sides[1].cidr
		}
		deadline := time.Now().Add(6 * time.Minute)
		for {
			rs, err := routers.GetRouterStatus(ctx, &computepb.GetRouterStatusRouterRequest{Project: p, Region: region, Router: s.name})
			if err != nil {
				t.Fatal(err)
			}
			upPeers := 0
			for _, ps := range rs.GetResult().GetBgpPeerStatus() {
				if ps.GetStatus() == "UP" && ps.GetNumLearnedRoutes() == 1 && strings.Contains(ps.GetLinkedVpnTunnel(), "/vpnTunnels/"+s.name) {
					upPeers++
				}
			}
			learned := false
			for _, b := range rs.GetResult().GetBestRoutes() {
				learned = learned || (b.GetDestRange() == other && b.GetNextHopVpnTunnel() != "")
			}
			if upPeers == 2 && learned {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s's BGP sessions over the tunnels: %v", s.name, rs)
			}
			time.Sleep(5 * time.Second)
		}
	}
	// VM traffic through the tunnel. The second network's rules match the
	// first's subnet as the source: the address is kept across the tunnel.
	sshOpen := "timeout 5 bash -c '</dev/tcp/" + ips[vmB] + "/22' && echo OPEN"
	v.eventually("TCP 22 through the tunnel", vmA, sshOpen, "OPEN")
	v.eventually("HTTP through the tunnel", vmA, "curl -s -m 5 http://"+ips[vmB]+"/", "VM-"+vmB)
	// The second network's firewall denies it now.
	wait(fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: &computepb.Firewall{
		Name: proto.String(sides[1].name + "-deny"), Network: proto.String(network(sides[1].name)), SourceRanges: []string{sides[0].cidr},
		Priority: proto.Int32(100), Denied: []*computepb.Denied{{IPProtocol: proto.String("tcp"), Ports: []string{"80"}}}}}))
	v.eventually("HTTP denied by the peer network's firewall", vmA, "curl -s -m 5 http://"+ips[vmB]+"/ || echo DENIED", "DENIED")
	v.eventually("TCP 22 still allowed", vmA, sshOpen, "OPEN")
	// The gateway is in use while its tunnels are.
	if _, err := gws.Delete(ctx, &computepb.DeleteVpnGatewayRequest{Project: p, Region: region, VpnGateway: sides[0].name}); err == nil || !strings.Contains(err.Error(), "already being used") {
		t.Errorf("deleting a gateway with tunnels: %v", err)
	}
	// The routers' interfaces link the tunnels: they go first.
	cleanups = append(cleanups, func(c context.Context) {
		for _, s := range sides {
			r, err := routers.Get(c, &computepb.GetRouterRequest{Project: p, Region: region, Router: s.name})
			if err != nil {
				continue
			}
			r.Interfaces, r.BgpPeers = nil, nil
			if op, err := routers.Update(c, &computepb.UpdateRouterRequest{Project: p, Region: region, Router: s.name, RouterResource: r}); err == nil {
				_ = op.Wait(c)
			}
		}
	})
}

// covers: compute.targetVpnGateways.insert, compute.targetVpnGateways.get, compute.targetVpnGateways.delete, compute.addresses.insert, compute.forwardingRules.insert, compute.routes.insert, compute.routes.delete
//
// TestClassicVPNThroughTheGoClient2383 (#2383), the official compute/apiv1
// REST clients, as network-connectivity/docs/vpn/how-to/creating-static-vpns
// sets up Classic VPN with static routing between two networks: a target
// VPN gateway with a static external address and its ESP, UDP 500 and UDP
// 4500 forwarding rules on each, a route-based tunnel each way (peerIp the
// other gateway's address, selectors 0.0.0.0/0) and a route through each
// tunnel to the other network's subnet. The tunnels are ESTABLISHED; a VM
// on each network; the first reaches the second over the tunnel. Classic
// VPN's static route to an HA tunnel is refused.
func TestClassicVPNThroughTheGoClient2383(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	sfx := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	fws, _ := computeapi.NewFirewallsRESTClient(ctx, opts...)
	addrs, _ := computeapi.NewAddressesRESTClient(ctx, opts...)
	rules, _ := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	tgws, _ := computeapi.NewTargetVpnGatewaysRESTClient(ctx, opts...)
	tuns, _ := computeapi.NewVpnTunnelsRESTClient(ctx, opts...)
	routes, _ := computeapi.NewRoutesRESTClient(ctx, opts...)
	wait := vpnWait(ctx, t)
	var cleanups []func(context.Context)
	t.Cleanup(func() {
		c := context.Background()
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i](c)
		}
	})
	del := func(f func(context.Context) (*computeapi.Operation, error)) {
		cleanups = append(cleanups, func(c context.Context) {
			if op, err := f(c); err == nil {
				_ = op.Wait(c)
			}
		})
	}
	names := []string{"ct-cvpna-" + sfx, "ct-cvpnb-" + sfx}
	cidrs := []string{"10.84.1.0/24", "10.84.2.0/24"}
	network := func(n string) string { return "projects/" + p + "/global/networks/" + n }
	ips := make([]string, 2)
	for i, n := range names {
		wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{Name: proto.String(n), AutoCreateSubnetworks: proto.Bool(false)}}))
		del(func(c context.Context) (*computeapi.Operation, error) {
			return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: n})
		})
		wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
			Name: proto.String(n), Network: proto.String(network(n)), IpCidrRange: proto.String(cidrs[i])}}))
		del(func(c context.Context) (*computeapi.Operation, error) {
			return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: n})
		})
		wait(fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: &computepb.Firewall{
			Name: proto.String(n), Network: proto.String(network(n)), SourceRanges: []string{cidrs[1-i]},
			Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"80"}}}}}))
		del(func(c context.Context) (*computeapi.Operation, error) {
			return fws.Delete(c, &computepb.DeleteFirewallRequest{Project: p, Firewall: n})
		})
		wait(tgws.Insert(ctx, &computepb.InsertTargetVpnGatewayRequest{Project: p, Region: region, TargetVpnGatewayResource: &computepb.TargetVpnGateway{
			Name: proto.String(n), Network: proto.String(network(n))}}))
		del(func(c context.Context) (*computeapi.Operation, error) {
			return tgws.Delete(c, &computepb.DeleteTargetVpnGatewayRequest{Project: p, Region: region, TargetVpnGateway: n})
		})
		wait(addrs.Insert(ctx, &computepb.InsertAddressRequest{Project: p, Region: region, AddressResource: &computepb.Address{Name: proto.String(n)}}))
		del(func(c context.Context) (*computeapi.Operation, error) {
			return addrs.Delete(c, &computepb.DeleteAddressRequest{Project: p, Region: region, Address: n})
		})
		a, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: p, Region: region, Address: n})
		if err != nil {
			t.Fatal(err)
		}
		ips[i] = a.GetAddress()
		for _, r := range []struct{ suffix, proto, port string }{{"esp", "ESP", ""}, {"udp500", "UDP", "500"}, {"udp4500", "UDP", "4500"}} {
			fr := &computepb.ForwardingRule{Name: proto.String(n + "-" + r.suffix), IPProtocol: proto.String(r.proto), IPAddress: proto.String(ips[i]),
				Target: proto.String("projects/" + p + "/regions/" + region + "/targetVpnGateways/" + n)}
			if r.port != "" {
				fr.PortRange = proto.String(r.port)
			}
			wait(rules.Insert(ctx, &computepb.InsertForwardingRuleRequest{Project: p, Region: region, ForwardingRuleResource: fr}))
			rn := n + "-" + r.suffix
			del(func(c context.Context) (*computeapi.Operation, error) {
				return rules.Delete(c, &computepb.DeleteForwardingRuleRequest{Project: p, Region: region, ForwardingRule: rn})
			})
		}
	}
	v := newVPCVMs(ctx, t, h, zone)
	vms := v.make(map[string]*computepb.NetworkInterface{
		"cvpna-" + sfx: {Network: proto.String(network(names[0])), Subnetwork: proto.String("regions/" + region + "/subnetworks/" + names[0])},
		"cvpnb-" + sfx: {Network: proto.String(network(names[1])), Subnetwork: proto.String("regions/" + region + "/subnetworks/" + names[1])}})
	for i, n := range names {
		wait(tuns.Insert(ctx, &computepb.InsertVpnTunnelRequest{Project: p, Region: region, VpnTunnelResource: &computepb.VpnTunnel{
			Name: proto.String(n), TargetVpnGateway: proto.String("projects/" + p + "/regions/" + region + "/targetVpnGateways/" + n),
			PeerIp: proto.String(ips[1-i]), SharedSecret: proto.String("classic-test-secret"), IkeVersion: proto.Int32(2),
			LocalTrafficSelector: []string{"0.0.0.0/0"}, RemoteTrafficSelector: []string{"0.0.0.0/0"}}}))
		del(func(c context.Context) (*computeapi.Operation, error) {
			return tuns.Delete(c, &computepb.DeleteVpnTunnelRequest{Project: p, Region: region, VpnTunnel: n})
		})
		wait(routes.Insert(ctx, &computepb.InsertRouteRequest{Project: p, RouteResource: &computepb.Route{
			Name: proto.String(n), Network: proto.String(network(n)), DestRange: proto.String(cidrs[1-i]), Priority: proto.Uint32(1000),
			NextHopVpnTunnel: proto.String("projects/" + p + "/regions/" + region + "/vpnTunnels/" + n)}}))
		del(func(c context.Context) (*computeapi.Operation, error) {
			return routes.Delete(c, &computepb.DeleteRouteRequest{Project: p, Route: n})
		})
	}
	g, err := tgws.Get(ctx, &computepb.GetTargetVpnGatewayRequest{Project: p, Region: region, TargetVpnGateway: names[0]})
	if err != nil || len(g.GetTunnels()) != 1 || len(g.GetForwardingRules()) != 3 || g.GetStatus() != "READY" {
		t.Fatalf("the target VPN gateway: %v, %v", g, err)
	}
	deadline := time.Now().Add(6 * time.Minute)
	for {
		a, errA := tuns.Get(ctx, &computepb.GetVpnTunnelRequest{Project: p, Region: region, VpnTunnel: names[0]})
		b, errB := tuns.Get(ctx, &computepb.GetVpnTunnelRequest{Project: p, Region: region, VpnTunnel: names[1]})
		if errA != nil || errB != nil {
			t.Fatal(errA, errB)
		}
		if a.GetStatus() == "ESTABLISHED" && b.GetStatus() == "ESTABLISHED" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the Classic tunnels: %s, %s", a.GetStatus(), b.GetStatus())
		}
		time.Sleep(5 * time.Second)
	}
	v.eventually("HTTP through the Classic tunnel", "cvpna-"+sfx, "curl -s -m 5 http://"+vms["cvpnb-"+sfx]+"/", "VM-cvpnb-"+sfx)
}

// covers: compute.interconnects.insert, compute.interconnects.get, compute.interconnects.getDiagnostics, compute.interconnects.delete, compute.interconnectAttachments.insert, compute.interconnectAttachments.get, compute.interconnectAttachments.patch, compute.interconnectAttachments.delete, compute.interconnectLocations.list, compute.interconnectLocations.get
//
// TestInterconnectPartnerAttachmentThroughTheGoClient2383 (#2383), the
// official compute/apiv1 REST clients, as network-connectivity/docs/
// interconnect/how-to/partner/activating-connection sets up Partner
// Interconnect, the service provider played by a PARTNER_PROVIDER
// attachment in the same project: a Partner VLAN attachment on a Cloud
// Router (ASN 16550) is PENDING_PARTNER with a pairing key; the provider's
// attachment with that key leaves it PENDING_CUSTOMER, with the provider's
// bandwidth and ASN and the router's attachment-managed interface and BGP
// peer; activated (adminEnabled), both are ACTIVE; deleted, the provider's
// is DEFUNCT. A Dedicated Interconnect's connection stays UNPROVISIONED, its
// attachment takes a VLAN ID, and the locations are listed.
func TestInterconnectPartnerAttachmentThroughTheGoClient2383(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const region = "us-central1"
	sfx := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	routers, _ := computeapi.NewRoutersRESTClient(ctx, opts...)
	ics, _ := computeapi.NewInterconnectsRESTClient(ctx, opts...)
	atts, _ := computeapi.NewInterconnectAttachmentsRESTClient(ctx, opts...)
	locs, _ := computeapi.NewInterconnectLocationsRESTClient(ctx, opts...)
	wait := vpnWait(ctx, t)
	name := "ct-ic-" + sfx
	var cleanups []func(context.Context)
	t.Cleanup(func() {
		c := context.Background()
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i](c)
		}
	})
	wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{Name: proto.String(name), AutoCreateSubnetworks: proto.Bool(false)}}))
	cleanups = append(cleanups, func(c context.Context) {
		if op, err := nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: name}); err == nil {
			_ = op.Wait(c)
		}
	})
	wait(routers.Insert(ctx, &computepb.InsertRouterRequest{Project: p, Region: region, RouterResource: &computepb.Router{
		Name: proto.String(name), Network: proto.String("projects/" + p + "/global/networks/" + name), Bgp: &computepb.RouterBgp{Asn: proto.Uint32(16550)}}}))
	cleanups = append(cleanups, func(c context.Context) {
		if op, err := routers.Delete(c, &computepb.DeleteRouterRequest{Project: p, Region: region, Router: name}); err == nil {
			_ = op.Wait(c)
		}
	})
	routerURL := "projects/" + p + "/regions/" + region + "/routers/" + name

	var loc *computepb.InterconnectLocation
	it := locs.List(ctx, &computepb.ListInterconnectLocationsRequest{Project: p})
	for {
		l, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if loc == nil && l.GetRegionInfos() != nil {
			loc = l
		}
	}
	if loc == nil {
		t.Fatal("no interconnect locations")
	}
	if got, err := locs.Get(ctx, &computepb.GetInterconnectLocationRequest{Project: p, InterconnectLocation: loc.GetName()}); err != nil || got.GetName() != loc.GetName() {
		t.Fatalf("location get: %v, %v", got, err)
	}
	// Dedicated: the connection is never provisioned locally.
	wait(ics.Insert(ctx, &computepb.InsertInterconnectRequest{Project: p, InterconnectResource: &computepb.Interconnect{
		Name: proto.String(name), Location: proto.String(loc.GetSelfLink()), LinkType: proto.String("LINK_TYPE_ETHERNET_10G_LR"),
		RequestedLinkCount: proto.Int32(1), InterconnectType: proto.String("DEDICATED"), CustomerName: proto.String("compat")}}))
	cleanups = append(cleanups, func(c context.Context) {
		if op, err := ics.Delete(c, &computepb.DeleteInterconnectRequest{Project: p, Interconnect: name}); err == nil {
			_ = op.Wait(c)
		}
	})
	ic, err := ics.Get(ctx, &computepb.GetInterconnectRequest{Project: p, Interconnect: name})
	if err != nil || ic.GetState() != "UNPROVISIONED" || ic.GetOperationalStatus() != "OS_UNPROVISIONED" {
		t.Fatalf("the interconnect: %v, %v", ic, err)
	}
	if _, err := ics.GetDiagnostics(ctx, &computepb.GetDiagnosticsInterconnectRequest{Project: p, Interconnect: name}); err != nil {
		t.Fatalf("getDiagnostics: %v", err)
	}
	wait(atts.Insert(ctx, &computepb.InsertInterconnectAttachmentRequest{Project: p, Region: region, InterconnectAttachmentResource: &computepb.InterconnectAttachment{
		Name: proto.String(name + "-ded"), Interconnect: proto.String(ic.GetSelfLink()), Router: proto.String(routerURL), Type: proto.String("DEDICATED")}}))
	cleanups = append(cleanups, func(c context.Context) {
		if op, err := atts.Delete(c, &computepb.DeleteInterconnectAttachmentRequest{Project: p, Region: region, InterconnectAttachment: name + "-ded"}); err == nil {
			_ = op.Wait(c)
		}
	})
	ded, err := atts.Get(ctx, &computepb.GetInterconnectAttachmentRequest{Project: p, Region: region, InterconnectAttachment: name + "-ded"})
	if err != nil || ded.GetVlanTag8021Q() < 2 || ded.GetCloudRouterIpAddress() == "" || ded.GetState() != "UNPROVISIONED" {
		t.Fatalf("the Dedicated attachment: %v, %v", ded, err)
	}
	wait(atts.Delete(ctx, &computepb.DeleteInterconnectAttachmentRequest{Project: p, Region: region, InterconnectAttachment: name + "-ded"}))

	// Partner.
	wait(atts.Insert(ctx, &computepb.InsertInterconnectAttachmentRequest{Project: p, Region: region, InterconnectAttachmentResource: &computepb.InterconnectAttachment{
		Name: proto.String(name), Router: proto.String(routerURL), Type: proto.String("PARTNER"), EdgeAvailabilityDomain: proto.String("AVAILABILITY_DOMAIN_1")}}))
	cleanups = append(cleanups, func(c context.Context) {
		for _, n := range []string{name, name + "-prov"} {
			if op, err := atts.Delete(c, &computepb.DeleteInterconnectAttachmentRequest{Project: p, Region: region, InterconnectAttachment: n}); err == nil {
				_ = op.Wait(c)
			}
		}
	})
	get := func(n string) *computepb.InterconnectAttachment {
		t.Helper()
		a, err := atts.Get(ctx, &computepb.GetInterconnectAttachmentRequest{Project: p, Region: region, InterconnectAttachment: n})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	pa := get(name)
	if pa.GetState() != "PENDING_PARTNER" || !strings.HasSuffix(pa.GetPairingKey(), "/"+region+"/1") || pa.GetAdminEnabled() {
		t.Fatalf("the Partner attachment: %v", pa)
	}
	wait(atts.Insert(ctx, &computepb.InsertInterconnectAttachmentRequest{Project: p, Region: region, InterconnectAttachmentResource: &computepb.InterconnectAttachment{
		Name: proto.String(name + "-prov"), Type: proto.String("PARTNER_PROVIDER"), PairingKey: proto.String(pa.GetPairingKey()),
		Bandwidth: proto.String("BPS_500M"), PartnerAsn: proto.Int64(65100),
		PartnerMetadata: &computepb.InterconnectAttachmentPartnerMetadata{PartnerName: proto.String("Compat provider"),
			InterconnectName: proto.String("compat-1"), PortalUrl: proto.String("https://provider.invalid/")}}}))
	pa = get(name)
	if pa.GetState() != "PENDING_CUSTOMER" || pa.GetBandwidth() != "BPS_500M" || pa.GetPartnerAsn() != 65100 || pa.GetCloudRouterIpAddress() == "" {
		t.Fatalf("after the provider: %v", pa)
	}
	r, err := routers.Get(ctx, &computepb.GetRouterRequest{Project: p, Region: region, Router: name})
	if err != nil || len(r.GetInterfaces()) != 1 || len(r.GetBgpPeers()) != 1 || r.GetBgpPeers()[0].GetManagementType() != "MANAGED_BY_ATTACHMENT" ||
		!strings.HasSuffix(r.GetInterfaces()[0].GetLinkedInterconnectAttachment(), "/interconnectAttachments/"+name) {
		t.Fatalf("the router Google configures: %v, %v", r, err)
	}
	wait(atts.Patch(ctx, &computepb.PatchInterconnectAttachmentRequest{Project: p, Region: region, InterconnectAttachment: name,
		InterconnectAttachmentResource: &computepb.InterconnectAttachment{AdminEnabled: proto.Bool(true)}}))
	if a, b := get(name), get(name+"-prov"); a.GetState() != "ACTIVE" || b.GetState() != "ACTIVE" || !a.GetAdminEnabled() {
		t.Fatalf("activated: %v / %v", a, b)
	}
	wait(atts.Delete(ctx, &computepb.DeleteInterconnectAttachmentRequest{Project: p, Region: region, InterconnectAttachment: name}))
	if b := get(name + "-prov"); b.GetState() != "DEFUNCT" {
		t.Fatalf("the provider's after the customer's went: %v", b)
	}
}

// covers: compute.externalVpnGateways.insert, compute.externalVpnGateways.get, compute.externalVpnGateways.delete
//
// TestGcloudVPNAndInterconnect2383 (#2383), gcloud's compute commands, as
// creating-ha-vpn and partner/creating-vlan-attachments run them: vpn-gateways
// create and describe, external-vpn-gateways create, vpn-tunnels create to
// the external gateway (FIRST_HANDSHAKE: no peer on this machine answers),
// routers add-interface and add-bgp-peer on the tunnel, and get-status;
// target-vpn-gateways create; interconnects attachments partner create
// with its pairing key; interconnects locations list.
func TestGcloudVPNAndInterconnect2383(t *testing.T) {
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
	pr := "--project=" + h.Project()
	const region = "us-east1"
	rg := "--region=" + region
	sfx := time.Now().UnixNano() % 1e6
	n := fmt.Sprintf("gvpn-%d", sfx)
	t.Cleanup(func() {
		_, _ = run("compute", "interconnects", "attachments", "delete", n, rg, pr)
		_, _ = run("compute", "vpn-tunnels", "delete", n, rg, pr)
		_, _ = run("compute", "routers", "delete", n, rg, pr)
		_, _ = run("compute", "vpn-gateways", "delete", n, rg, pr)
		_, _ = run("compute", "target-vpn-gateways", "delete", n, rg, pr)
		_, _ = run("compute", "external-vpn-gateways", "delete", n, pr)
		_, _ = run("compute", "networks", "delete", n, pr)
	})
	gc("compute", "networks", "create", n, "--subnet-mode=custom", pr)
	gc("compute", "vpn-gateways", "create", n, "--network="+n, rg, pr)
	if got := gc("compute", "vpn-gateways", "describe", n, rg, "--format=value(vpnInterfaces[0].ipAddress,vpnInterfaces[1].ipAddress)", pr); len(strings.Fields(got)) != 2 {
		t.Errorf("vpn-gateways describe: %q", got)
	}
	gc("compute", "external-vpn-gateways", "create", n, "--interfaces=0=192.0.2.10,1=192.0.2.11", pr)
	if got := gc("compute", "external-vpn-gateways", "describe", n, "--format=value(redundancyType)", pr); !strings.Contains(got, "TWO_IPS_REDUNDANCY") {
		t.Errorf("external-vpn-gateways describe: %q", got)
	}
	gc("compute", "routers", "create", n, "--network="+n, "--asn=65001", rg, pr)
	gc("compute", "vpn-tunnels", "create", n, "--vpn-gateway="+n, "--interface=0", "--peer-external-gateway="+n,
		"--peer-external-gateway-interface=0", "--ike-version=2", "--shared-secret=gcloud-test-secret", "--router="+n, rg, pr)
	if got := gc("compute", "vpn-tunnels", "describe", n, rg, "--format=value(status,peerIp)", pr); !strings.Contains(got, "FIRST_HANDSHAKE") || !strings.Contains(got, "192.0.2.10") {
		t.Errorf("vpn-tunnels describe: %q", got)
	}
	gc("compute", "routers", "add-interface", n, "--interface-name=if-0", "--ip-address=169.254.10.1", "--mask-length=30", "--vpn-tunnel="+n, rg, pr)
	gc("compute", "routers", "add-bgp-peer", n, "--peer-name=peer-0", "--interface=if-0", "--peer-ip-address=169.254.10.2", "--peer-asn=65002", rg, pr)
	if got := gc("compute", "routers", "get-status", n, rg, "--format=value(result.bgpPeerStatus[0].linkedVpnTunnel,result.bgpPeerStatus[0].status)", pr); !strings.Contains(got, "/vpnTunnels/"+n) || !strings.Contains(got, "DOWN") {
		t.Errorf("routers get-status: %q", got)
	}
	if got := gc("compute", "vpn-gateways", "get-status", n, rg, "--format=json", pr); !strings.Contains(got, "CONNECTION_REDUNDANCY_NOT_MET") {
		t.Errorf("vpn-gateways get-status: %s", got)
	}
	if out, err := run("compute", "vpn-gateways", "delete", n, rg, pr); err == nil {
		t.Errorf("deleting a gateway in use: %s", out)
	}
	gc("compute", "target-vpn-gateways", "create", n, "--network="+n, rg, pr)
	if got := gc("compute", "target-vpn-gateways", "list", "--format=value(name)", pr); !strings.Contains(got, n) {
		t.Errorf("target-vpn-gateways list: %q", got)
	}
	// Partner Interconnect.
	gc("compute", "routers", "remove-bgp-peer", n, "--peer-name=peer-0", rg, pr)
	gc("compute", "routers", "remove-interface", n, "--interface-name=if-0", rg, pr)
	gc("compute", "vpn-tunnels", "delete", n, rg, pr)
	gc("compute", "routers", "delete", n, rg, pr)
	gc("compute", "routers", "create", n, "--network="+n, "--asn=16550", rg, pr)
	gc("compute", "interconnects", "attachments", "partner", "create", n, "--router="+n, "--edge-availability-domain=availability-domain-1", rg, pr)
	if got := gc("compute", "interconnects", "attachments", "describe", n, rg, "--format=value(state,pairingKey)", pr); !strings.Contains(got, "PENDING_PARTNER") || !strings.Contains(got, "/"+region+"/1") {
		t.Errorf("attachments describe: %q", got)
	}
	if got := gc("compute", "interconnects", "locations", "list", "--format=value(name)", pr); strings.TrimSpace(got) == "" {
		t.Errorf("locations list: %q", got)
	}
}

// TestTerraformHAVPN2383 (#2383), the Google provider's HA VPN resources as
// its google_compute_ha_vpn_gateway example has them: two networks, an HA
// VPN gateway and a router each, two tunnels each way, router interfaces
// and BGP peers; applied, the tunnels exist with Google's status and a
// second plan is empty; destroyed, they are gone.
func TestTerraformHAVPN2383(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	tuns, _ := computeapi.NewVpnTunnelsRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = tuns.Close() })
	m := newTFModule(t)
	name := fmt.Sprintf("tfvpn-%d", time.Now().UnixNano()%1e6)
	m.write(fmt.Sprintf(`
locals {
  sides = {
    a = { asn = 64514, peer = "b", cidr = "10.85.1.0/24" }
    b = { asn = 64515, peer = "a", cidr = "10.85.2.0/24" }
  }
  tunnels = {
    a0 = { side = "a", iface = 0, ip = "169.254.0.1", peer = "169.254.0.2" }
    a1 = { side = "a", iface = 1, ip = "169.254.1.1", peer = "169.254.1.2" }
    b0 = { side = "b", iface = 0, ip = "169.254.0.2", peer = "169.254.0.1" }
    b1 = { side = "b", iface = 1, ip = "169.254.1.2", peer = "169.254.1.1" }
  }
}
resource "google_compute_network" "n" {
  for_each                = local.sides
  project                 = %[1]q
  name                    = "%[2]s-${each.key}"
  auto_create_subnetworks = false
}
resource "google_compute_subnetwork" "s" {
  for_each      = local.sides
  project       = %[1]q
  region        = "us-central1"
  name          = "%[2]s-${each.key}"
  network       = google_compute_network.n[each.key].id
  ip_cidr_range = each.value.cidr
}
resource "google_compute_ha_vpn_gateway" "g" {
  for_each = local.sides
  project  = %[1]q
  region   = "us-central1"
  name     = "%[2]s-${each.key}"
  network  = google_compute_network.n[each.key].id
}
resource "google_compute_router" "r" {
  for_each = local.sides
  project  = %[1]q
  region   = "us-central1"
  name     = "%[2]s-${each.key}"
  network  = google_compute_network.n[each.key].name
  bgp {
    asn = each.value.asn
  }
}
resource "google_compute_vpn_tunnel" "t" {
  for_each              = local.tunnels
  project               = %[1]q
  region                = "us-central1"
  name                  = "%[2]s-${each.key}"
  vpn_gateway           = google_compute_ha_vpn_gateway.g[each.value.side].id
  peer_gcp_gateway      = google_compute_ha_vpn_gateway.g[local.sides[each.value.side].peer].id
  shared_secret         = "terraform-test-secret-${each.value.iface}"
  router                = google_compute_router.r[each.value.side].id
  vpn_gateway_interface = each.value.iface
}
resource "google_compute_router_interface" "i" {
  for_each   = local.tunnels
  project    = %[1]q
  region     = "us-central1"
  name       = "if-${each.key}"
  router     = google_compute_router.r[each.value.side].name
  ip_range   = "${each.value.ip}/30"
  vpn_tunnel = google_compute_vpn_tunnel.t[each.key].name
}
resource "google_compute_router_peer" "p" {
  for_each                  = local.tunnels
  project                   = %[1]q
  region                    = "us-central1"
  name                      = "peer-${each.key}"
  router                    = google_compute_router.r[each.value.side].name
  peer_ip_address           = each.value.peer
  peer_asn                  = local.sides[local.sides[each.value.side].peer].asn
  advertised_route_priority = 100
  interface                 = google_compute_router_interface.i[each.key].name
}
resource "google_compute_external_vpn_gateway" "e" {
  project         = %[1]q
  name            = "%[2]s-e"
  redundancy_type = "SINGLE_IP_INTERNALLY_REDUNDANT"
  interface {
    id         = 0
    ip_address = "192.0.2.20"
  }
}
`, m.project, name))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	tu, err := tuns.Get(ctx, &computepb.GetVpnTunnelRequest{Project: m.project, Region: "us-central1", VpnTunnel: name + "-a0"})
	if err != nil || tu.GetStatus() == "" || tu.GetDetailedStatus() == "" || !strings.HasSuffix(tu.GetPeerGcpGateway(), "/vpnGateways/"+name+"-b") {
		t.Fatalf("the tunnel Terraform made: %v, %v", tu, err)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := tuns.Get(ctx, &computepb.GetVpnTunnelRequest{Project: m.project, Region: "us-central1", VpnTunnel: name + "-a0"}); err == nil {
		t.Fatal("the tunnel outlived destroy")
	}
}

// covers: compute.vpnGateways.list, compute.vpnGateways.aggregatedList, compute.vpnGateways.setLabels, compute.vpnGateways.testIamPermissions, compute.vpnTunnels.aggregatedList, compute.vpnTunnels.setLabels, compute.targetVpnGateways.list, compute.targetVpnGateways.aggregatedList, compute.targetVpnGateways.setLabels, compute.externalVpnGateways.list, compute.externalVpnGateways.setLabels, compute.externalVpnGateways.testIamPermissions, compute.interconnects.list, compute.interconnects.patch, compute.interconnects.setLabels, compute.interconnectAttachments.list, compute.interconnectAttachments.aggregatedList, compute.interconnectAttachments.setLabels
//
// TestVPNAndInterconnectListsAndLabelsThroughTheGoClient2383 (#2383), the
// official compute/apiv1 REST clients: list and aggregatedList of HA and
// Classic VPN gateways, tunnels, peer VPN gateways, interconnects and VLAN
// attachments; setLabels on each under its labelFingerprint (a stale one
// refused 412); testIamPermissions on the gateways; an interconnect's patch.
func TestVPNAndInterconnectListsAndLabelsThroughTheGoClient2383(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const region = "us-east1"
	n := fmt.Sprintf("ct-vl-%d", time.Now().UnixNano()%1e6)
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	routers, _ := computeapi.NewRoutersRESTClient(ctx, opts...)
	gws, _ := computeapi.NewVpnGatewaysRESTClient(ctx, opts...)
	tgws, _ := computeapi.NewTargetVpnGatewaysRESTClient(ctx, opts...)
	exts, _ := computeapi.NewExternalVpnGatewaysRESTClient(ctx, opts...)
	tuns, _ := computeapi.NewVpnTunnelsRESTClient(ctx, opts...)
	ics, _ := computeapi.NewInterconnectsRESTClient(ctx, opts...)
	atts, _ := computeapi.NewInterconnectAttachmentsRESTClient(ctx, opts...)
	locs, _ := computeapi.NewInterconnectLocationsRESTClient(ctx, opts...)
	wait := vpnWait(ctx, t)
	var cleanups []func(context.Context) (*computeapi.Operation, error)
	t.Cleanup(func() {
		c := context.Background()
		for i := len(cleanups) - 1; i >= 0; i-- {
			if op, err := cleanups[i](c); err == nil {
				_ = op.Wait(c)
			}
		}
	})
	network := "projects/" + p + "/global/networks/" + n
	wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{Name: proto.String(n), AutoCreateSubnetworks: proto.Bool(false)}}))
	cleanups = append(cleanups, func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: n})
	})
	wait(routers.Insert(ctx, &computepb.InsertRouterRequest{Project: p, Region: region, RouterResource: &computepb.Router{
		Name: proto.String(n), Network: proto.String(network), Bgp: &computepb.RouterBgp{Asn: proto.Uint32(16550)}}}))
	cleanups = append(cleanups, func(c context.Context) (*computeapi.Operation, error) {
		return routers.Delete(c, &computepb.DeleteRouterRequest{Project: p, Region: region, Router: n})
	})
	wait(gws.Insert(ctx, &computepb.InsertVpnGatewayRequest{Project: p, Region: region, VpnGatewayResource: &computepb.VpnGateway{Name: proto.String(n), Network: proto.String(network)}}))
	cleanups = append(cleanups, func(c context.Context) (*computeapi.Operation, error) {
		return gws.Delete(c, &computepb.DeleteVpnGatewayRequest{Project: p, Region: region, VpnGateway: n})
	})
	wait(tgws.Insert(ctx, &computepb.InsertTargetVpnGatewayRequest{Project: p, Region: region, TargetVpnGatewayResource: &computepb.TargetVpnGateway{Name: proto.String(n), Network: proto.String(network)}}))
	cleanups = append(cleanups, func(c context.Context) (*computeapi.Operation, error) {
		return tgws.Delete(c, &computepb.DeleteTargetVpnGatewayRequest{Project: p, Region: region, TargetVpnGateway: n})
	})
	wait(exts.Insert(ctx, &computepb.InsertExternalVpnGatewayRequest{Project: p, ExternalVpnGatewayResource: &computepb.ExternalVpnGateway{
		Name: proto.String(n), RedundancyType: proto.String("SINGLE_IP_INTERNALLY_REDUNDANT"),
		Interfaces: []*computepb.ExternalVpnGatewayInterface{{Id: proto.Uint32(0), IpAddress: proto.String("192.0.2.30")}}}}))
	cleanups = append(cleanups, func(c context.Context) (*computeapi.Operation, error) {
		return exts.Delete(c, &computepb.DeleteExternalVpnGatewayRequest{Project: p, ExternalVpnGateway: n})
	})
	wait(tuns.Insert(ctx, &computepb.InsertVpnTunnelRequest{Project: p, Region: region, VpnTunnelResource: &computepb.VpnTunnel{
		Name: proto.String(n), VpnGateway: proto.String("projects/" + p + "/regions/" + region + "/vpnGateways/" + n), VpnGatewayInterface: proto.Int32(0),
		PeerExternalGateway: proto.String("projects/" + p + "/global/externalVpnGateways/" + n), PeerExternalGatewayInterface: proto.Int32(0),
		SharedSecret: proto.String("lists-test-secret"), Router: proto.String("projects/" + p + "/regions/" + region + "/routers/" + n)}}))
	cleanups = append(cleanups, func(c context.Context) (*computeapi.Operation, error) {
		return tuns.Delete(c, &computepb.DeleteVpnTunnelRequest{Project: p, Region: region, VpnTunnel: n})
	})
	l, err := locs.List(ctx, &computepb.ListInterconnectLocationsRequest{Project: p}).Next()
	if err != nil {
		t.Fatal(err)
	}
	wait(ics.Insert(ctx, &computepb.InsertInterconnectRequest{Project: p, InterconnectResource: &computepb.Interconnect{
		Name: proto.String(n), Location: proto.String(l.GetSelfLink()), LinkType: proto.String("LINK_TYPE_ETHERNET_10G_LR"),
		RequestedLinkCount: proto.Int32(1), InterconnectType: proto.String("DEDICATED"), CustomerName: proto.String("compat")}}))
	cleanups = append(cleanups, func(c context.Context) (*computeapi.Operation, error) {
		return ics.Delete(c, &computepb.DeleteInterconnectRequest{Project: p, Interconnect: n})
	})
	wait(atts.Insert(ctx, &computepb.InsertInterconnectAttachmentRequest{Project: p, Region: region, InterconnectAttachmentResource: &computepb.InterconnectAttachment{
		Name: proto.String(n), Type: proto.String("PARTNER"), EdgeAvailabilityDomain: proto.String("AVAILABILITY_DOMAIN_ANY"),
		Router: proto.String("projects/" + p + "/regions/" + region + "/routers/" + n)}}))
	cleanups = append(cleanups, func(c context.Context) (*computeapi.Operation, error) {
		return atts.Delete(c, &computepb.DeleteInterconnectAttachmentRequest{Project: p, Region: region, InterconnectAttachment: n})
	})

	// Lists, each finding the one made.
	names := func(what string, next func() (string, error)) {
		t.Helper()
		for {
			name, err := next()
			if err == iterator.Done {
				t.Errorf("%s: %s not listed", what, n)
				return
			}
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			if name == n {
				return
			}
		}
	}
	gl := gws.List(ctx, &computepb.ListVpnGatewaysRequest{Project: p, Region: region})
	names("vpnGateways.list", func() (string, error) { g, err := gl.Next(); return g.GetName(), err })
	tl := tgws.List(ctx, &computepb.ListTargetVpnGatewaysRequest{Project: p, Region: region})
	names("targetVpnGateways.list", func() (string, error) { g, err := tl.Next(); return g.GetName(), err })
	el := exts.List(ctx, &computepb.ListExternalVpnGatewaysRequest{Project: p})
	names("externalVpnGateways.list", func() (string, error) { g, err := el.Next(); return g.GetName(), err })
	il := ics.List(ctx, &computepb.ListInterconnectsRequest{Project: p})
	names("interconnects.list", func() (string, error) { g, err := il.Next(); return g.GetName(), err })
	al := atts.List(ctx, &computepb.ListInterconnectAttachmentsRequest{Project: p, Region: region})
	names("interconnectAttachments.list", func() (string, error) { g, err := al.Next(); return g.GetName(), err })
	aggregated := func(what string, next func() (int, error)) {
		t.Helper()
		total := 0
		for {
			c, err := next()
			if err == iterator.Done {
				break
			}
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			total += c
		}
		if total == 0 {
			t.Errorf("%s: nothing listed", what)
		}
	}
	ga := gws.AggregatedList(ctx, &computepb.AggregatedListVpnGatewaysRequest{Project: p})
	aggregated("vpnGateways.aggregatedList", func() (int, error) { kv, err := ga.Next(); return len(kv.Value.GetVpnGateways()), err })
	ta := tgws.AggregatedList(ctx, &computepb.AggregatedListTargetVpnGatewaysRequest{Project: p})
	aggregated("targetVpnGateways.aggregatedList", func() (int, error) { kv, err := ta.Next(); return len(kv.Value.GetTargetVpnGateways()), err })
	ua := tuns.AggregatedList(ctx, &computepb.AggregatedListVpnTunnelsRequest{Project: p})
	aggregated("vpnTunnels.aggregatedList", func() (int, error) { kv, err := ua.Next(); return len(kv.Value.GetVpnTunnels()), err })
	aa := atts.AggregatedList(ctx, &computepb.AggregatedListInterconnectAttachmentsRequest{Project: p})
	aggregated("interconnectAttachments.aggregatedList", func() (int, error) {
		kv, err := aa.Next()
		return len(kv.Value.GetInterconnectAttachments()), err
	})

	// setLabels, under each one's fingerprint.
	labels := map[string]string{"env": "compat"}
	g, _ := gws.Get(ctx, &computepb.GetVpnGatewayRequest{Project: p, Region: region, VpnGateway: n})
	wait(gws.SetLabels(ctx, &computepb.SetLabelsVpnGatewayRequest{Project: p, Region: region, Resource: n,
		RegionSetLabelsRequestResource: &computepb.RegionSetLabelsRequest{Labels: labels, LabelFingerprint: proto.String(g.GetLabelFingerprint())}}))
	if _, err := gws.SetLabels(ctx, &computepb.SetLabelsVpnGatewayRequest{Project: p, Region: region, Resource: n,
		RegionSetLabelsRequestResource: &computepb.RegionSetLabelsRequest{Labels: map[string]string{}, LabelFingerprint: proto.String(g.GetLabelFingerprint())}}); err == nil ||
		!strings.Contains(err.Error(), "412") {
		t.Errorf("a stale label fingerprint: %v", err)
	}
	tg, _ := tgws.Get(ctx, &computepb.GetTargetVpnGatewayRequest{Project: p, Region: region, TargetVpnGateway: n})
	wait(tgws.SetLabels(ctx, &computepb.SetLabelsTargetVpnGatewayRequest{Project: p, Region: region, Resource: n,
		RegionSetLabelsRequestResource: &computepb.RegionSetLabelsRequest{Labels: labels, LabelFingerprint: proto.String(tg.GetLabelFingerprint())}}))
	tu, _ := tuns.Get(ctx, &computepb.GetVpnTunnelRequest{Project: p, Region: region, VpnTunnel: n})
	wait(tuns.SetLabels(ctx, &computepb.SetLabelsVpnTunnelRequest{Project: p, Region: region, Resource: n,
		RegionSetLabelsRequestResource: &computepb.RegionSetLabelsRequest{Labels: labels, LabelFingerprint: proto.String(tu.GetLabelFingerprint())}}))
	e, _ := exts.Get(ctx, &computepb.GetExternalVpnGatewayRequest{Project: p, ExternalVpnGateway: n})
	wait(exts.SetLabels(ctx, &computepb.SetLabelsExternalVpnGatewayRequest{Project: p, Resource: n,
		GlobalSetLabelsRequestResource: &computepb.GlobalSetLabelsRequest{Labels: labels, LabelFingerprint: proto.String(e.GetLabelFingerprint())}}))
	ic, _ := ics.Get(ctx, &computepb.GetInterconnectRequest{Project: p, Interconnect: n})
	wait(ics.SetLabels(ctx, &computepb.SetLabelsInterconnectRequest{Project: p, Resource: n,
		GlobalSetLabelsRequestResource: &computepb.GlobalSetLabelsRequest{Labels: labels, LabelFingerprint: proto.String(ic.GetLabelFingerprint())}}))
	a, _ := atts.Get(ctx, &computepb.GetInterconnectAttachmentRequest{Project: p, Region: region, InterconnectAttachment: n})
	wait(atts.SetLabels(ctx, &computepb.SetLabelsInterconnectAttachmentRequest{Project: p, Region: region, Resource: n,
		RegionSetLabelsRequestResource: &computepb.RegionSetLabelsRequest{Labels: labels, LabelFingerprint: proto.String(a.GetLabelFingerprint())}}))
	if g, _ := gws.Get(ctx, &computepb.GetVpnGatewayRequest{Project: p, Region: region, VpnGateway: n}); g.GetLabels()["env"] != "compat" {
		t.Errorf("the gateway's labels: %v", g.GetLabels())
	}
	if e, _ := exts.Get(ctx, &computepb.GetExternalVpnGatewayRequest{Project: p, ExternalVpnGateway: n}); e.GetLabels()["env"] != "compat" {
		t.Errorf("the peer gateway's labels: %v", e.GetLabels())
	}
	if a, _ := atts.Get(ctx, &computepb.GetInterconnectAttachmentRequest{Project: p, Region: region, InterconnectAttachment: n}); a.GetLabels()["env"] != "compat" {
		t.Errorf("the attachment's labels: %v", a.GetLabels())
	}
	// testIamPermissions: the caller holds what it asks for here.
	perms := []string{"compute.vpnGateways.get"}
	if r, err := gws.TestIamPermissions(ctx, &computepb.TestIamPermissionsVpnGatewayRequest{Project: p, Region: region, Resource: n,
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: perms}}); err != nil || len(r.GetPermissions()) != 1 {
		t.Errorf("vpnGateways.testIamPermissions: %v, %v", r, err)
	}
	if r, err := exts.TestIamPermissions(ctx, &computepb.TestIamPermissionsExternalVpnGatewayRequest{Project: p, Resource: n,
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.externalVpnGateways.get"}}}); err != nil || len(r.GetPermissions()) != 1 {
		t.Errorf("externalVpnGateways.testIamPermissions: %v, %v", r, err)
	}
	// An interconnect's patch.
	wait(ics.Patch(ctx, &computepb.PatchInterconnectRequest{Project: p, Interconnect: n, InterconnectResource: &computepb.Interconnect{
		Description: proto.String("patched"), RequestedLinkCount: proto.Int32(2)}}))
	if ic, _ := ics.Get(ctx, &computepb.GetInterconnectRequest{Project: p, Interconnect: n}); ic.GetDescription() != "patched" || ic.GetRequestedLinkCount() != 2 ||
		ic.GetLabels()["env"] != "compat" {
		t.Errorf("the patched interconnect: %v", ic)
	}
}
