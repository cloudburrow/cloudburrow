//go:build compat

package compat

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	pb "cloud.google.com/go/cloudquotas/apiv1/cloudquotaspb"
	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	ncpb "cloud.google.com/go/networkconnectivity/apiv1/networkconnectivitypb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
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

// covers: google.cloud.networkconnectivity.v1.PolicyBasedRoutingService/CreatePolicyBasedRoute, compute.regionBackendServices.patch
//
// TestNCCPolicyBasedRoutesHashPerRoute2425 (#2425), the official Go
// clients: one VM with two policy-based routes, each through its own
// internal passthrough Network Load Balancer over the same two
// IP-forwarding backends. The first (priority 100, 10.199.0.0/16)
// has session affinity NONE, the second (priority 200,
// 10.198.0.0/16) CLIENT_IP. As load-balancing/docs/internal's traffic
// distribution has it, each load balancer hashes on its own fields: the
// client's connections to the first reach both backends, and to the
// second all reach one.
func TestNCCPolicyBasedRoutesHashPerRoute2425(t *testing.T) {
	h := New(t)
	c := newNCCClients(t, h)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	sfx := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	wait := vpnWait(ctx, t)
	name := "ph-" + sfx
	net := nccNet(ctx, t, h, p, name, [2]string{name, "10.132.0.0/24"})
	fws, _ := computeapi.NewFirewallsRESTClient(ctx, opts...)
	for fw, src := range map[string][]string{name + "-in": {"10.132.0.0/24"}, name + "-hc": {"35.191.0.0/16", "130.211.0.0/22"}} {
		wait(fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: &computepb.Firewall{
			Name: proto.String(fw), Network: proto.String(net), SourceRanges: src,
			Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"80"}}}}}))
		fw := fw
		t.Cleanup(func() {
			if op, err := fws.Delete(context.Background(), &computepb.DeleteFirewallRequest{Project: p, Firewall: fw}); err == nil {
				_ = op.Wait(context.Background())
			}
		})
	}
	vms := newVPCVMs(ctx, t, h, zone)
	be1, be2, cli := "phbe1-"+sfx, "phbe2-"+sfx, "phcli-"+sfx
	vms.forward = map[string]bool{be1: true, be2: true}
	nic := func() *computepb.NetworkInterface {
		return &computepb.NetworkInterface{Network: proto.String(net), Subnetwork: proto.String("regions/" + region + "/subnetworks/" + name)}
	}
	vms.make(map[string]*computepb.NetworkInterface{be1: nic(), be2: nic(), cli: nic()})
	for _, be := range []string{be1, be2} {
		vms.run(be, "sudo ip addr add 10.199.0.1/32 dev lo; sudo ip addr add 10.198.0.1/32 dev lo")
	}
	igs, _ := computeapi.NewInstanceGroupsRESTClient(ctx, opts...)
	wait(igs.Insert(ctx, &computepb.InsertInstanceGroupRequest{Project: p, Zone: zone, InstanceGroupResource: &computepb.InstanceGroup{
		Name: proto.String(name), Network: proto.String(net)}}))
	t.Cleanup(func() {
		if op, err := igs.Delete(context.Background(), &computepb.DeleteInstanceGroupRequest{Project: p, Zone: zone, InstanceGroup: name}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	wait(igs.AddInstances(ctx, &computepb.AddInstancesInstanceGroupRequest{Project: p, Zone: zone, InstanceGroup: name,
		InstanceGroupsAddInstancesRequestResource: &computepb.InstanceGroupsAddInstancesRequest{Instances: []*computepb.InstanceReference{
			{Instance: proto.String("zones/" + zone + "/instances/" + be1)}, {Instance: proto.String("zones/" + zone + "/instances/" + be2)}}}}))
	group := "projects/" + p + "/zones/" + zone + "/instanceGroups/" + name
	frs, _ := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	bss, _ := computeapi.NewRegionBackendServicesRESTClient(ctx, opts...)
	g := "projects/" + p + "/locations/global"
	for i, lb := range []struct{ name, dst, affinity string }{{name + "-a", "10.199.0.0/16", "NONE"}, {name + "-b", "10.198.0.0/16", "CLIENT_IP"}} {
		internalLB(ctx, t, opts, p, region, net, "regions/"+region+"/subnetworks/"+name, lb.name, group, 80)
		wait(bss.Patch(ctx, &computepb.PatchRegionBackendServiceRequest{Project: p, Region: region, BackendService: lb.name,
			BackendServiceResource: &computepb.BackendService{SessionAffinity: proto.String(lb.affinity)}}))
		fr, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: lb.name})
		if err != nil {
			t.Fatal(err)
		}
		op, err := c.pbr.CreatePolicyBasedRoute(ctx, &ncpb.CreatePolicyBasedRouteRequest{Parent: g, PolicyBasedRouteId: lb.name,
			PolicyBasedRoute: &ncpb.PolicyBasedRoute{Network: net, Priority: int32(100 * (i + 1)),
				Target:  &ncpb.PolicyBasedRoute_VirtualMachine_{VirtualMachine: &ncpb.PolicyBasedRoute_VirtualMachine{Tags: []string{"pbr"}}},
				NextHop: &ncpb.PolicyBasedRoute_NextHopIlbIp{NextHopIlbIp: fr.GetIPAddress()},
				Filter:  &ncpb.PolicyBasedRoute_Filter{ProtocolVersion: ncpb.PolicyBasedRoute_Filter_IPV4, DestRange: lb.dst}}})
		if err == nil {
			_, err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("CreatePolicyBasedRoute %s: %v", lb.name, err)
		}
		id := lb.name
		t.Cleanup(func() {
			if op, err := c.pbr.DeletePolicyBasedRoute(context.Background(), &ncpb.DeletePolicyBasedRouteRequest{Name: g + "/policyBasedRoutes/" + id}); err == nil {
				_ = op.Wait(context.Background())
			}
		})
	}
	insts, _ := computeapi.NewInstancesRESTClient(ctx, opts...)
	in, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: zone, Instance: cli})
	if err != nil {
		t.Fatal(err)
	}
	wait(insts.SetTags(ctx, &computepb.SetTagsInstanceRequest{Project: p, Zone: zone, Instance: cli,
		TagsResource: &computepb.Tags{Items: []string{"pbr"}, Fingerprint: in.GetTags().Fingerprint}}))

	vmRE := regexp.MustCompile(`VM-[a-z0-9-]+`)
	seen := func(ip string) map[string]int {
		out := map[string]int{}
		cmd := `for i in $(seq 1 24); do curl -s -m 3 http://` + ip + `/ || echo UNREACHABLE; echo; done`
		for _, m := range vmRE.FindAllString(vms.run(cli, cmd), -1) {
			out[m]++
		}
		return out
	}
	deadline := time.Now().Add(4 * time.Minute)
	for {
		a, b := seen("10.199.0.1"), seen("10.198.0.1")
		if a["VM-"+be1] > 0 && a["VM-"+be2] > 0 && len(b) == 1 && b["VM-"+be1]+b["VM-"+be2] == 24 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("NONE's route reached %v, CLIENT_IP's %v; the client's rules:\n%s", a, b,
				vms.run(cli, "ip rule; sudo nft list table ip cloudburrow-pbr"))
		}
		time.Sleep(3 * time.Second)
	}
}

