//go:build compat

package compat

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/protobuf/proto"
)

// covers: compute.packetMirrorings.patch
//
// TestPacketMirroringGKENodes2562 (#2562), the official compute/apiv1
// REST and container/apiv1 clients: Kubernetes Engine nodes are VMs of
// their network, so a policy selects them by their network tags (the
// node pool's tags) or by their instances (vpc/docs/packet-mirroring:
// "mirrored sources ... by specifying subnets, network tags, or instance
// names"). A pod's UDP to a VM leaves through its node, keeping the pod's
// address (a default non-masquerade destination), and its copy reaches
// the collector VM, first with the node's tag selected, then, the policy
// patched to name the node's instance instead, again.
func TestPacketMirroringGKENodes2562(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h)
	cg, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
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
	name := "ct-pmg-" + sfx
	netRel := "projects/" + p + "/global/networks/" + name
	scope := "projects/" + p + "/regions/" + region + "/"
	wait(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(name), AutoCreateSubnetworks: proto.Bool(false)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: name})
	})
	wait(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(name), Network: proto.String(netRel), IpCidrRange: proto.String("10.94.0.0/24")}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: name})
	})
	wait(fws.Insert(ctx, &computepb.InsertFirewallRequest{Project: p, FirewallResource: &computepb.Firewall{
		Name: proto.String(name), Network: proto.String(netRel), SourceRanges: []string{"10.0.0.0/8", "35.191.0.0/16", "130.211.0.0/22"},
		Allowed: []*computepb.Allowed{{IPProtocol: proto.String("all")}}}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return fws.Delete(c, &computepb.DeleteFirewallRequest{Project: p, Firewall: name})
	})

	// The cluster, its node pool tagged, beside the VMs.
	czone := "projects/" + p + "/locations/" + zone
	cname, tag := name+"-c", name+"-node"
	op, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: cname, InitialNodeCount: 1,
		Network: name, Subnetwork: name, IpAllocationPolicy: &containerpb.IPAllocationPolicy{UseIpAliases: true},
		NodeConfig: &containerpb.NodeConfig{Tags: []string{tag}},
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	t.Cleanup(func() {
		if op, err := cg.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: czone + "/clusters/" + cname}); err == nil {
			gkeWait(t, cg, p, zone, op)
		}
	})
	vms := newVPCVMs(ctx, t, h, zone)
	dst, col := "ct-pmgdst-"+sfx, "ct-pmgcol-"+sfx
	nic := func() *computepb.NetworkInterface {
		return &computepb.NetworkInterface{Subnetwork: proto.String("regions/" + region + "/subnetworks/" + name)}
	}
	ips := vms.make(map[string]*computepb.NetworkInterface{dst: nic(), col: nic()})
	gkeWait(t, cg, p, zone, op)
	cluster, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: czone + "/clusters/" + cname})
	if err != nil {
		t.Fatal(err)
	}

	wait(igs.Insert(ctx, &computepb.InsertInstanceGroupRequest{Project: p, Zone: zone, InstanceGroupResource: &computepb.InstanceGroup{
		Name: proto.String(name), Network: proto.String(netRel)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return igs.Delete(c, &computepb.DeleteInstanceGroupRequest{Project: p, Zone: zone, InstanceGroup: name})
	})
	wait(igs.AddInstances(ctx, &computepb.AddInstancesInstanceGroupRequest{Project: p, Zone: zone, InstanceGroup: name,
		InstanceGroupsAddInstancesRequestResource: &computepb.InstanceGroupsAddInstancesRequest{
			Instances: []*computepb.InstanceReference{{Instance: proto.String("zones/" + zone + "/instances/" + col)}}}}))
	wait(hcs.Insert(ctx, &computepb.InsertRegionHealthCheckRequest{Project: p, Region: region, HealthCheckResource: &computepb.HealthCheck{
		Name: proto.String(name), Type: proto.String("TCP"), TcpHealthCheck: &computepb.TCPHealthCheck{Port: proto.Int32(80)},
		CheckIntervalSec: proto.Int32(2), TimeoutSec: proto.Int32(2)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return hcs.Delete(c, &computepb.DeleteRegionHealthCheckRequest{Project: p, Region: region, HealthCheck: name})
	})
	wait(bss.Insert(ctx, &computepb.InsertRegionBackendServiceRequest{Project: p, Region: region, BackendServiceResource: &computepb.BackendService{
		Name: proto.String(name), Protocol: proto.String("TCP"), LoadBalancingScheme: proto.String("INTERNAL"),
		HealthChecks: []string{scope + "healthChecks/" + name}, Network: proto.String(netRel),
		Backends: []*computepb.Backend{{Group: proto.String("projects/" + p + "/zones/" + zone + "/instanceGroups/" + name), BalancingMode: proto.String("CONNECTION")}}}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return bss.Delete(c, &computepb.DeleteRegionBackendServiceRequest{Project: p, Region: region, BackendService: name})
	})
	wait(frs.Insert(ctx, &computepb.InsertForwardingRuleRequest{Project: p, Region: region, ForwardingRuleResource: &computepb.ForwardingRule{
		Name: proto.String(name), LoadBalancingScheme: proto.String("INTERNAL"), IPProtocol: proto.String("TCP"), AllPorts: proto.Bool(true),
		IsMirroringCollector: proto.Bool(true), Network: proto.String(netRel), Subnetwork: proto.String(scope + "subnetworks/" + name),
		BackendService: proto.String(scope + "backendServices/" + name)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return frs.Delete(c, &computepb.DeleteForwardingRuleRequest{Project: p, Region: region, ForwardingRule: name})
	})
	wait(pms.Insert(ctx, &computepb.InsertPacketMirroringRequest{Project: p, Region: region, PacketMirroringResource: &computepb.PacketMirroring{
		Name: proto.String(name), Network: &computepb.PacketMirroringNetworkInfo{Url: proto.String(netRel)},
		CollectorIlb:      &computepb.PacketMirroringForwardingRuleInfo{Url: proto.String(scope + "forwardingRules/" + name)},
		MirroredResources: &computepb.PacketMirroringMirroredResourceInfo{Tags: []string{tag}},
		Filter:            &computepb.PacketMirroringFilter{IPProtocols: []string{"udp"}, Direction: proto.String("EGRESS")}}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return pms.Delete(c, &computepb.DeletePacketMirroringRequest{Project: p, Region: region, PacketMirroring: name})
	})

	kc := gkeKubeconfig(t, cluster)
	if out, err := kubectlRun(kc, `apiVersion: v1
kind: Pod
metadata: {name: cli}
spec:
  terminationGracePeriodSeconds: 1
  containers: [{name: c, image: "busybox:1.36", command: ["sleep", "100000"]}]
`, time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	waitPodRunning(t, kc, "cli")
	podIP, _ := kubectlRun(kc, "", time.Minute, "get", "pod", "cli", "-o", "jsonpath={.status.podIP}")
	node, _ := kubectlRun(kc, "", time.Minute, "get", "pod", "cli", "-o", "jsonpath={.spec.nodeName}")
	t.Logf("pod %s on node %s; VM %s, collector %s", podIP, node, ips[dst], ips[col])

	vms.run(col, "sudo nft add table ip cap && sudo nft add chain ip cap pre '{ type filter hook prerouting priority -400; }' && "+
		"sudo nft add rule ip cap pre ip saddr "+podIP+" ip daddr "+ips[dst]+" udp dport 7790 counter")
	counter := func() int {
		out := vms.run(col, "sudo nft list chain ip cap pre")
		m := regexp.MustCompile(`dport 7790 counter packets (\d+)`).FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("no counter: %s", out)
		}
		n, _ := strconv.Atoi(m[1])
		return n
	}
	send := func() {
		_, _ = kubectlRun(kc, "", time.Minute, "exec", "cli", "--", "sh", "-c",
			"for i in 1 2 3; do echo m | nc -u -w1 "+ips[dst]+" 7790; done; true")
	}
	// nodeState is the node's side, for a failure (#2893): its mirror
	// rules and their counters, the last error its configuration met,
	// vpc0 and its counters, and its peers on the network.
	nodeState := func() string {
		c, cc := context.WithTimeout(context.Background(), time.Minute)
		defer cc()
		out, err := exec.CommandContext(c, "docker", "exec", node, "sh", "-c",
			"nft list table ip cloudburrow-mirror; echo '-- the last load error:'; cat /run/cloudburrow-vpc/nft.err; "+
				"ip -s -d link show dev vpc0; ip neigh show dev vpc0; bridge fdb show dev vpc0; ip route get "+ips[dst]).CombinedOutput()
		if err != nil {
			return fmt.Sprintf("%s(%v)", out, err)
		}
		return string(out)
	}
	mirrored := func(what string, from int) int {
		t.Helper()
		deadline := time.Now().Add(3 * time.Minute)
		for {
			if n := counter(); n > from {
				return n
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: no mirrored UDP from the pod reached the collector:\ncollector %s:\n%s\nnode %s:\n%s", what, col,
					vms.run(col, "sudo nft list ruleset; ip -s link show dev vpc0"), node, nodeState())
			}
			send()
			time.Sleep(2 * time.Second)
		}
	}
	n := mirrored("by the node pool's tag", 0)

	// The node by its instance.
	cur, err := pms.Get(ctx, &computepb.GetPacketMirroringRequest{Project: p, Region: region, PacketMirroring: name})
	if err != nil {
		t.Fatal(err)
	}
	cur.MirroredResources = &computepb.PacketMirroringMirroredResourceInfo{Instances: []*computepb.PacketMirroringMirroredResourceInfoInstanceInfo{
		{Url: proto.String("projects/" + p + "/zones/" + zone + "/instances/" + node)}}}
	wait(pms.Patch(ctx, &computepb.PatchPacketMirroringRequest{Project: p, Region: region, PacketMirroring: name, PacketMirroringResource: cur}))
	got, err := pms.Get(ctx, &computepb.GetPacketMirroringRequest{Project: p, Region: region, PacketMirroring: name})
	if err != nil || len(got.GetMirroredResources().GetInstances()) != 1 || len(got.GetMirroredResources().GetTags()) != 0 {
		t.Fatalf("patched policy = %v, %v", got, err)
	}
	mirrored("by the node's instance", n)
}
