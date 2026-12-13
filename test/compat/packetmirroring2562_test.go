//go:build compat

package compat

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

// Its covers line (packetMirrorings insert, get, list, aggregatedList,
// patch, delete, testIamPermissions) is added once it has passed on an
// instance (#2562, 2026-12-13: written, not yet run).
//
// TestPacketMirroringToACollectorVM2562 (#2562), the official
// compute/apiv1 REST clients, as vpc/docs/using-packet-mirroring sets it
// up: a collector VM in an unmanaged instance group behind an internal
// passthrough Network Load Balancer whose forwarding rule is configured
// for Packet Mirroring (isMirroringCollector), and a policy mirroring a
// destination VM's ingress UDP from a source VM's address. The collector
// counts, in its own prerouting hook, the copies arriving with their
// original headers: the source's UDP to the destination arrives; its TCP
// (another protocol), the destination's UDP back (egress: another
// direction) and, once the policy is disabled, the UDP itself do not.
func TestPacketMirroringToACollectorVM2562(t *testing.T) {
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
	igs, _ := computeapi.NewInstanceGroupsRESTClient(ctx, opts...)
	hcs, _ := computeapi.NewRegionHealthChecksRESTClient(ctx, opts...)
	bss, _ := computeapi.NewRegionBackendServicesRESTClient(ctx, opts...)
	frs, _ := computeapi.NewForwardingRulesRESTClient(ctx, opts...)
	pms, err := computeapi.NewPacketMirroringsRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	wait := func(op *computeapi.Operation, err error) {
		t.Helper()
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	cleanup := func(f func(c context.Context) (*computeapi.Operation, error)) {
		t.Cleanup(func() {
			c := context.Background()
			if op, err := f(c); err == nil {
				_ = op.Wait(c)
			}
		})
	}
	name := "ct-pm-" + sfx
	netRel := "projects/" + p + "/global/networks/" + name
	wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(name), AutoCreateSubnetworks: proto.Bool(false)}}))
	cleanup(func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: name})
	})
	wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(name), Network: proto.String(netRel), IpCidrRange: proto.String("10.93.0.0/24")}}))
	cleanup(func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: name})
	})
	for fw, src := range map[string]string{name + "-in": "10.93.0.0/24", name + "-hc": "35.191.0.0/16"} {
		wait(fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: &computepb.Firewall{
			Name: proto.String(fw), Network: proto.String(netRel), SourceRanges: []string{src, "130.211.0.0/22"},
			Allowed: []*computepb.Allowed{{IPProtocol: proto.String("all")}}}}))
		cleanup(func(c context.Context) (*computeapi.Operation, error) {
			return fws.Delete(c, &computepb.DeleteFirewallRequest{Project: p, Firewall: fw})
		})
	}

	vms := newVPCVMs(ctx, t, h, zone)
	src, dst, col := "ct-pmsrc-"+sfx, "ct-pmdst-"+sfx, "ct-pmcol-"+sfx
	nic := func() *computepb.NetworkInterface {
		return &computepb.NetworkInterface{Subnetwork: proto.String("regions/" + region + "/subnetworks/" + name)}
	}
	ips := vms.make(map[string]*computepb.NetworkInterface{src: nic(), dst: nic(), col: nic()})

	// The collector: an internal passthrough load balancer configured for
	// Packet Mirroring, its backend the collector VM.
	wait(igs.Insert(ctx, &computepb.InsertInstanceGroupRequest{Project: p, Zone: zone, InstanceGroupResource: &computepb.InstanceGroup{
		Name: proto.String(name), Network: proto.String(netRel)}}))
	cleanup(func(c context.Context) (*computeapi.Operation, error) {
		return igs.Delete(c, &computepb.DeleteInstanceGroupRequest{Project: p, Zone: zone, InstanceGroup: name})
	})
	wait(igs.AddInstances(ctx, &computepb.AddInstancesInstanceGroupRequest{Project: p, Zone: zone, InstanceGroup: name,
		InstanceGroupsAddInstancesRequestResource: &computepb.InstanceGroupsAddInstancesRequest{
			Instances: []*computepb.InstanceReference{{Instance: proto.String("zones/" + zone + "/instances/" + col)}}}}))
	scope := "projects/" + p + "/regions/" + region + "/"
	wait(hcs.Insert(ctx, &computepb.InsertRegionHealthCheckRequest{Project: p, Region: region, HealthCheckResource: &computepb.HealthCheck{
		Name: proto.String(name), Type: proto.String("TCP"), TcpHealthCheck: &computepb.TCPHealthCheck{Port: proto.Int32(80)},
		CheckIntervalSec: proto.Int32(2), TimeoutSec: proto.Int32(2)}}))
	cleanup(func(c context.Context) (*computeapi.Operation, error) {
		return hcs.Delete(c, &computepb.DeleteRegionHealthCheckRequest{Project: p, Region: region, HealthCheck: name})
	})
	wait(bss.Insert(ctx, &computepb.InsertRegionBackendServiceRequest{Project: p, Region: region, BackendServiceResource: &computepb.BackendService{
		Name: proto.String(name), Protocol: proto.String("TCP"), LoadBalancingScheme: proto.String("INTERNAL"),
		HealthChecks: []string{scope + "healthChecks/" + name}, Network: proto.String(netRel),
		Backends: []*computepb.Backend{{Group: proto.String("projects/" + p + "/zones/" + zone + "/instanceGroups/" + name), BalancingMode: proto.String("CONNECTION")}}}}))
	cleanup(func(c context.Context) (*computeapi.Operation, error) {
		return bss.Delete(c, &computepb.DeleteRegionBackendServiceRequest{Project: p, Region: region, BackendService: name})
	})
	wait(frs.Insert(ctx, &computepb.InsertForwardingRuleRequest{Project: p, Region: region, ForwardingRuleResource: &computepb.ForwardingRule{
		Name: proto.String(name), LoadBalancingScheme: proto.String("INTERNAL"), IPProtocol: proto.String("TCP"), AllPorts: proto.Bool(true),
		IsMirroringCollector: proto.Bool(true), Network: proto.String(netRel), Subnetwork: proto.String(scope + "subnetworks/" + name),
		BackendService: proto.String(scope + "backendServices/" + name)}}))
	cleanup(func(c context.Context) (*computeapi.Operation, error) {
		return frs.Delete(c, &computepb.DeleteForwardingRuleRequest{Project: p, Region: region, ForwardingRule: name})
	})
	if r, err := frs.Get(ctx, &computepb.GetForwardingRuleRequest{Project: p, Region: region, ForwardingRule: name}); err != nil || !r.GetIsMirroringCollector() {
		t.Fatalf("collector rule = %v, %v", r, err)
	}

	// A policy that is not a collector's is refused.
	bad := &computepb.PacketMirroring{Name: proto.String(name + "-bad"), Network: &computepb.PacketMirroringNetworkInfo{Url: proto.String(netRel)},
		CollectorIlb:      &computepb.PacketMirroringForwardingRuleInfo{Url: proto.String(scope + "forwardingRules/missing")},
		MirroredResources: &computepb.PacketMirroringMirroredResourceInfo{Tags: []string{"a", "b", "c", "d", "e", "f"}}}
	if _, err := pms.Insert(ctx, &computepb.InsertPacketMirroringRequest{Project: p, Region: region, PacketMirroringResource: bad}); err == nil {
		t.Fatal("a policy with a missing collector and six tags was accepted")
	}

	wait(pms.Insert(ctx, &computepb.InsertPacketMirroringRequest{Project: p, Region: region, PacketMirroringResource: &computepb.PacketMirroring{
		Name: proto.String(name), Network: &computepb.PacketMirroringNetworkInfo{Url: proto.String(netRel)},
		CollectorIlb: &computepb.PacketMirroringForwardingRuleInfo{Url: proto.String(scope + "forwardingRules/" + name)},
		MirroredResources: &computepb.PacketMirroringMirroredResourceInfo{Instances: []*computepb.PacketMirroringMirroredResourceInfoInstanceInfo{
			{Url: proto.String("projects/" + p + "/zones/" + zone + "/instances/" + dst)}}},
		Filter: &computepb.PacketMirroringFilter{CidrRanges: []string{ips[src] + "/32"}, IPProtocols: []string{"udp"}, Direction: proto.String("INGRESS")}}}))
	cleanup(func(c context.Context) (*computeapi.Operation, error) {
		return pms.Delete(c, &computepb.DeletePacketMirroringRequest{Project: p, Region: region, PacketMirroring: name})
	})
	got, err := pms.Get(ctx, &computepb.GetPacketMirroringRequest{Project: p, Region: region, PacketMirroring: name})
	if err != nil || got.GetEnable() != "TRUE" || got.GetPriority() != 1000 || !strings.HasSuffix(got.GetCollectorIlb().GetUrl(), "/forwardingRules/"+name) ||
		got.GetCollectorIlb().GetCanonicalUrl() == "" || got.GetFilter().GetDirection() != "INGRESS" {
		t.Fatalf("policy = %v, %v", got, err)
	}
	found := false
	for it := pms.List(ctx, &computepb.ListPacketMirroringsRequest{Project: p, Region: region}); ; {
		pm, err := it.Next()
		if err != nil {
			break
		}
		found = found || pm.GetName() == name
	}
	agg := false
	for it := pms.AggregatedList(ctx, &computepb.AggregatedListPacketMirroringsRequest{Project: p}); ; {
		pair, err := it.Next()
		if err != nil {
			break
		}
		for _, pm := range pair.Value.GetPacketMirrorings() {
			agg = agg || (pm.GetName() == name && pair.Key == "regions/"+region)
		}
	}
	if !found || !agg {
		t.Fatalf("list %v, aggregatedList %v", found, agg)
	}
	perms, err := pms.TestIamPermissions(ctx, &computepb.TestIamPermissionsPacketMirroringRequest{Project: p, Region: region, Resource: name,
		TestPermissionsRequestResource: &computepb.TestPermissionsRequest{Permissions: []string{"compute.packetMirrorings.get"}}})
	if err != nil || len(perms.GetPermissions()) != 1 {
		t.Fatalf("testIamPermissions = %v, %v", perms, err)
	}

	// The collector counts what arrives for others, in prerouting.
	cnt := func(match string) string {
		return "sudo nft add rule ip cap pre " + match + " counter"
	}
	vms.run(col, "sudo nft add table ip cap && sudo nft add chain ip cap pre '{ type filter hook prerouting priority -400; }' && "+
		cnt("ip saddr "+ips[src]+" ip daddr "+ips[dst]+" udp dport 7777")+" && "+
		cnt("ip saddr "+ips[src]+" ip daddr "+ips[dst]+" tcp dport 7778")+" && "+
		cnt("ip saddr "+ips[dst]+" ip daddr "+ips[src]+" udp dport 7779"))
	counter := func(port string) int {
		out := vms.run(col, "sudo nft list chain ip cap pre")
		m := regexp.MustCompile(`dport ` + port + ` counter packets (\d+)`).FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("no counter for %s: %s", port, out)
		}
		n, _ := strconv.Atoi(m[1])
		return n
	}
	vms.eventually("the mirrored VM's guest duplicates to the collector", dst, "sudo nft list table ip cloudburrow-mirror", "dup to "+ips[col])
	send := "for i in 1 2 3; do echo m | nc -u -w1 " + ips[dst] + " 7777; echo t | nc -w1 " + ips[dst] + " 7778; done; true"
	deadline := time.Now().Add(2 * time.Minute)
	for counter("7777") == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("no mirrored UDP reached the collector:\n%s\n%s", vms.run(col, "sudo nft list ruleset"), vms.run(dst, "sudo nft list table ip cloudburrow-mirror"))
		}
		vms.run(src, send)
	}
	vms.run(dst, "for i in 1 2 3; do echo r | nc -u -w1 "+ips[src]+" 7779; done; true")
	time.Sleep(2 * time.Second)
	if n := counter("7778"); n != 0 {
		t.Errorf("TCP (filtered out by IPProtocols) reached the collector %d times", n)
	}
	if n := counter("7779"); n != 0 {
		t.Errorf("the destination's egress UDP (filtered out by direction INGRESS) reached the collector %d times", n)
	}

	// Disabled: the guest's mirror table goes, and nothing more arrives.
	cur, _ := pms.Get(ctx, &computepb.GetPacketMirroringRequest{Project: p, Region: region, PacketMirroring: name})
	cur.Enable = proto.String("FALSE")
	wait(pms.Patch(ctx, &computepb.PatchPacketMirroringRequest{Project: p, Region: region, PacketMirroring: name, PacketMirroringResource: cur}))
	vms.eventually("a disabled policy stops mirroring", dst, "sudo nft list table ip cloudburrow-mirror 2>&1 || true", "No such file")
	before := counter("7777")
	vms.run(src, send)
	time.Sleep(2 * time.Second)
	if n := counter("7777"); n != before {
		t.Errorf("a disabled policy still mirrored %d packets", n-before)
	}
	if _, err := frs.Delete(ctx, &computepb.DeleteForwardingRuleRequest{Project: p, Region: region, ForwardingRule: name}); err == nil {
		t.Error("the collector's forwarding rule was deleted while a policy uses it")
	}
}
