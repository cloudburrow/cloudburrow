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

// covers: google.cloud.networkconnectivity.v1.HubService/CreateHub, google.cloud.networkconnectivity.v1.HubService/CreateSpoke, google.api.cloudquotas.v1.CloudQuotas/UpdateQuotaPreference
//
// TestNCCLimitsAndQuotas2400 (#2400 round 2), the official Go clients,
// against network-connectivity-center/quotas (re-read 2026-12-03): a
// hybrid spoke linking more than 8 VPN tunnels is refused (a system
// limit), and once a Cloud Quotas preference sets the project's hubs
// quota to the hubs it has, the next hub is refused RESOURCE_EXHAUSTED
// with Google's quota message.
func TestNCCLimitsAndQuotas2400(t *testing.T) {
	h := New(t)
	c := newNCCClients(t, h)
	// Cloud Quotas, on Resource Manager's port, as the served shard's
	// LOGGING_RESOURCEMANAGER: RESOURCEMANAGER alone is exported only where
	// Compute Engine is not, so this ran in no shard (main CI 47605371460).
	shardEndpoint(h, envLoggingResourceManager, EnvResourceManager) // skips without it
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	sfx := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
	hub := nccHub(ctx, t, c.hub, p, "ql-"+sfx, &ncpb.Hub{})

	var tunnels []string
	for i := range 9 {
		tunnels = append(tunnels, fmt.Sprintf("projects/%s/regions/us-central1/vpnTunnels/none-%d", p, i))
	}
	_, err := c.hub.CreateSpoke(ctx, &ncpb.CreateSpokeRequest{Parent: "projects/" + p + "/locations/us-central1", SpokeId: "t9-" + sfx,
		Spoke: &ncpb.Spoke{Hub: hub, LinkedVpnTunnels: &ncpb.LinkedVpnTunnels{Uris: tunnels}}})
	if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "at most 8") {
		t.Fatalf("a spoke of 9 VPN tunnels: %v", err)
	}

	n := 0
	it := c.hub.ListHubs(ctx, &ncpb.ListHubsRequest{Parent: "projects/" + p + "/locations/global"})
	for {
		if _, err := it.Next(); err != nil {
			break
		}
		n++
	}
	cq, _ := cloudQuotasClients(t, h)
	parent := "projects/" + p + "/locations/global"
	set := func(v int64) error {
		_, err := cq["grpc"].UpdateQuotaPreference(ctx, &pb.UpdateQuotaPreferenceRequest{AllowMissing: true,
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"quota_config.preferred_value"}},
			QuotaPreference: &pb.QuotaPreference{Name: parent + "/quotaPreferences/ncc-hubs", Service: "networkconnectivity.googleapis.com",
				QuotaId: "HUBS-per-project", QuotaConfig: &pb.QuotaConfig{PreferredValue: v}, Justification: "compat", ContactEmail: "dev@example.com"},
			IgnoreSafetyChecks: []pb.QuotaSafetyCheck{pb.QuotaSafetyCheck_QUOTA_DECREASE_BELOW_USAGE, pb.QuotaSafetyCheck_QUOTA_DECREASE_PERCENTAGE_TOO_HIGH}})
		return err
	}
	if err := set(int64(n)); err != nil {
		t.Fatalf("hubs preference: %v", err)
	}
	t.Cleanup(func() { _ = set(1 << 40) })
	_, err = c.hub.CreateHub(ctx, &ncpb.CreateHubRequest{Parent: parent, HubId: "ql2-" + sfx, Hub: &ncpb.Hub{}})
	if status.Code(err) != codes.ResourceExhausted ||
		!strings.Contains(err.Error(), "Quota exceeded for quota metric 'Hubs' and limit 'Hubs per project' of service 'networkconnectivity.googleapis.com'") {
		t.Fatalf("a hub past the quota: %v", err)
	}
	if err := set(1 << 40); err != nil {
		t.Fatal(err)
	}
	nccHub(ctx, t, c.hub, p, "ql3-"+sfx, &ncpb.Hub{})
}

