//go:build compat

package compat

import (
	"context"
	"fmt"
	"net/netip"
	"net/url"
	"os/exec"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/protobuf/proto"
)

// TestGKEDualStackCrossClusterIPv6_2483 (#2483): two dual-stack clusters
// on one EXTERNAL dual-stack subnet. Each cluster's pods take IPv6
// addresses of a /96 of the subnet that Compute Engine keeps as used, so
// a regional IPv6 address reserved afterwards (addresses.insert) is of
// another /96; each node is a dual-stack instance (instances.get) with its
// own /96. The Services' IPv6 range is a /112 of Google's
// 2600:2d00:0:4::/64 (servicesIpv6CidrBlock), the Service's IPv6
// ClusterIP of it. A pod of the second cluster reaches the first
// cluster's IPv6 forwarding rule over IPv6, TCP: the first cluster's pod
// (externalTrafficPolicy Local) sees the second cluster's pod's own IPv6
// address as the client, as on Google, where nodes and pods are on the
// VPC's IPv6. Each node's pods take their IPv6 addresses of the node's
// own /96 (#2485). Direct IPv6 traffic (#2486): cluster b's node reaches
// cluster a's node, and a dual-stack VM reaches cluster a's node and its
// pod, at their own IPv6 addresses (gkeDualStackDirectIPv6_2486).
//
// covers: compute.addresses.insert, compute.addresses.get, compute.instances.get, compute.firewalls.insert, compute.instances.insert
func TestGKEDualStackCrossClusterIPv6_2483(t *testing.T) {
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
	n := func(s string) string { return fmt.Sprintf("g6x-%s-%d", s, sfx) }
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = nets.Close() })
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = subs.Close() })
	addrs, _ := computeapi.NewAddressesRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = addrs.Close() })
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
		Name: proto.String(n("sub")), IpCidrRange: proto.String("10.81.0.0/24"), Network: proto.String("projects/" + p + "/global/networks/" + n("net")),
		StackType: proto.String("IPV4_IPV6"), Ipv6AccessType: proto.String("EXTERNAL")}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: n("sub")})
	})
	sub, err := subs.Get(ctx, &computepb.GetSubnetworkRequest{Project: p, Region: region, Subnetwork: n("sub")})
	if err != nil {
		t.Fatal(err)
	}
	subnet6 := netip.MustParsePrefix(sub.GetIpv6CidrRange())

	// The two clusters, made one after the other.
	kcs := map[string]string{}
	for _, c := range []string{"a", "b"} {
		cname := n(c)
		t.Cleanup(func() { gkeDeleteCluster(t, cg, p, zone, cname) })
		op, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: cname, InitialNodeCount: 1,
			Network: n("net"), Subnetwork: n("sub"),
			IpAllocationPolicy: &containerpb.IPAllocationPolicy{UseIpAliases: true, StackType: containerpb.StackType_IPV4_IPV6},
			MasterAuth:         &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
		if err != nil {
			t.Fatalf("CreateCluster %s: %v", cname, err)
		}
		gkeWait(t, cg, p, zone, op)
		cl, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: czone + "/clusters/" + cname})
		if err != nil {
			t.Fatal(err)
		}
		// The Services' IPv6 range: a /112 of 2600:2d00:0:4::/64.
		svc6, err := netip.ParsePrefix(cl.GetIpAllocationPolicy().GetServicesIpv6CidrBlock())
		if err != nil || svc6.Bits() != 112 || !netip.MustParsePrefix("2600:2d00:0:4::/64").Contains(svc6.Addr()) {
			t.Errorf("cluster %s's servicesIpv6CidrBlock %q, want a /112 of 2600:2d00:0:4::/64", cname, cl.GetIpAllocationPolicy().GetServicesIpv6CidrBlock())
		}
		kcs[c] = gkeKubeconfig(t, cl)
		manifest := gkeEchoDeployment(1)
		if c == "a" {
			manifest += gkeLocalDualStackService2481
		}
		if out, err := kubectlRun(kcs[c], manifest, time.Minute, "apply", "--server-side", "-f", "-"); err != nil {
			t.Fatalf("kubectl apply: %v\n%s", err, out)
		}
		if c == "a" {
			ips := lb5Eventually(t, "loc6's cluster IPs", func() string {
				out, _ := kubectlRun(kcs[c], "", time.Minute, "get", "service", "loc6", "-o", `jsonpath={.spec.clusterIPs[*]}`)
				return strings.TrimSpace(out)
			}, func(s string) bool { return len(strings.Fields(s)) == 2 })
			if a, err := netip.ParseAddr(strings.Fields(ips)[1]); err != nil || !svc6.Contains(a) {
				t.Errorf("loc6's IPv6 cluster IP %q is not of %s", ips, svc6)
			}
		}
	}
	// Each cluster's pods' /96 and each node's own /96.
	pod6, node6 := map[string]netip.Addr{}, map[string]netip.Addr{}
	podName, nodeName := map[string]string{}, map[string]string{}
	used := map[netip.Prefix]string{}
	for _, c := range []string{"a", "b"} {
		out := lb5Eventually(t, "cluster "+c+"'s echo pod", func() string {
			out, _ := kubectlRun(kcs[c], "", time.Minute, "get", "pods", "-l", "app=echo", "-o", `jsonpath={.items[0].metadata.name} {.items[0].status.podIPs[*].ip}`)
			return strings.TrimSpace(out)
		}, func(s string) bool { return len(strings.Fields(s)) == 3 })
		f := strings.Fields(out)
		podName[c] = f[0]
		a, err := netip.ParseAddr(f[2])
		if err != nil || !subnet6.Contains(a) {
			t.Fatalf("cluster %s's pod IPv6 address %q is not of %s", c, f[2], subnet6)
		}
		pod6[c] = a
		q, _ := a.Prefix(96)
		if o, ok := used[q]; ok {
			t.Errorf("cluster %s's pods share the /96 %s with %s", c, q, o)
		}
		node, _ := kubectlRun(kcs[c], "", time.Minute, "get", "nodes", "-l", "cloud.google.com/gke-nodepool", "-o", `jsonpath={.items[0].metadata.name}`)
		node = strings.TrimSpace(node)
		var nic *computepb.NetworkInterface
		lb5Eventually(t, "node "+node+" as a dual-stack instance", func() string {
			inst, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: zone, Instance: node})
			if err != nil || len(inst.GetNetworkInterfaces()) == 0 {
				return ""
			}
			nic = inst.GetNetworkInterfaces()[0]
			return nic.GetStackType()
		}, func(s string) bool { return s == "IPV4_IPV6" })
		if len(nic.GetIpv6AccessConfigs()) == 0 {
			t.Fatalf("node %s has no external IPv6 address: %v", node, nic)
		}
		na, err := netip.ParseAddr(nic.GetIpv6AccessConfigs()[0].GetExternalIpv6())
		if err != nil || !subnet6.Contains(na) {
			t.Fatalf("node %s's IPv6 address %v is not of %s", node, nic.GetIpv6AccessConfigs()[0].GetExternalIpv6(), subnet6)
		}
		nq, _ := na.Prefix(96)
		if o, ok := used[nq]; ok {
			t.Errorf("node %s's /96 %s is %s", node, nq, o)
		}
		// The pod's IPv6 address is of its node's /96 (#2485): "the
		// node's IPv6 address and all Pod IPv6 addresses originate from
		// the node's designated /96" (kubernetes-engine/docs/concepts/alias-ips).
		if nq != q {
			t.Errorf("cluster %s's pod %s is not of its node %s's /96 %s", c, a, node, nq)
		}
		used[nq] = "node " + node + "'s and its pods'"
		nodeName[c], node6[c] = node, na
	}
	// An IPv6 address reserved afterwards is of another /96.
	aname := n("a6")
	wait("the IPv6 address")(addrs.Insert(ctx, &computepb.InsertAddressRequest{Project: p, Region: region, AddressResource: &computepb.Address{
		Name: proto.String(aname), AddressType: proto.String("EXTERNAL"), IpVersion: proto.String("IPV6"), NetworkTier: proto.String("PREMIUM"),
		Subnetwork: proto.String(sub.GetSelfLink())}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return addrs.Delete(c, &computepb.DeleteAddressRequest{Project: p, Region: region, Address: aname})
	})
	ad, err := addrs.Get(ctx, &computepb.GetAddressRequest{Project: p, Region: region, Address: aname})
	if err != nil {
		t.Fatal(err)
	}
	aa, err := netip.ParseAddr(ad.GetAddress())
	if err != nil {
		t.Fatalf("the reserved address %q", ad.GetAddress())
	}
	aq, _ := aa.Prefix(96)
	if o, ok := used[aq]; ok {
		t.Errorf("the reserved IPv6 address %s overlaps %s /96 %s", aa, o, aq)
	}
	t.Logf("subnet %s: %v, reserved %s", subnet6, used, aa)

	// Cluster b's pod reaches cluster a's IPv6 rule over IPv6, and cluster
	// a's pod sees its address.
	status := lb5Eventually(t, "loc6's two addresses", func() string {
		out, _ := kubectlRun(kcs["a"], "", time.Minute, "get", "service", "loc6", "-o", `jsonpath={.status.loadBalancer.ingress[*].ip}`)
		return strings.TrimSpace(out)
	}, func(s string) bool { return len(strings.Fields(s)) == 2 })
	v6 := strings.Fields(status)[1]
	q := url.Values{"request": {"clientip"}, "protocol": {"http"}, "host": {v6}, "port": {"80"}, "tries": {"1"}}
	got := lb5Eventually(t, "cluster b's pod through cluster a's IPv6 rule", func() string {
		out, _ := kubectlRun(kcs["b"], "", time.Minute, "get", "--raw", "/api/v1/namespaces/default/pods/"+podName["b"]+":8080/proxy/dial?"+q.Encode())
		return strings.TrimSpace(out)
	}, func(s string) bool { return lb6ClientHost(s) == pod6["b"].String() })
	t.Logf("from pod %s through %s: %s", pod6["b"], v6, got)

	gkeDualStackDirectIPv6_2486(t, ctx, h, opts, n("net"), n("sub"), zone, region, subnet6, kcs, podName, nodeName, pod6, node6)
}