// covers: google.cloud.networkconnectivity.v1.HubService/CreateSpoke, google.api.cloudquotas.v1.CloudQuotas/UpdateQuotaPreference
//
// TestNCCRouteQuotas2425 (#2425), the official Go clients, against
// network-connectivity-center/quotas (re-read 2026-12-03): once a Cloud
// Quotas preference sets the hub's project's subnet routes per hub route
// table (routes_per_route_table) to 0, a VPC spoke whose network has a
// subnet is refused RESOURCE_EXHAUSTED with Google's quota message; with
// the quota raised, it is made.
func TestNCCRouteQuotas2425(t *testing.T) {
	h := New(t)
	c := newNCCClients(t, h)
	// Cloud Quotas, on Resource Manager's port, as the served shard's
	// LOGGING_RESOURCEMANAGER: RESOURCEMANAGER alone is exported only where
	// Compute Engine is not, so this ran in no shard (main CI 47605371460).
	shardEndpoint(h, envLoggingResourceManager, EnvResourceManager) // skips without it
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	sfx := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	hub := nccHub(ctx, t, c.hub, p, "rq-"+sfx, &ncpb.Hub{})
	net := nccNet(ctx, t, h, p, "rq-"+sfx, [2]string{"rq-" + sfx, "10.133.0.0/24"})
	cq, _ := cloudQuotasClients(t, h)
	parent := "projects/" + p + "/locations/global"
	set := func(v int64) error {
		_, err := cq["grpc"].UpdateQuotaPreference(ctx, &pb.UpdateQuotaPreferenceRequest{AllowMissing: true,
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"quota_config.preferred_value"}},
			QuotaPreference: &pb.QuotaPreference{Name: parent + "/quotaPreferences/ncc-routes", Service: "networkconnectivity.googleapis.com",
				QuotaId: "ROUTES-per-route-table", QuotaConfig: &pb.QuotaConfig{PreferredValue: v}, Justification: "compat", ContactEmail: "dev@example.com"},
			IgnoreSafetyChecks: []pb.QuotaSafetyCheck{pb.QuotaSafetyCheck_QUOTA_DECREASE_BELOW_USAGE, pb.QuotaSafetyCheck_QUOTA_DECREASE_PERCENTAGE_TOO_HIGH}})
		return err
	}
	if err := set(0); err != nil {
		t.Fatalf("routes preference: %v", err)
	}
	t.Cleanup(func() { _ = set(1 << 40) })
	sp := &ncpb.Spoke{Hub: hub, LinkedVpcNetwork: &ncpb.LinkedVpcNetwork{Uri: net}}
	_, err := c.hub.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: parent, SpokeId: "rq-" + sfx, Spoke: sp})
	if status.Code(err) != codes.ResourceExhausted ||
		!strings.Contains(err.Error(), "Quota exceeded for quota metric 'Subnet routes per hub route table' and limit 'Subnet routes per hub route table' of service 'networkconnectivity.googleapis.com'") {
		t.Fatalf("a VPC spoke past the routes quota: %v", err)
	}
	if err := set(1 << 40); err != nil {
		t.Fatal(err)
	}
	nccSpoke(ctx, t, c.hub, parent, "rq-"+sfx, sp)
}

