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

// covers: compute.packetMirrorings.insert, compute.packetMirrorings.get, compute.packetMirrorings.list, compute.packetMirrorings.aggregatedList, compute.packetMirrorings.patch, compute.packetMirrorings.delete, compute.packetMirrorings.testIamPermissions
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
// The subnet is dual-stack, and the filter names the source's IPv6
// address too ("To mirror IPv6 traffic, use filters to specify the IPv6
// CIDR ranges"): its IPv6 UDP arrives at the collector's IPv6 address,
// and the destination's IPv6 UDP back does not.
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
		Name: proto.String(name), AutoCreateSubnetworks: proto.Bool(false), EnableUlaInternalIpv6: proto.Bool(true)}}))
	cleanup(func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: name})
	})
	wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(name), Network: proto.String(netRel), IpCidrRange: proto.String("10.93.0.0/24"),
		StackType: proto.String("IPV4_IPV6"), Ipv6AccessType: proto.String("INTERNAL")}}))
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

	wait(fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: &computepb.Firewall{
		Name: proto.String(name + "-in6"), Network: proto.String(netRel), SourceRanges: []string{"::/0"},
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("all")}}}}))
	cleanup(func(c context.Context) (*computeapi.Operation, error) {
		return fws.Delete(c, &computepb.DeleteFirewallRequest{Project: p, Firewall: name + "-in6"})
	})

	vms := newVPCVMs(ctx, t, h, zone)
	src, dst, col := "ct-pmsrc-"+sfx, "ct-pmdst-"+sfx, "ct-pmcol-"+sfx
	nic := func() *computepb.NetworkInterface {
		return &computepb.NetworkInterface{Subnetwork: proto.String("regions/" + region + "/subnetworks/" + name), StackType: proto.String("IPV4_IPV6")}
	}
	ips := vms.make(map[string]*computepb.NetworkInterface{src: nic(), dst: nic(), col: nic()})
	ip6 := map[string]string{}
	for _, vm := range []string{src, dst, col} {
		i, err := vms.insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: zone, Instance: vm})
		if err != nil || i.GetNetworkInterfaces()[0].GetIpv6Address() == "" {
			t.Fatalf("%s has no IPv6 address: %v, %v", vm, i, err)
		}
		ip6[vm] = i.GetNetworkInterfaces()[0].GetIpv6Address()
	}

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
		Filter: &computepb.PacketMirroringFilter{CidrRanges: []string{ips[src] + "/32", ip6[src] + "/128"}, IPProtocols: []string{"udp"}, Direction: proto.String("INGRESS")}}}))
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
		cnt("ip saddr "+ips[dst]+" ip daddr "+ips[src]+" udp dport 7779")+" && "+
		"sudo nft add table ip6 cap && sudo nft add chain ip6 cap pre '{ type filter hook prerouting priority -400; }' && "+
		"sudo nft add rule ip6 cap pre ip6 saddr "+ip6[src]+" ip6 daddr "+ip6[dst]+" udp dport 7780 counter && "+
		"sudo nft add rule ip6 cap pre ip6 saddr "+ip6[dst]+" ip6 daddr "+ip6[src]+" udp dport 7781 counter")
	counter := func(port string) int {
		fam := "ip"
		if port == "7780" || port == "7781" {
			fam = "ip6"
		}
		out := vms.run(col, "sudo nft list chain "+fam+" cap pre")
		m := regexp.MustCompile(`dport ` + port + ` counter packets (\d+)`).FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("no counter for %s: %s", port, out)
		}
		n, _ := strconv.Atoi(m[1])
		return n
	}
	vms.eventually("the mirrored VM's guest duplicates to the collector", dst, "sudo nft list table ip cloudburrow-mirror", "dup to "+ips[col])
	vms.eventually("the mirrored VM's guest duplicates IPv6 to the collector", dst, "sudo nft list table ip6 cloudburrow-mirror", "dup to "+ip6[col])
	send := "for i in 1 2 3; do echo m | nc -u -w1 " + ips[dst] + " 7777; echo t | nc -w1 " + ips[dst] + " 7778; echo s | nc -u -w1 " + ip6[dst] + " 7780; done; true"
	deadline := time.Now().Add(2 * time.Minute)
	for counter("7777") == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("no mirrored UDP reached the collector:\n%s\n%s", vms.run(col, "sudo nft list ruleset"), vms.run(dst, "sudo nft list table ip cloudburrow-mirror"))
		}
		vms.run(src, send)
	}
	for counter("7780") == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("no mirrored IPv6 UDP reached the collector:\n%s\n%s", vms.run(col, "sudo nft list ruleset"), vms.run(dst, "sudo nft list table ip6 cloudburrow-mirror"))
		}
		vms.run(src, send)
	}
	vms.run(dst, "for i in 1 2 3; do echo r | nc -u -w1 "+ips[src]+" 7779; echo r | nc -u -w1 "+ip6[src]+" 7781; done; true")
	time.Sleep(2 * time.Second)
	if n := counter("7778"); n != 0 {
		t.Errorf("TCP (filtered out by IPProtocols) reached the collector %d times", n)
	}
	if n := counter("7779"); n != 0 {
		t.Errorf("the destination's egress UDP (filtered out by direction INGRESS) reached the collector %d times", n)
	}
	if n := counter("7781"); n != 0 {
		t.Errorf("the destination's egress IPv6 UDP (filtered out by direction INGRESS) reached the collector %d times", n)
	}

	// Disabled: the guest's mirror table goes, and nothing more arrives.
	cur, _ := pms.Get(ctx, &computepb.GetPacketMirroringRequest{Project: p, Region: region, PacketMirroring: name})
	cur.Enable = proto.String("FALSE")
	wait(pms.Patch(ctx, &computepb.PatchPacketMirroringRequest{Project: p, Region: region, PacketMirroring: name, PacketMirroringResource: cur}))
	vms.eventually("a disabled policy stops mirroring", dst, "sudo nft list table ip cloudburrow-mirror 2>&1 || true", "No such file")
	vms.eventually("a disabled policy stops mirroring IPv6", dst, "sudo nft list table ip6 cloudburrow-mirror 2>&1 || true", "No such file")
	before, before6 := counter("7777"), counter("7780")
	vms.run(src, send)
	time.Sleep(2 * time.Second)
	if n := counter("7777"); n != before {
		t.Errorf("a disabled policy still mirrored %d packets", n-before)
	}
	if n := counter("7780"); n != before6 {
		t.Errorf("a disabled policy still mirrored %d IPv6 packets", n-before6)
	}
	if _, err := frs.Delete(ctx, &computepb.DeleteForwardingRuleRequest{Project: p, Region: region, ForwardingRule: name}); err == nil {
		t.Error("the collector's forwarding rule was deleted while a policy uses it")
	}
}
