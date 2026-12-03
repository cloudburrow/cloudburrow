//go:build compat

package compat

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/protobuf/proto"
)

// covers: google.cloud.networkconnectivity.v1.PolicyBasedRoutingService/CreatePolicyBasedRoute, google.cloud.networkconnectivity.v1.PolicyBasedRoutingService/DeletePolicyBasedRoute, compute.interconnectAttachments.insert, compute.interconnectAttachments.patch
//
// TestNCCPolicyBasedRouteFromAVLANAttachment2425 (#2425), the official Go
// clients, as vpc/docs/policy-based-routes applies a route to "traffic
// entering a VPC network through VLAN attachments for Cloud Interconnect
// in a region" (interconnectAttachment.region): an on-premises site
// reaches the VPC over a Partner Interconnect VLAN attachment (activated
// as #2383's test does), the Cloud Router advertising 10.199.0.0/16, a
// range no subnet holds that two IP-forwarding backends of an internal
// passthrough Network Load Balancer answer on lo. A route scoped to
// another region's attachments leaves the site's traffic unrouted; one
// scoped to us-central1's sends the site's connections to both backends
// (session affinity NONE); and once it is deleted the range is not
// reached.
func TestNCCPolicyBasedRouteFromAVLANAttachment2425(t *testing.T) {
	h := New(t)
	c := newNCCClients(t, h)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	l := &onPremLab{t: t, ctx: ctx, control: h.Endpoint(EnvControl), p: h.Project(), region: "us-central1",
		sfx: fmt.Sprintf("%d", time.Now().UnixNano()%1e6), cidr: "10.94.1.0/24", wait: vpnWait(ctx, t)}
	l.network = "pba-" + l.sfx
	const lan, zone = "192.168.94.0/24", "us-central1-a"
	p := l.p
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	l.fws, _ = computeapi.NewFirewallsRESTClient(ctx, opts...)
	l.routers, _ = computeapi.NewRoutersRESTClient(ctx, opts...)
	atts, _ := computeapi.NewInterconnectAttachmentsRESTClient(ctx, opts...)
	var cleanups []func(context.Context)
	t.Cleanup(func() {
		c := context.Background()
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i](c)
		}
	})
	later := func(f func(c context.Context) (*computeapi.Operation, error)) {
		cleanups = append(cleanups, func(c context.Context) {
			if op, err := f(c); err == nil {
				_ = op.Wait(c)
			}
		})
	}
	l.wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(l.network), AutoCreateSubnetworks: proto.Bool(false)}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: l.network})
	})
	l.wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: l.region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(l.network), Network: proto.String(l.netRel()), IpCidrRange: proto.String(l.cidr)}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: l.region, Subnetwork: l.network})
	})
	// Partner Interconnect's Cloud Router (ASN 16550) advertises the
	// subnet and the load balancer's range.
	l.wait(l.routers.Insert(ctx, &computepb.InsertRouterRequest{Project: p, Region: l.region, RouterResource: &computepb.Router{
		Name: proto.String(l.network), Network: proto.String(l.netRel()), Bgp: &computepb.RouterBgp{Asn: proto.Uint32(16550),
			AdvertiseMode: proto.String("CUSTOM"), AdvertisedGroups: []string{"ALL_SUBNETS"},
			AdvertisedIpRanges: []*computepb.RouterAdvertisedIpRange{{Range: proto.String("10.199.0.0/16")}}}}}))
	later(func(c context.Context) (*computeapi.Operation, error) {
		return l.routers.Delete(c, &computepb.DeleteRouterRequest{Project: p, Region: l.region, Router: l.network})
	})
	for fw, src := range map[string][]string{l.network + "-in": {lan, l.cidr}, l.network + "-hc": {"35.191.0.0/16", "130.211.0.0/22"}} {
		l.wait(l.fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: &computepb.Firewall{
			Name: proto.String(fw), Network: proto.String(l.netRel()), SourceRanges: src,
			Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"80"}}}}}))
		fw := fw
		later(func(c context.Context) (*computeapi.Operation, error) {
			return l.fws.Delete(c, &computepb.DeleteFirewallRequest{Project: p, Firewall: fw})
		})
	}

	// The Partner attachment, completed by the provider and activated.
	par := l.network + "-par"
	l.wait(atts.Insert(ctx, &computepb.InsertInterconnectAttachmentRequest{Project: p, Region: l.region, InterconnectAttachmentResource: &computepb.InterconnectAttachment{
		Name: proto.String(par), Router: proto.String(l.regional("routers", l.network)), Type: proto.String("PARTNER"),
		EdgeAvailabilityDomain: proto.String("AVAILABILITY_DOMAIN_1")}}))
	for _, n := range []string{par + "-prov", par} {
		n := n
		later(func(c context.Context) (*computeapi.Operation, error) {
			return atts.Delete(c, &computepb.DeleteInterconnectAttachmentRequest{Project: p, Region: l.region, InterconnectAttachment: n})
		})
	}
	getAtt := func(n string) *computepb.InterconnectAttachment {
		t.Helper()
		a, err := atts.Get(ctx, &computepb.GetInterconnectAttachmentRequest{Project: p, Region: l.region, InterconnectAttachment: n})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	pa := getAtt(par)
	l.wait(atts.Insert(ctx, &computepb.InsertInterconnectAttachmentRequest{Project: p, Region: l.region, InterconnectAttachmentResource: &computepb.InterconnectAttachment{
		Name: proto.String(par + "-prov"), Type: proto.String("PARTNER_PROVIDER"), PairingKey: proto.String(pa.GetPairingKey()),
		Bandwidth: proto.String("BPS_1G"), PartnerAsn: proto.Int64(65100),
		PartnerMetadata: &computepb.InterconnectAttachmentPartnerMetadata{PartnerName: proto.String("Compat provider"),
			InterconnectName: proto.String("compat-1"), PortalUrl: proto.String("https://provider.invalid/")}}}))
	l.wait(atts.Patch(ctx, &computepb.PatchInterconnectAttachmentRequest{Project: p, Region: l.region, InterconnectAttachment: par,
		InterconnectAttachmentResource: &computepb.InterconnectAttachment{AdminEnabled: proto.Bool(true)}}))
	if pa = getAtt(par); pa.GetState() != "ACTIVE" {
		t.Fatalf("the Partner attachment: %v", pa)
	}

	// Two backends behind an internal passthrough load balancer, each
	// answering 10.199.0.1 on lo.
	vms := newVPCVMs(ctx, t, h, zone)
	be1, be2 := "pbabe1-"+l.sfx, "pbabe2-"+l.sfx
	vms.forward = map[string]bool{be1: true, be2: true}
	nic := func() *computepb.NetworkInterface {
		return &computepb.NetworkInterface{Network: proto.String(l.netRel()), Subnetwork: proto.String(l.regional("subnetworks", l.network))}
	}
	ips := vms.make(map[string]*computepb.NetworkInterface{be1: nic(), be2: nic()})
	for _, be := range []string{be1, be2} {
		vms.run(be, "sudo ip addr add 10.199.0.1/32 dev lo")
	}
	igs, _ := computeapi.NewInstanceGroupsRESTClient(ctx, opts...)
	l.wait(igs.Insert(ctx, &computepb.InsertInstanceGroupRequest{Project: p, Zone: zone, InstanceGroupResource: &computepb.InstanceGroup{
		Name: proto.String(l.network), Network: proto.String(l.netRel())}}))
	t.Cleanup(func() {
		if op, err := igs.Delete(context.Background(), &computepb.DeleteInstanceGroupRequest{Project: p, Zone: zone, InstanceGroup: l.network}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	l.wait(igs.AddInstances(ctx, &computepb.AddInstancesInstanceGroupRequest{Project: p, Zone: zone, InstanceGroup: l.network,
		InstanceGroupsAddInstancesRequestResource: &computepb.InstanceGroupsAddInstancesRequest{Instances: []*computepb.InstanceReference{
			{Instance: proto.String("zones/" + zone + "/instances/" + be1)}, {Instance: proto.String("zones/" + zone + "/instances/" + be2)}}}}))
	internalLB(ctx, t, opts, p, l.region, l.netRel(), l.regional("subnetworks", l.network), l.network,
		"projects/"+p+"/zones/"+zone+"/instanceGroups/"+l.network, 80)
	frs, _ := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	fr, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: l.region, ForwardingRule: l.network})
	if err != nil {
		t.Fatal(err)
	}

	// The site, over the attachment.
	cr, _, _ := strings.Cut(pa.GetCloudRouterIpAddress(), "/")
	l.site = map[string]any{"name": "pba-" + l.sfx, "network": lan, "asn": 65094,
		"attachments": []map[string]any{{"name": "par", "attachment": l.regional("interconnectAttachments", par), "vlan": pa.GetVlanTag8021Q(),
			"insideIp": pa.GetCustomerRouterIpAddress(), "cloudRouterIp": cr, "bgpPeerAsn": 16550, "localAsn": 65100}},
		"hosts": []map[string]any{{"name": "web", "ip": "192.168.94.10", "command": onPremWeb}}}
	st := l.startSite()
	l.waitAttachments("the attachment's session", 5*time.Minute, func(s siteAttachments) bool {
		return len(s.Attachments) == 1 && s.Attachments[0].BGP == "ESTABLISHED" && strings.Contains(strings.Join(s.Attachments[0].Learned, " "), "10.199.0.0/16")
	})
	l.hostEventually(st, "the site reaches a backend", "web", "curl -s -m 5 http://"+ips[be1]+"/ || true", "VM-"+be1)

	// 24 connections from the site's host, each from its own source port.
	const many = `for i in $(seq 1 24); do curl -s -m 3 http://10.199.0.1/ || echo UNREACHABLE; echo; done`
	vmRE := regexp.MustCompile(`VM-[a-z0-9-]+`)
	seen := func() map[string]int {
		out, _ := l.host(st, "web", many)
		m := map[string]int{}
		for _, s := range vmRE.FindAllString(out, -1) {
			m[s]++
		}
		return m
	}
	until := func(what string, ok func(map[string]int) bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Minute)
		for {
			got := seen()
			if ok(got) {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: the site reached %v; the site: %s", what, got, l.siteJSON())
			}
			time.Sleep(3 * time.Second)
		}
	}
	route := func(id, region string) func() {
		t.Helper()
		g := "projects/" + p + "/locations/global"
		op, err := c.pbr.CreatePolicyBasedRoute(ctx, &ncpb.CreatePolicyBasedRouteRequest{Parent: g, PolicyBasedRouteId: id,
			PolicyBasedRoute: &ncpb.PolicyBasedRoute{Network: l.netRel(), Priority: 100,
				Target:  &ncpb.PolicyBasedRoute_InterconnectAttachment_{InterconnectAttachment: &ncpb.PolicyBasedRoute_InterconnectAttachment{Region: region}},
				NextHop: &ncpb.PolicyBasedRoute_NextHopIlbIp{NextHopIlbIp: fr.GetIPAddress()},
				Filter:  &ncpb.PolicyBasedRoute_Filter{ProtocolVersion: ncpb.PolicyBasedRoute_Filter_IPV4, DestRange: "10.199.0.0/16"}}})
		if err == nil {
			_, err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("CreatePolicyBasedRoute %s: %v", region, err)
		}
		done := false
		del := func() {
			if done {
				return
			}
			done = true
			op, err := c.pbr.DeletePolicyBasedRoute(context.Background(), &ncpb.DeletePolicyBasedRouteRequest{Name: g + "/policyBasedRoutes/" + id})
			if err == nil {
				err = op.Wait(context.Background())
			}
			if err != nil {
				t.Errorf("DeletePolicyBasedRoute %s: %v", id, err)
			}
		}
		t.Cleanup(del)
		return del
	}

	// Another region's attachments only: the site's traffic for the range
	// has no route in the VPC.
	east := route(l.network+"-east", "us-east1")
	l.hostEventually(st, "a us-east1 route leaves us-central1's attachment alone", "web",
		"curl -s -m 3 http://10.199.0.1/ || echo UNREACHABLE", "UNREACHABLE")
	east()

	// us-central1's attachments: both backends, by the 5-tuple hash.
	central := route(l.network+"-central", "us-central1")
	until("both backends from the site", func(m map[string]int) bool { return m["VM-"+be1] > 0 && m["VM-"+be2] > 0 })
	central()
	l.hostEventually(st, "the route deleted", "web", "curl -s -m 3 http://10.199.0.1/ || echo UNREACHABLE", "UNREACHABLE")
}