// covers: google.cloud.networkconnectivity.v1.PolicyBasedRoutingService/CreatePolicyBasedRoute, google.cloud.networkconnectivity.v1.PolicyBasedRoutingService/DeletePolicyBasedRoute, compute.regionBackendServices.patch
//
// TestNCCPolicyBasedRouteThroughBackends2400 (#2400 round 2), the
// official Go clients, as vpc/docs/policy-based-routes sets one up: two
// backend VMs with IP forwarding behind an internal passthrough Network
// Load Balancer, and a policy-based route sending a tagged client VM's
// traffic for 10.199.0.0/16 (a range no subnet holds; each backend
// answers it on lo) to the load balancer. The client's connections reach
// both backends (a 5-tuple hash, session affinity NONE); with
// CLIENT_IP, every connection reaches one backend; with a backend's
// server stopped, its health check fails and the other takes all of
// them; an untagged VM is not routed; and once the route is deleted the
// range is not reached.
func TestNCCPolicyBasedRouteThroughBackends2400(t *testing.T) {
	h := New(t)
	c := newNCCClients(t, h)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	sfx := fmt.Sprintf("%d", time.Now().UnixNano()%1e6)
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
	name := "pb-" + sfx
	net := nccNet(ctx, t, h, p, name, [2]string{name, "10.131.0.0/24"})
	fws, _ := computeapi.NewFirewallsRESTClient(ctx, opts...)
	for fw, src := range map[string][]string{name + "-in": {"10.131.0.0/24"}, name + "-hc": {"35.191.0.0/16", "130.211.0.0/22"}} {
		wait("firewall " + fw)(fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: &computepb.Firewall{
			Name: proto.String(fw), Network: proto.String(net), SourceRanges: src,
			Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp"), Ports: []string{"80"}}}}}))
		t.Cleanup(func() {
			if op, err := fws.Delete(context.Background(), &computepb.DeleteFirewallRequest{Project: p, Firewall: fw}); err == nil {
				_ = op.Wait(context.Background())
			}
		})
	}
	vms := newVPCVMs(ctx, t, h, zone)
	be1, be2, cli, other := "pbbe1-"+sfx, "pbbe2-"+sfx, "pbcli-"+sfx, "pbother-"+sfx
	vms.forward = map[string]bool{be1: true, be2: true}
	nic := func() *computepb.NetworkInterface {
		return &computepb.NetworkInterface{Network: proto.String(net), Subnetwork: proto.String("regions/" + region + "/subnetworks/" + name)}
	}
	vms.make(map[string]*computepb.NetworkInterface{be1: nic(), be2: nic(), cli: nic(), other: nic()})
	insts, _ := computeapi.NewInstancesRESTClient(ctx, opts...)
	in, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: zone, Instance: cli})
	if err != nil {
		t.Fatal(err)
	}
	wait("the client's tag")(insts.SetTags(ctx, &computepb.SetTagsInstanceRequest{Project: p, Zone: zone, Instance: cli,
		TagsResource: &computepb.Tags{Items: []string{"pbr"}, Fingerprint: in.GetTags().Fingerprint}}))
	for _, be := range []string{be1, be2} {
		vms.run(be, "sudo ip addr add 10.199.0.1/32 dev lo")
	}
	igs, _ := computeapi.NewInstanceGroupsRESTClient(ctx, opts...)
	wait("the group")(igs.Insert(ctx, &computepb.InsertInstanceGroupRequest{Project: p, Zone: zone, InstanceGroupResource: &computepb.InstanceGroup{
		Name: proto.String(name), Network: proto.String(net)}}))
	t.Cleanup(func() {
		if op, err := igs.Delete(context.Background(), &computepb.DeleteInstanceGroupRequest{Project: p, Zone: zone, InstanceGroup: name}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	wait("the group's VMs")(igs.AddInstances(ctx, &computepb.AddInstancesInstanceGroupRequest{Project: p, Zone: zone, InstanceGroup: name,
		InstanceGroupsAddInstancesRequestResource: &computepb.InstanceGroupsAddInstancesRequest{Instances: []*computepb.InstanceReference{
			{Instance: proto.String("zones/" + zone + "/instances/" + be1)}, {Instance: proto.String("zones/" + zone + "/instances/" + be2)}}}}))
	internalLB(ctx, t, opts, p, region, net, "regions/"+region+"/subnetworks/"+name, name, "projects/"+p+"/zones/"+zone+"/instanceGroups/"+name, 80)
	frs, _ := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	fr, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: name})
	if err != nil {
		t.Fatal(err)
	}

	g := "projects/" + p + "/locations/global"
	op, err := c.pbr.CreatePolicyBasedRoute(ctx, &ncpb.CreatePolicyBasedRouteRequest{Parent: g, PolicyBasedRouteId: name,
		PolicyBasedRoute: &ncpb.PolicyBasedRoute{Network: net, Priority: 100,
			Target:  &ncpb.PolicyBasedRoute_VirtualMachine_{VirtualMachine: &ncpb.PolicyBasedRoute_VirtualMachine{Tags: []string{"pbr"}}},
			NextHop: &ncpb.PolicyBasedRoute_NextHopIlbIp{NextHopIlbIp: fr.GetIPAddress()},
			Filter:  &ncpb.PolicyBasedRoute_Filter{ProtocolVersion: ncpb.PolicyBasedRoute_Filter_IPV4, DestRange: "10.199.0.0/16"}}})
	if err == nil {
		_, err = op.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("CreatePolicyBasedRoute: %v", err)
	}
	deleted := false
	t.Cleanup(func() {
		if deleted {
			return
		}
		if op, err := c.pbr.DeletePolicyBasedRoute(context.Background(), &ncpb.DeletePolicyBasedRouteRequest{Name: g + "/policyBasedRoutes/" + name}); err == nil {
			_ = op.Wait(context.Background())
		}
	})

	// 24 connections, each from its own source port.
	const many = `for i in $(seq 1 24); do curl -s -m 3 http://10.199.0.1/ || echo UNREACHABLE; echo; done`
	vmRE := regexp.MustCompile(`VM-[a-z0-9-]+`)
	seen := func() map[string]int {
		out := map[string]int{}
		for _, m := range vmRE.FindAllString(vms.run(cli, many), -1) {
			out[m]++
		}
		return out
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
				t.Fatalf("%s: the client reached %v; its rules:\n%s", what, got, vms.run(cli, "/usr/sbin/ip rule; /usr/sbin/ip route show table all | grep -v local"))
			}
			time.Sleep(3 * time.Second)
		}
	}
	until("both backends by the 5-tuple hash", func(m map[string]int) bool { return m["VM-"+be1] > 0 && m["VM-"+be2] > 0 })
	vms.eventually("an untagged VM is not routed", other, "curl -s -m 3 http://10.199.0.1/ || echo UNREACHABLE", "UNREACHABLE")

	bss, _ := computeapi.NewRegionBackendServicesRESTClient(ctx, opts...)
	wait("CLIENT_IP")(bss.Patch(ctx, &computepb.PatchRegionBackendServiceRequest{Project: p, Region: region, BackendService: name,
		BackendServiceResource: &computepb.BackendService{SessionAffinity: proto.String("CLIENT_IP")}}))
	until("one backend under CLIENT_IP", func(m map[string]int) bool { return len(m) == 1 && m["VM-"+be1]+m["VM-"+be2] == 24 })

	wait("NONE")(bss.Patch(ctx, &computepb.PatchRegionBackendServiceRequest{Project: p, Region: region, BackendService: name,
		BackendServiceResource: &computepb.BackendService{SessionAffinity: proto.String("NONE")}}))
	vms.run(be2, "sudo systemctl stop lbweb")
	until("be1 alone once be2 fails its health check", func(m map[string]int) bool { return m["VM-"+be1] == 24 })

	dop, err := c.pbr.DeletePolicyBasedRoute(ctx, &ncpb.DeletePolicyBasedRouteRequest{Name: g + "/policyBasedRoutes/" + name})
	if err == nil {
		err = dop.Wait(ctx)
	}
	if err != nil {
		t.Fatalf("DeletePolicyBasedRoute: %v", err)
	}
	deleted = true
	vms.eventually("the route deleted", cli, "curl -s -m 3 http://10.199.0.1/ || echo UNREACHABLE", "UNREACHABLE")
}
