//go:build compat

package compat

import (
	"context"
	"fmt"
	"net/netip"
	"os/exec"
	"sort"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/protobuf/proto"
)

// gkeNode2495 is a dual-stack node's addresses: its instance's internal
// IPv4 and its IPv6 /96 (instances.get), its pods' IPv4 /24 and IPv6
// /112 (the Node's podCIDRs).
type gkeNode2495 struct {
	ip4   string
	r96   netip.Prefix
	pod4  string
	pod6  netip.Prefix
	label string
}

// TestGKEDualStackNodeLifecycle2495 (#2495): a dual-stack Standard
// cluster's node pool resized up gives the new node its own /96, with
// its pods' /112 of it, and the first node keeps its addresses (internal
// IPv4, IPv6 /96, pod /24 and /112); resized down, the removed node's /96
// is freed, and the node added next takes it. An Autopilot dual-stack
// cluster's one node has its own /96 too, of which its pods' addresses
// are ("the node's IPv6 address and all Pod IPv6 addresses originate from
// the node's designated /96", kubernetes-engine/docs/concepts/alias-ips).
//
// covers: compute.instances.get, google.container.v1.ClusterManager/SetNodePoolSize
func TestGKEDualStackNodeLifecycle2495(t *testing.T) {
	h := New(t)
	cg, _ := gkeClients(t, h) // skips without CLOUDBURROW_TEST_GKE
	opts := computeOpts(t, h) // skips without CLOUDBURROW_TEST_COMPUTE
	shardEndpoint(h, "CLOUDBURROW_TEST_GKE_SERVICEUSAGE", EnvServiceUsage)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 13*time.Minute)
	t.Cleanup(cancel)
	p, zone, region := h.Project(), "us-central1-c", "us-central1"
	czone := "projects/" + p + "/locations/" + zone
	sfx := time.Now().UnixNano() % 1e6
	n := func(s string) string { return fmt.Sprintf("g6l-%s-%d", s, sfx) }
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = nets.Close() })
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = subs.Close() })
	insts, _ := computeapi.NewInstancesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = insts.Close() })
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
	wait("the network")(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(n("net")), AutoCreateSubnetworks: proto.Bool(false), EnableUlaInternalIpv6: proto.Bool(true)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: n("net")})
	})
	wait("the subnetwork")(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(n("sub")), IpCidrRange: proto.String("10.82.0.0/24"), Network: proto.String("projects/" + p + "/global/networks/" + n("net")),
		StackType: proto.String("IPV4_IPV6"), Ipv6AccessType: proto.String("EXTERNAL")}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: n("sub")})
	})
	sub, err := subs.Get(ctx, &computepb.GetSubnetworkRequest{Project: p, Region: region, Subnetwork: n("sub")})
	if err != nil {
		t.Fatal(err)
	}
	subnet6 := netip.MustParsePrefix(sub.GetIpv6CidrRange())
	dual := &containerpb.IPAllocationPolicy{UseIpAliases: true, StackType: containerpb.StackType_IPV4_IPV6}
	auth := &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}

	// node reads a node's addresses, once its instance is dual-stack. Every
	// node is in zone: the Autopilot cluster's too (its locations).
	node := func(kc, name string) gkeNode2495 {
		t.Helper()
		pr, _ := kubectlRun(kc, "", time.Minute, "get", "node", name, "-o", `jsonpath={.spec.podCIDRs[*]}`)
		f := append([]string{zone}, strings.Fields(pr)...)
		if len(f) != 3 {
			t.Fatalf("node %s's pod ranges: %q", name, pr)
		}
		var nic *computepb.NetworkInterface
		lb5Eventually(t, "node "+name+" as a dual-stack instance", func() string {
			inst, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: f[0], Instance: name})
			if err != nil || len(inst.GetNetworkInterfaces()) == 0 {
				return ""
			}
			nic = inst.GetNetworkInterfaces()[0]
			if len(nic.GetIpv6AccessConfigs()) == 0 {
				return ""
			}
			return nic.GetStackType()
		}, func(s string) bool { return s == "IPV4_IPV6" })
		a, err := netip.ParseAddr(nic.GetIpv6AccessConfigs()[0].GetExternalIpv6())
		if err != nil || !subnet6.Contains(a) {
			t.Fatalf("node %s's IPv6 address %q is not of %s", name, nic.GetIpv6AccessConfigs()[0].GetExternalIpv6(), subnet6)
		}
		r96, _ := a.Prefix(96)
		pod6, err := netip.ParsePrefix(f[2])
		if err != nil || pod6.Bits() != 112 || !r96.Contains(pod6.Addr()) {
			t.Errorf("node %s's pods' IPv6 range %q is no /112 of its /96 %s", name, f[2], r96)
		}
		got := gkeNode2495{ip4: nic.GetNetworkIP(), r96: r96, pod4: f[1], pod6: pod6}
		got.label = fmt.Sprintf("%s: %s %s, pods %s %s", name, got.ip4, a, got.pod4, got.pod6)
		t.Log(got.label)
		return got
	}
	nodes := func(kc string, want int) []string {
		t.Helper()
		out := lb5Eventually(t, fmt.Sprintf("%d Ready nodes", want), func() string {
			out, _ := kubectlRun(kc, "", time.Minute, "get", "nodes", "-o",
				`jsonpath={range .items[*]}{.metadata.name}={.status.conditions[?(@.type=="Ready")].status}{" "}{end}`)
			return strings.TrimSpace(out)
		}, func(s string) bool {
			f := strings.Fields(s)
			if len(f) != want {
				return false
			}
			for _, x := range f {
				if !strings.HasSuffix(x, "=True") {
					return false
				}
			}
			return true
		})
		var names []string
		for _, x := range strings.Fields(out) {
			names = append(names, strings.TrimSuffix(x, "=True"))
		}
		sort.Strings(names)
		return names
	}

	// The Standard cluster: one pool node, the control plane no node of
	// the pool.
	sname := n("s")
	t.Cleanup(func() { gkeDeleteCluster(t, cg, p, zone, sname) })
	op, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: sname, InitialNodeCount: 1,
		Network: n("net"), Subnetwork: n("sub"), IpAllocationPolicy: dual, MasterAuth: auth}})
	if err != nil {
		t.Fatalf("CreateCluster %s: %v", sname, err)
	}
	gkeWait(t, cg, p, zone, op)
	cl, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: czone + "/clusters/" + sname})
	if err != nil {
		t.Fatal(err)
	}
	kc := gkeKubeconfig(t, cl)
	pool := czone + "/clusters/" + sname + "/nodePools/default-pool"
	poolNodes := func(want int) []string {
		t.Helper()
		var out []string
		for _, x := range nodes(kc, want+1) {
			if !strings.HasSuffix(x, "-control-plane") {
				out = append(out, x)
			}
		}
		return out
	}
	resize := func(count int32) {
		t.Helper()
		op, err := cg.SetNodePoolSize(ctx, &containerpb.SetNodePoolSizeRequest{Name: pool, NodeCount: count})
		if err != nil {
			t.Fatalf("SetNodePoolSize %d: %v", count, err)
		}
		gkeWait(t, cg, p, zone, op)
	}
	first := poolNodes(1)[0]
	n1 := node(kc, first)

	// Resized up: the new node has its own /96; the first keeps all.
	resize(2)
	by := map[string]gkeNode2495{}
	for _, x := range poolNodes(2) {
		by[x] = node(kc, x)
	}
	var second string
	for x := range by {
		if x != first {
			second = x
		}
	}
	if by[first] != n1 {
		t.Errorf("after a resize up, node %s is %s, was %s", first, by[first].label, n1.label)
	}
	if by[second].r96 == n1.r96 || by[second].pod4 == n1.pod4 || by[second].ip4 == n1.ip4 {
		t.Errorf("new node %s shares node %s's addresses (%s)", by[second].label, first, n1.label)
	}

	// Resized down, then up again: the removed node's /96 is free, and
	// the next node takes it; the node kept keeps its addresses.
	resize(1)
	kept := poolNodes(1)[0]
	removed := first
	if kept == first {
		removed = second
	}
	if got := node(kc, kept); got != by[kept] {
		t.Errorf("after a resize down, node %s is %s, was %s", kept, got.label, by[kept].label)
	}
	resize(2)
	var third string
	for _, x := range poolNodes(2) {
		if x != kept {
			third = x
		}
	}
	n3 := node(kc, third)
	if n3.r96 != by[removed].r96 {
		t.Errorf("node %s added after node %s was removed has /96 %s, want the freed %s", third, removed, n3.r96, by[removed].r96)
	}

	// The Autopilot cluster: its one node's pods' addresses are of the
	// node's own /96.
	rgn := "projects/" + p + "/locations/" + region
	aname := n("ap")
	t.Cleanup(func() { gkeDeleteCluster(t, cg, p, region, aname) })
	op, err = cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: rgn, Cluster: &containerpb.Cluster{Name: aname,
		Autopilot: &containerpb.Autopilot{Enabled: true}, Network: n("net"), Subnetwork: n("sub"), Locations: []string{zone},
		IpAllocationPolicy: &containerpb.IPAllocationPolicy{UseIpAliases: true, StackType: containerpb.StackType_IPV4_IPV6}, MasterAuth: auth}})
	if err != nil {
		t.Fatalf("CreateCluster %s: %v", aname, err)
	}
	gkeWait(t, cg, p, region, op)
	acl, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: rgn + "/clusters/" + aname})
	if err != nil {
		t.Fatal(err)
	}
	akc := gkeKubeconfig(t, acl)
	an := node(akc, nodes(akc, 1)[0])
	for x, o := range map[string]gkeNode2495{kept: by[kept], third: n3} {
		if o.r96 == an.r96 {
			t.Errorf("Autopilot node %s shares node %s's /96", an.label, x)
		}
	}
	if out, err := kubectlRun(akc, gkeEchoDeployment(1), time.Minute, "apply", "--server-side", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	out := lb5Eventually(t, "the Autopilot cluster's echo pod", func() string {
		out, _ := kubectlRun(akc, "", time.Minute, "get", "pods", "-l", "app=echo", "-o", `jsonpath={.items[0].status.podIPs[*].ip}`)
		return strings.TrimSpace(out)
	}, func(s string) bool { return len(strings.Fields(s)) == 2 })
	pa, err := netip.ParseAddr(strings.Fields(out)[1])
	if err != nil || !an.r96.Contains(pa) || !an.pod6.Contains(pa) {
		t.Errorf("the Autopilot cluster's pod %q is not of its node's /96 %s (/112 %s)", out, an.r96, an.pod6)
	}
	t.Logf("Autopilot pod %s on %s", pa, an.label)
}
