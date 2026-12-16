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

// covers: compute.instances.insert, compute.instances.get, compute.packetMirrorings.insert, compute.packetMirrorings.delete
//
// TestMultiNICPacketMirroring2838 (#2838), the official compute/apiv1 REST
// clients, as vpc/docs/multiple-interfaces-concepts and
// vpc/docs/packet-mirroring describe them: a VM with nic0 on network A
// and nic1 on network B, a peer VM on each network, and a Packet
// Mirroring policy on each network with its own collector VM behind its
// own internal passthrough load balancer. Each peer reaches the VM on the
// interface of its own network and not on the other; each network's
// firewall rules decide on its interface only. "In cases where an instance
// has multiple network interfaces, the other interfaces aren't mirrored
// unless another policy has been configured to do so": the nic1 policy's
// collector sees only nic1's traffic, the nic0 policy's only nic0's.
// Refusals: three interfaces on an e2-small (two vCPUs) and overlapping
// subnets.
func TestMultiNICPacketMirroring2838(t *testing.T) {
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
	scope := "projects/" + p + "/regions/" + region + "/"
	// Two networks, a subnet each; each network's own rules: A allows UDP
	// 7791 and B UDP 7792 from their subnets, both HTTP from them and the
	// health checks.
	type netw struct{ name, rel, cidr, port string }
	A := netw{"ct-mna-" + sfx, "", "10.88.10.0/24", "7791"}
	B := netw{"ct-mnb-" + sfx, "", "10.88.20.0/24", "7792"}
	for _, n := range []*netw{&A, &B} {
		n.rel = "projects/" + p + "/global/networks/" + n.name
		name := n.name
		wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
			Name: proto.String(name), AutoCreateSubnetworks: proto.Bool(false)}}))
		cleanup(func(c context.Context) (*computeapi.Operation, error) {
			return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: name})
		})
		wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
			Name: proto.String(name), Network: proto.String(n.rel), IpCidrRange: proto.String(n.cidr)}}))
		cleanup(func(c context.Context) (*computeapi.Operation, error) {
			return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: name})
		})
		for fw, rule := range map[string]*computepb.Firewall{
			name + "-in": {SourceRanges: []string{n.cidr}, Allowed: []*computepb.Allowed{{IPProtocol: proto.String("udp"), Ports: []string{n.port}},
				{IPProtocol: proto.String("tcp"), Ports: []string{"80"}}}},
			name + "-hc": {SourceRanges: []string{"35.191.0.0/16", "130.211.0.0/22"}, Allowed: []*computepb.Allowed{{IPProtocol: proto.String("tcp")}}},
		} {
			rule.Name, rule.Network = proto.String(fw), proto.String(n.rel)
			wait(fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: rule}))
			cleanup(func(c context.Context) (*computeapi.Operation, error) {
				return fws.Delete(c, &computepb.DeleteFirewallRequest{Project: p, Firewall: fw})
			})
		}
	}
	// A third subnet overlapping A's, on another network, for the refusal.
	over := "ct-mno-" + sfx
	wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(over), AutoCreateSubnetworks: proto.Bool(false)}}))
	cleanup(func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: over})
	})
	wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(over), Network: proto.String("projects/" + p + "/global/networks/" + over), IpCidrRange: proto.String("10.88.0.0/16")}}))
	cleanup(func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: over})
	})
	on := func(n string) *computepb.NetworkInterface {
		return &computepb.NetworkInterface{Subnetwork: proto.String("regions/" + region + "/subnetworks/" + n)}
	}

	vms := newVPCVMs(ctx, t, h, zone)
	for name, c := range map[string]struct {
		nics []*computepb.NetworkInterface
		want string
	}{
		"three":   {[]*computepb.NetworkInterface{on(A.name), on(B.name), on(over)}, "maximum number of network interfaces allowed for this machine type is 2"},
		"overlap": {[]*computepb.NetworkInterface{on(A.name), on(over)}, "Subnetwork CIDR ranges must be non-overlapping for NICs attached to a VM"},
	} {
		_, err := vms.insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p, Zone: zone, InstanceResource: &computepb.Instance{
			Name: proto.String("ct-mnx-" + name + "-" + sfx), MachineType: proto.String("zones/" + zone + "/machineTypes/e2-small"),
			Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
				InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
			NetworkInterfaces: c.nics}})
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}

	two, pa, pb, cola, colb := "ct-mn2-"+sfx, "ct-mnpa-"+sfx, "ct-mnpb-"+sfx, "ct-mnca-"+sfx, "ct-mncb-"+sfx
	vms.extra = map[string][]*computepb.NetworkInterface{two: {on(B.name)}}
	ips := vms.make(map[string]*computepb.NetworkInterface{two: on(A.name), pa: on(A.name), pb: on(B.name), cola: on(A.name), colb: on(B.name)})
	inst, err := vms.insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: zone, Instance: two})
	if err != nil || len(inst.GetNetworkInterfaces()) != 2 {
		t.Fatalf("two's interfaces: %v, %v", inst, err)
	}
	nic1 := inst.GetNetworkInterfaces()[1]
	if nic1.GetName() != "nic1" || !strings.HasSuffix(nic1.GetNetwork(), "/networks/"+B.name) || !strings.HasPrefix(nic1.GetNetworkIP(), "10.88.20.") {
		t.Fatalf("nic1 = %v", nic1)
	}
	two0, two1 := ips[two], nic1.GetNetworkIP()

	// The data path: each peer reaches its own network's interface only.
	vms.eventually("two's guest has nic1 on vpc1", two, "ip -4 -o addr show dev vpc1", two1+"/32")
	vms.eventually("pa reaches two's nic0", pa, "curl -s -m3 http://"+two0+"/ || true", "VM-"+two)
	vms.eventually("pb reaches two's nic1", pb, "curl -s -m3 http://"+two1+"/ || true", "VM-"+two)
	if out := vms.run(pa, "curl -s -m3 http://"+two1+"/ || echo no"); strings.Contains(out, "VM-") {
		t.Errorf("pa (network A) reached two's nic1 on network B: %s", out)
	}
	if out := vms.run(two, "ip route show default"); !strings.Contains(out, "eth0") || strings.Contains(out, "vpc1") {
		t.Errorf("the default route is not nic0's: %s", out)
	}

	// A collector per network.
	for _, c := range []struct {
		n   netw
		col string
	}{{A, cola}, {B, colb}} {
		name := c.n.name
		wait(igs.Insert(ctx, &computepb.InsertInstanceGroupRequest{Project: p, Zone: zone, InstanceGroupResource: &computepb.InstanceGroup{
			Name: proto.String(name), Network: proto.String(c.n.rel)}}))
		cleanup(func(cc context.Context) (*computeapi.Operation, error) {
			return igs.Delete(cc, &computepb.DeleteInstanceGroupRequest{Project: p, Zone: zone, InstanceGroup: name})
		})
		wait(igs.AddInstances(ctx, &computepb.AddInstancesInstanceGroupRequest{Project: p, Zone: zone, InstanceGroup: name,
			InstanceGroupsAddInstancesRequestResource: &computepb.InstanceGroupsAddInstancesRequest{
				Instances: []*computepb.InstanceReference{{Instance: proto.String("zones/" + zone + "/instances/" + c.col)}}}}))
		wait(hcs.Insert(ctx, &computepb.InsertRegionHealthCheckRequest{Project: p, Region: region, HealthCheckResource: &computepb.HealthCheck{
			Name: proto.String(name), Type: proto.String("TCP"), TcpHealthCheck: &computepb.TCPHealthCheck{Port: proto.Int32(80)},
			CheckIntervalSec: proto.Int32(2), TimeoutSec: proto.Int32(2)}}))
		cleanup(func(cc context.Context) (*computeapi.Operation, error) {
			return hcs.Delete(cc, &computepb.DeleteRegionHealthCheckRequest{Project: p, Region: region, HealthCheck: name})
		})
		wait(bss.Insert(ctx, &computepb.InsertRegionBackendServiceRequest{Project: p, Region: region, BackendServiceResource: &computepb.BackendService{
			Name: proto.String(name), Protocol: proto.String("TCP"), LoadBalancingScheme: proto.String("INTERNAL"),
			HealthChecks: []string{scope + "healthChecks/" + name}, Network: proto.String(c.n.rel),
			Backends: []*computepb.Backend{{Group: proto.String("projects/" + p + "/zones/" + zone + "/instanceGroups/" + name), BalancingMode: proto.String("CONNECTION")}}}}))
		cleanup(func(cc context.Context) (*computeapi.Operation, error) {
			return bss.Delete(cc, &computepb.DeleteRegionBackendServiceRequest{Project: p, Region: region, BackendService: name})
		})
		wait(frs.Insert(ctx, &computepb.InsertForwardingRuleRequest{Project: p, Region: region, ForwardingRuleResource: &computepb.ForwardingRule{
			Name: proto.String(name), LoadBalancingScheme: proto.String("INTERNAL"), IPProtocol: proto.String("TCP"), AllPorts: proto.Bool(true),
			IsMirroringCollector: proto.Bool(true), Network: proto.String(c.n.rel), Subnetwork: proto.String(scope + "subnetworks/" + name),
			BackendService: proto.String(scope + "backendServices/" + name)}}))
		cleanup(func(cc context.Context) (*computeapi.Operation, error) {
			return frs.Delete(cc, &computepb.DeleteForwardingRuleRequest{Project: p, Region: region, ForwardingRule: name})
		})
		// A policy on the network mirroring two's ingress UDP: on A it
		// selects the instance, on B its subnet (nic1's).
		mr := &computepb.PacketMirroringMirroredResourceInfo{Instances: []*computepb.PacketMirroringMirroredResourceInfoInstanceInfo{
			{Url: proto.String("projects/" + p + "/zones/" + zone + "/instances/" + two)}}}
		if c.col == colb {
			mr = &computepb.PacketMirroringMirroredResourceInfo{Subnetworks: []*computepb.PacketMirroringMirroredResourceInfoSubnetInfo{
				{Url: proto.String(scope + "subnetworks/" + name)}}}
		}
		wait(pms.Insert(ctx, &computepb.InsertPacketMirroringRequest{Project: p, Region: region, PacketMirroringResource: &computepb.PacketMirroring{
			Name: proto.String(name), Network: &computepb.PacketMirroringNetworkInfo{Url: proto.String(c.n.rel)},
			CollectorIlb:      &computepb.PacketMirroringForwardingRuleInfo{Url: proto.String(scope + "forwardingRules/" + name)},
			MirroredResources: mr,
			Filter:            &computepb.PacketMirroringFilter{IPProtocols: []string{"udp"}, Direction: proto.String("INGRESS")}}}))
		cleanup(func(cc context.Context) (*computeapi.Operation, error) {
			return pms.Delete(cc, &computepb.DeletePacketMirroringRequest{Project: p, Region: region, PacketMirroring: name})
		})
	}

	// Each collector counts the copies of both interfaces' UDP that arrive.
	for _, col := range []string{cola, colb} {
		vms.run(col, "sudo nft add table ip cap && sudo nft add chain ip cap pre '{ type filter hook prerouting priority -400; }' && "+
			"sudo nft add rule ip cap pre ip saddr "+ips[pa]+" ip daddr "+two0+" udp dport 7791 counter && "+
			"sudo nft add rule ip cap pre ip saddr "+ips[pb]+" ip daddr "+two1+" udp dport 7792 counter")
	}
	counter := func(col, port string) int {
		out := vms.run(col, "sudo nft list chain ip cap pre")
		m := regexp.MustCompile(`dport ` + port + ` counter packets (\d+)`).FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("no counter for %s on %s: %s", port, col, out)
		}
		n, _ := strconv.Atoi(m[1])
		return n
	}
	vms.eventually("nic0 is mirrored on vpc0 to A's collector", two, "sudo nft list table ip cloudburrow-mirror", `dup to `+ips[cola]+` device "vpc0"`)
	vms.eventually("nic1 is mirrored on vpc1 to B's collector", two, "sudo nft list table ip cloudburrow-mirror", `dup to `+ips[colb]+` device "vpc1"`)
	deadline := time.Now().Add(2 * time.Minute)
	for counter(cola, "7791") == 0 || counter(colb, "7792") == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("mirrored UDP did not reach both collectors: A %d, B %d\n%s", counter(cola, "7791"), counter(colb, "7792"),
				vms.run(two, "sudo nft list table ip cloudburrow-mirror"))
		}
		vms.run(pa, "for i in 1 2 3; do echo a | nc -u -w1 "+two0+" 7791; done; true")
		vms.run(pb, "for i in 1 2 3; do echo b | nc -u -w1 "+two1+" 7792; done; true")
	}
	time.Sleep(2 * time.Second)
	if n := counter(cola, "7792"); n != 0 {
		t.Errorf("A's collector got %d copies of nic1's traffic", n)
	}
	if n := counter(colb, "7791"); n != 0 {
		t.Errorf("B's collector got %d copies of nic0's traffic", n)
	}
}
