//go:build compat

package compat

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// covers: google.cloud.networkconnectivity.v1.HubService/CreateHub, google.cloud.networkconnectivity.v1.HubService/CreateSpoke, google.cloud.networkconnectivity.v1.HubService/UpdateSpoke, google.cloud.networkconnectivity.v1.HubService/DeleteSpoke, compute.networkFirewallPolicies.insert, compute.networkFirewallPolicies.addRule, compute.networkFirewallPolicies.addAssociation
//
// TestNCCTrafficAcrossSpokes2400 (#2400): VMs of VPC networks that are
// spokes of one hub reach each other, as
// network-connectivity-center/concepts/vpc-spokes-overview describes it,
// with no peering between them. In a mesh hub a and b reach each other;
// b's subnet b2, excluded from b's exports, is not reached from a, and
// once the exclude is dropped it is. A network firewall policy on b
// allowing port 80 only from VPC_NETWORKS [a] admits a's VM, a spoke of
// the same hub, and not c's, a network of no hub. In a star hub the
// center reaches both edges and each edge the center, but the edges don't
// reach each other. Deleting a spoke cuts its network off.
func TestNCCTrafficAcrossSpokes2400(t *testing.T) {
	h := New(t)
	c := newNCCClients(t, h)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	sfx := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	g := "projects/" + p + "/locations/global"
	wait := func(what string) func(*computeapi.Operation, error) {
		return func(op *computeapi.Operation, err error) {
			t.Helper()
			if err == nil {
				err = op.Wait(ctx)
			}
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
	}
	// The hubs go after the spokes and networks they hold: cleanups run
	// last first.
	mesh := nccHub(ctx, t, c.hub, p, "tm-"+sfx, &ncpb.Hub{})
	star := nccHub(ctx, t, c.hub, p, "ts-"+sfx, &ncpb.Hub{PresetTopology: ncpb.PresetTopology_STAR})
	type netSpec struct{ name, cidr, cidr2 string }
	specs := []netSpec{{"a", "10.121.0.0/24", ""}, {"b", "10.122.0.0/24", "10.122.1.0/24"}, {"c", "10.123.0.0/24", ""},
		{"x", "10.124.0.0/24", ""}, {"e1", "10.125.0.0/24", ""}, {"e2", "10.126.0.0/24", ""}}
	nets := map[string]string{}
	fws, _ := computeapi.NewFirewallsRESTClient(ctx, opts...)
	for _, s := range specs {
		subs := [][2]string{{"t" + s.name + "-" + sfx, s.cidr}}
		if s.cidr2 != "" {
			subs = append(subs, [2]string{"t" + s.name + "2-" + sfx, s.cidr2})
		}
		nets[s.name] = nccNet(ctx, t, h, p, "t"+s.name+"-"+sfx, subs...)
		// Each network admits port 80 from the 10.120.0.0/12 VMs.
		fw := "t" + s.name + "-" + sfx + "-80"
		wait("firewall " + fw)(fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: &computepb.Firewall{
			Name: proto.String(fw), Network: proto.String(nets[s.name]), SourceRanges: []string{"10.120.0.0/12"},
			Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"80"}}}}}))
		t.Cleanup(func() {
			if op, err := fws.Delete(context.Background(), &computepb.DeleteFirewallRequest{Project: p, Firewall: fw}); err == nil {
				_ = op.Wait(context.Background())
			}
		})
	}
	vpc := func(n string) *ncpb.LinkedVpcNetwork { return &ncpb.LinkedVpcNetwork{Uri: nets[n]} }
	nccSpoke(ctx, t, c.hub, g, "ta-"+sfx, &ncpb.Spoke{Hub: mesh, LinkedVpcNetwork: vpc("a")})
	lb := vpc("b")
	lb.ExcludeExportRanges = []string{"10.122.1.0/24"}
	nccSpoke(ctx, t, c.hub, g, "tb-"+sfx, &ncpb.Spoke{Hub: mesh, LinkedVpcNetwork: lb})
	nccSpoke(ctx, t, c.hub, g, "tx-"+sfx, &ncpb.Spoke{Hub: star, Group: "center", LinkedVpcNetwork: vpc("x")})
	nccSpoke(ctx, t, c.hub, g, "te1-"+sfx, &ncpb.Spoke{Hub: star, Group: "edge", LinkedVpcNetwork: vpc("e1")})
	nccSpoke(ctx, t, c.hub, g, "te2-"+sfx, &ncpb.Spoke{Hub: star, Group: "edge", LinkedVpcNetwork: vpc("e2")})

	vms := newVPCVMs(ctx, t, h, zone)
	vm := func(n, sub string) string { return "t" + n + "vm-" + sfx + sub }
	nic := func(n, sub string) *computepb.NetworkInterface {
		return &computepb.NetworkInterface{Network: proto.String(nets[n]), Subnetwork: proto.String("regions/" + region + "/subnetworks/t" + n + sub + "-" + sfx)}
	}
	ips := vms.make(map[string]*computepb.NetworkInterface{
		vm("a", ""): nic("a", ""), vm("b", ""): nic("b", ""), vm("b", "2"): nic("b", "2"), vm("c", ""): nic("c", ""),
		vm("x", ""): nic("x", ""), vm("e1", ""): nic("e1", ""), vm("e2", ""): nic("e2", ""),
	})
	curl := func(to string) string { return "curl -s -m 4 http://" + ips[to] + "/ || echo UNREACHABLE" }
	reach := func(what, from, to string) { vms.eventually(what, from, curl(to), "VM-"+to) }
	never := func(what, from, to string) {
		t.Helper()
		if out := vms.run(from, curl(to)); strings.Contains(out, "VM-") {
			t.Errorf("%s: %s reached %s: %q", what, from, to, out)
		}
	}

	// Mesh.
	reach("a reaches b through the hub", vm("a", ""), vm("b", ""))
	reach("b reaches a through the hub", vm("b", ""), vm("a", ""))
	never("b's excluded subnet", vm("a", ""), vm("b", "2"))
	never("c is in no hub", vm("a", ""), vm("c", ""))
	// Star.
	reach("the center reaches edge 1", vm("x", ""), vm("e1", ""))
	reach("edge 2 reaches the center", vm("e2", ""), vm("x", ""))
	never("edge to edge", vm("e1", ""), vm("e2", ""))
	never("another hub's spoke", vm("x", ""), vm("a", ""))

	// The exclude dropped: b2 is exported.
	op, err := c.hub.UpdateSpoke(ctx, &ncpb.UpdateSpokeRequest{Spoke: &ncpb.Spoke{Name: g + "/spokes/tb-" + sfx, LinkedVpcNetwork: &ncpb.LinkedVpcNetwork{}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"linked_vpc_network.exclude_export_ranges"}}})
	if err == nil {
		_, err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("UpdateSpoke: %v", err)
	}
	reach("b's subnet once exported", vm("a", ""), vm("b", "2"))

	// A network firewall policy on b: port 80 from VPC_NETWORKS [a] only.
	gfp, _ := computeapi.NewNetworkFirewallPoliciesRESTClient(ctx, opts...)
	pol := "tfp-" + sfx
	wait("the policy")(gfp.Insert(ctx, &computepb.InsertNetworkFirewallPolicyRequest{Project: p, FirewallPolicyResource: &computepb.FirewallPolicy{Name: proto.String(pol)}}))
	t.Cleanup(func() {
		c := context.Background()
		if op, err := gfp.RemoveAssociation(c, &computepb.RemoveAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: pol, Name: proto.String("b")}); err == nil {
			_ = op.Wait(c)
		}
		if op, err := gfp.Delete(c, &computepb.DeleteNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: pol}); err == nil {
			_ = op.Wait(c)
		}
	})
	l4 := []*computepb.FirewallPolicyRuleMatcherLayer4Config{{IpProtocol: proto.String("tcp"), Ports: []string{"80"}}}
	wait("the VPC_NETWORKS rule")(gfp.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: pol,
		FirewallPolicyRuleResource: &computepb.FirewallPolicyRule{Priority: proto.Int32(100), Direction: proto.String("INGRESS"), Action: proto.String("allow"),
			Match: &computepb.FirewallPolicyRuleMatcher{SrcIpRanges: []string{"10.120.0.0/12"}, SrcNetworkContext: proto.String("VPC_NETWORKS"),
				SrcNetworks: []string{nets["a"]}, Layer4Configs: l4}}}))
	wait("the deny rule")(gfp.AddRule(ctx, &computepb.AddRuleNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: pol,
		FirewallPolicyRuleResource: &computepb.FirewallPolicyRule{Priority: proto.Int32(200), Direction: proto.String("INGRESS"), Action: proto.String("deny"),
			Match: &computepb.FirewallPolicyRuleMatcher{SrcIpRanges: []string{"0.0.0.0/0"}, Layer4Configs: l4}}}))
	wait("the association")(gfp.AddAssociation(ctx, &computepb.AddAssociationNetworkFirewallPolicyRequest{Project: p, FirewallPolicy: pol,
		FirewallPolicyAssociationResource: &computepb.FirewallPolicyAssociation{Name: proto.String("b"), AttachmentTarget: proto.String(nets["b"])}}))
	// The VPC firewall rule is evaluated first (the default enforcement
	// order): drop it, so the policy decides.
	wait("drop b's VPC rule")(fws.Delete(ctx, &computepb.DeleteFirewallRequest{Project: p, Firewall: "tb-" + sfx + "-80"}))
	reach("a, a spoke of b's hub, is in b's VPC_NETWORKS context", vm("a", ""), vm("b", ""))
	// b2's VM is b's own network: not VPC_NETWORKS [a], so denied.
	vms.eventually("b's own VM is not in VPC_NETWORKS [a]", vm("b", "2"), curl(vm("b", "")), "UNREACHABLE")

	// a leaves the hub: b is cut off from it.
	dop, err := c.hub.DeleteSpoke(ctx, &ncpb.DeleteSpokeRequest{Name: g + "/spokes/ta-" + sfx})
	if err == nil {
		err = dop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("DeleteSpoke: %v", err)
	}
	vms.eventually("a out of the hub", vm("a", ""), curl(vm("b", "")), "UNREACHABLE")
}