// covers: google.cloud.networkconnectivity.v1.InternalRangeService/CreateInternalRange
//
// TestNCCInternalRangeSmallestFitting2425 (#2425), the official Go
// client: InternalRange.AllocationStrategy FIRST_SMALLEST_FITTING, "the
// smallest but fitting available range". In 10.140.0.0/22, with
// 10.140.0.0/24 and 10.140.2.0/25 reserved, a /26 is taken from the free
// /25 (10.140.2.128/26), not the free /24 FIRST_AVAILABLE takes from
// (10.140.1.0/26).
func TestNCCInternalRangeSmallestFitting2425(t *testing.T) {
	h := New(t)
	c := newNCCClients(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	sfx := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	net := nccNet(ctx, t, h, p, "sf-"+sfx)
	g := "projects/" + p + "/locations/global"
	create := func(id string, r *ncpb.InternalRange) *ncpb.InternalRange {
		t.Helper()
		r.Network = net
		op, err := c.ranges.CreateInternalRange(ctx, &ncpb.CreateInternalRangeRequest{Parent: g, InternalRangeId: id, InternalRange: r})
		var out *ncpb.InternalRange
		if err == nil {
			out, err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("CreateInternalRange %s: %v", id, err)
		}
		t.Cleanup(func() {
			if op, err := c.ranges.DeleteInternalRange(context.Background(), &ncpb.DeleteInternalRangeRequest{Name: out.GetName()}); err == nil {
				_ = op.Wait(context.Background())
			}
		})
		return out
	}
	create("sf1-"+sfx, &ncpb.InternalRange{IpCidrRange: "10.140.0.0/24"})
	create("sf2-"+sfx, &ncpb.InternalRange{IpCidrRange: "10.140.2.0/25"})
	got := create("sf3-"+sfx, &ncpb.InternalRange{PrefixLength: 26, TargetCidrRange: []string{"10.140.0.0/22"},
		AllocationOptions: &ncpb.InternalRange_AllocationOptions{AllocationStrategy: ncpb.InternalRange_FIRST_SMALLEST_FITTING}})
	if got.GetIpCidrRange() != "10.140.2.128/26" {
		t.Fatalf("FIRST_SMALLEST_FITTING took %s, want 10.140.2.128/26", got.GetIpCidrRange())
	}
	first := create("sf4-"+sfx, &ncpb.InternalRange{PrefixLength: 26, TargetCidrRange: []string{"10.140.0.0/22"},
		AllocationOptions: &ncpb.InternalRange_AllocationOptions{AllocationStrategy: ncpb.InternalRange_FIRST_AVAILABLE}})
	if first.GetIpCidrRange() != "10.140.1.0/26" {
		t.Fatalf("FIRST_AVAILABLE took %s, want 10.140.1.0/26", first.GetIpCidrRange())
	}
}