// covers: google.cloud.networkconnectivity.v1.HubService/CreateSpoke, google.cloud.networkconnectivity.v1.HubService/GetSpoke, google.cloud.networkconnectivity.v1.HubService/ListRoutes, compute.vpnTunnels.insert, compute.routers.patch
//
// TestNCCHybridSpokeOverHAVPN2400 (#2400), as
// network-connectivity-center/how-to/creating-hybrid-spokes (re-read
// 2026-12-02) sets one up: an HA VPN tunnel to an on-premises site in a
// routing VPC network, a VPN tunnel spoke of a mesh hub importing
// ALL_IPV4_RANGES, and a VPC spoke of the same hub, another network,
// with no VPN of its own. The site's prefix the Cloud Router learned is
// in the hub's route table as a dynamic route through the tunnel; the
// Cloud Router advertises the VPC spoke's subnet to the site; and the VPC
// spoke's VM and the site's host reach each other through the tunnel.
func TestNCCHybridSpokeOverHAVPN2400(t *testing.T) {
	h := New(t)
	c := newNCCClients(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	t.Cleanup(cancel)
	public := []string{"198.51.100.97"}
	const lan, spokeCIDR = "192.168.97.0/24", "10.97.2.0/24"
	l := newOnPremLab(ctx, t, h, "ct-nh", "10.97.1.0/24", 64530, public)
	p, sfx := l.p, l.sfx
	g, r := "projects/"+p+"/locations/global", "projects/"+p+"/locations/"+l.region
	hub := nccHub(ctx, t, c.hub, p, "hh-"+sfx, &ncpb.Hub{})
	spokeNet := nccNet(ctx, t, h, p, "ct-nhs-"+sfx, [2]string{"ct-nhs-" + sfx, spokeCIDR})
	spokeFW := "ct-nhs-" + sfx + "-lan"
	l.wait(l.fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: &computepb.Firewall{
		Name: proto.String(spokeFW), Network: proto.String(spokeNet), SourceRanges: []string{lan},
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"80"}}}}}))
	t.Cleanup(func() {
		if op, err := l.fws.Delete(context.Background(), &computepb.DeleteFirewallRequest{Project: p, Firewall: spokeFW}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	v := newVPCVMs(ctx, t, h, "us-central1-a")
	vm := "ct-nhvm-" + sfx
	ips := v.make(map[string]*computepb.NetworkInterface{vm: {Network: proto.String(spokeNet),
		Subnetwork: proto.String("regions/" + l.region + "/subnetworks/ct-nhs-" + sfx)}})

	l.site = map[string]any{"name": "ct-nh-" + sfx, "interfaces": public, "network": lan, "asn": 65097,
		"tunnels": []map[string]any{{"name": "t0", "peerIp": l.ifIPs[0], "sharedSecret": "nh-secret",
			"insideIp": "169.254.97.2/30", "bgpPeerIp": "169.254.97.1", "bgpPeerAsn": 64530}},
		"hosts": []map[string]any{{"name": "web", "ip": "192.168.97.10", "command": onPremWeb}}}
	st := l.startSite()
	tn := l.network + "-0"
	l.tunnel(tn, 0, "nh-secret", nil)
	l.waitTunnel(tn, "ESTABLISHED", 4*time.Minute)
	l.bgp([]string{tn}, []string{"169.254.97"}, 65097)
	l.waitSite("the site learns the routing network", 3*time.Minute, func(st siteStatus) bool {
		return len(st.Tunnels) == 1 && st.Tunnels[0].BGP == "ESTABLISHED" && len(st.Tunnels[0].Learned) >= 1
	})

	// The spokes.
	nccSpoke(ctx, t, c.hub, g, "hv-"+sfx, &ncpb.Spoke{Hub: hub, LinkedVpcNetwork: &ncpb.LinkedVpcNetwork{Uri: spokeNet}})
	vpn := nccSpoke(ctx, t, c.hub, r, "ht-"+sfx, &ncpb.Spoke{Hub: hub, LinkedVpnTunnels: &ncpb.LinkedVpnTunnels{
		Uris: []string{l.regional("vpnTunnels", tn)}, IncludeImportRanges: []string{"ALL_IPV4_RANGES"}}})
	if vpn.GetSpokeType() != ncpb.SpokeType_VPN_TUNNEL || vpn.GetLinkedVpnTunnels().GetVpcNetwork() != l.netRel() || vpn.GetState() != ncpb.State_ACTIVE {
		t.Fatalf("the VPN spoke: %v", vpn)
	}
	// The site's prefix in the hub's table, through the tunnel.
	deadline := time.Now().Add(2 * time.Minute)
	for {
		rt := nccRoutes(ctx, t, c.hub, hub+"/routeTables/default")[lan]
		if rt != nil && rt.GetType() == ncpb.RouteType_DYNAMIC_ROUTE && strings.HasSuffix(rt.GetNextHopVpnTunnel().GetUri(), "/vpnTunnels/"+tn) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no dynamic route to %s in the hub's table: %v", lan, nccRoutes(ctx, t, c.hub, hub+"/routeTables/default"))
		}
		time.Sleep(3 * time.Second)
	}
	// The VPC spoke's subnet is advertised to the site.
	st = l.waitSite("the site learns the VPC spoke's subnet", 2*time.Minute, func(st siteStatus) bool {
		for _, x := range st.Tunnels[0].Learned {
			if x == spokeCIDR {
				return true
			}
		}
		return false
	})
	v.eventually("the VPC spoke's VM reaches the site's host", vm, "curl -s -m 5 http://192.168.97.10/", "ONPREM-web")
	l.hostEventually(st, "the site's host reaches the VPC spoke's VM", "web", "curl -s -m 5 http://"+ips[vm]+"/", "VM-"+vm)
}
