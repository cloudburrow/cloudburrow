//go:build compat

package compat

import (
	"context"
	"fmt"
	"net/netip"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/protobuf/proto"
)

// TestGKEServicesAndPodRanges2546 (#2546), with the official Go clients:
//   - a cluster naming its subnet's secondary ranges for its pods and its
//     Services (clusterSecondaryRangeName, servicesSecondaryRangeName)
//     reports them, its Services take their ClusterIPs from the Services
//     range (the kubernetes Service's is its first address, a new
//     Service's is in it) and its pods their IPs from the pod range;
//   - a cluster naming none takes GKE's managed Services range,
//     34.118.224.0/20, with no secondary range for it;
//   - subnetworks.patch refuses to remove or change a secondary range a
//     cluster uses (400), and removes one no cluster uses.
//
// covers: compute.subnetworks.patch, google.container.v1.ClusterManager/CreateCluster, google.container.v1.ClusterManager/GetCluster, google.container.v1.ClusterManager/DeleteCluster
func TestGKEServicesAndPodRanges2546(t *testing.T) {
	h := New(t)
	_ = h.Endpoint(EnvCompute) // skips without it
	cg, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	sfx := time.Now().UnixNano() % 1e6
	n := func(s string) string { return fmt.Sprintf("grg-%s-%d", s, sfx) }
	wait := func(what string) func(*computeapi.Operation, error) {
		return func(op *computeapi.Operation, err error) {
			t.Helper()
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
			if err := op.Wait(ctx); err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		}
	}
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = nets.Close() })
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = subs.Close() })

	const podRange, svcRange = "10.69.0.0/16", "10.70.0.0/20"
	wait("the network")(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(n("net")), AutoCreateSubnetworks: proto.Bool(false)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: n("net")})
	})
	netRel := "projects/" + p + "/global/networks/" + n("net")
	wait("the subnetwork")(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(n("sub")), IpCidrRange: proto.String("10.68.0.0/24"), Network: proto.String(netRel),
		SecondaryIpRanges: []*computepb.SubnetworkSecondaryRange{
			{RangeName: proto.String("pods"), IpCidrRange: proto.String(podRange)},
			{RangeName: proto.String("svc"), IpCidrRange: proto.String(svcRange)},
			{RangeName: proto.String("spare"), IpCidrRange: proto.String("10.71.0.0/24")}}}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: n("sub")})
	})

	czone := "projects/" + p + "/locations/" + zone
	named, plain := n("named"), n("plain")
	deleted := map[string]bool{}
	for _, cn := range []string{named, plain} {
		cn := cn
		t.Cleanup(func() {
			if deleted[cn] {
				return
			}
			if op, err := cg.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: czone + "/clusters/" + cn}); err == nil {
				gkeWait(t, cg, p, zone, op)
			}
		})
	}
	clusters := map[string]*containerpb.Cluster{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for cn, ip := range map[string]*containerpb.IPAllocationPolicy{
		named: {UseIpAliases: true, ClusterSecondaryRangeName: "pods", ServicesSecondaryRangeName: "svc"},
		plain: {UseIpAliases: true},
	} {
		wg.Add(1)
		go func(cn string, ip *containerpb.IPAllocationPolicy) {
			defer wg.Done()
			op, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: cn, InitialNodeCount: 1,
				Network: n("net"), Subnetwork: n("sub"), IpAllocationPolicy: ip,
				MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
			if err != nil {
				t.Errorf("CreateCluster %s: %v", cn, err)
				return
			}
			gkeWait(t, cg, p, zone, op)
			c, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: czone + "/clusters/" + cn})
			if err != nil {
				t.Errorf("GetCluster %s: %v", cn, err)
				return
			}
			mu.Lock()
			clusters[cn] = c
			mu.Unlock()
		}(cn, ip)
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}

	// The ranges as reported.
	nc, pc := clusters[named], clusters[plain]
	if nc.GetClusterIpv4Cidr() != podRange || nc.GetServicesIpv4Cidr() != svcRange ||
		nc.GetIpAllocationPolicy().GetClusterSecondaryRangeName() != "pods" || nc.GetIpAllocationPolicy().GetServicesSecondaryRangeName() != "svc" ||
		nc.GetIpAllocationPolicy().GetServicesIpv4CidrBlock() != svcRange || nc.GetIpAllocationPolicy().GetClusterIpv4CidrBlock() != podRange {
		t.Errorf("the named cluster: pods %s, Services %s, %v", nc.GetClusterIpv4Cidr(), nc.GetServicesIpv4Cidr(), nc.GetIpAllocationPolicy())
	}
	if pc.GetServicesIpv4Cidr() != "34.118.224.0/20" || pc.GetIpAllocationPolicy().GetServicesSecondaryRangeName() != "" ||
		pc.GetIpAllocationPolicy().GetServicesIpv4CidrBlock() != "34.118.224.0/20" {
		t.Errorf("the plain cluster's Services range: %s, %v", pc.GetServicesIpv4Cidr(), pc.GetIpAllocationPolicy())
	}

	// The addresses the clusters give.
	in := func(what, ip, cidr string) {
		t.Helper()
		a, err := netip.ParseAddr(strings.TrimSpace(ip))
		if err != nil || !netip.MustParsePrefix(cidr).Contains(a) {
			t.Errorf("%s: %q is not in %s", what, ip, cidr)
		}
	}
	for _, c := range []struct {
		cluster        *containerpb.Cluster
		svc, kubeSvcIP string
	}{{nc, svcRange, "10.70.0.1"}, {pc, "34.118.224.0/20", "34.118.224.1"}} {
		kc := gkeKubeconfig(t, c.cluster)
		if out, err := kubectlRun(kc, "", time.Minute, "get", "service", "kubernetes", "-o", "jsonpath={.spec.clusterIP}"); err != nil || strings.TrimSpace(out) != c.kubeSvcIP {
			t.Errorf("%s: the kubernetes Service's ClusterIP %q (%v), want %s", c.cluster.GetName(), out, err, c.kubeSvcIP)
		}
		if out, err := kubectlRun(kc, "", time.Minute, "create", "service", "clusterip", "web", "--tcp=80:8080"); err != nil {
			t.Fatalf("%s: kubectl create service: %v\n%s", c.cluster.GetName(), err, out)
		}
		out, err := kubectlRun(kc, "", time.Minute, "get", "service", "web", "-o", "jsonpath={.spec.clusterIP}")
		if err != nil {
			t.Fatalf("%s: kubectl get service: %v\n%s", c.cluster.GetName(), err, out)
		}
		in(c.cluster.GetName()+": the web Service's ClusterIP", out, c.svc)
		// The pods: kube-dns's, running on the cluster's own nodes.
		var ips string
		deadline := time.Now().Add(3 * time.Minute)
		for {
			ips, _ = kubectlRun(kc, "", time.Minute, "get", "pods", "-n", "kube-system", "-l", "k8s-app=kube-dns", "-o", "jsonpath={.items[*].status.podIP}")
			if strings.TrimSpace(ips) != "" || time.Now().After(deadline) {
				break
			}
			time.Sleep(3 * time.Second)
		}
		if strings.TrimSpace(ips) == "" {
			t.Errorf("%s: kube-dns has no pod IP", c.cluster.GetName())
		}
		for _, ip := range strings.Fields(ips) {
			in(c.cluster.GetName()+": a kube-dns pod's IP", ip, c.cluster.GetClusterIpv4Cidr())
		}
	}

	// subnetworks.patch: ranges in use stay, an unused one goes.
	patch := func(ranges ...[2]string) error {
		t.Helper()
		sn, err := subs.Get(ctx, &computepb.GetSubnetworkRequest{Project: p, Region: region, Subnetwork: n("sub")})
		if err != nil {
			t.Fatalf("subnetworks.get: %v", err)
		}
		var l []*computepb.SubnetworkSecondaryRange
		for _, r := range ranges {
			l = append(l, &computepb.SubnetworkSecondaryRange{RangeName: proto.String(r[0]), IpCidrRange: proto.String(r[1])})
		}
		op, err := subs.Patch(ctx, &computepb.PatchSubnetworkRequest{Project: p, Region: region, Subnetwork: n("sub"), SubnetworkResource: &computepb.Subnetwork{
			Fingerprint: sn.Fingerprint, SecondaryIpRanges: l}})
		if err == nil {
			err = op.Wait(ctx)
		}
		return err
	}
	pods, svc, spare := [2]string{"pods", podRange}, [2]string{"svc", svcRange}, [2]string{"spare", "10.71.0.0/24"}
	managedPods := [2]string{pc.GetIpAllocationPolicy().GetClusterSecondaryRangeName(), pc.GetClusterIpv4Cidr()}
	for what, ranges := range map[string][][2]string{
		"removing the Services range":      {pods, spare, managedPods},
		"removing the pod range":           {svc, spare, managedPods},
		"removing GKE's managed pod range": {pods, svc, spare},
		"changing the Services range":      {pods, {"svc", "10.70.0.0/21"}, spare, managedPods},
	} {
		if err := patch(ranges...); computeCode(err) != 400 || !strings.Contains(fmt.Sprint(err), "already being used by") {
			t.Errorf("%s: %v, want 400 in use", what, err)
		}
	}
	if err := patch(pods, svc, managedPods); err != nil {
		t.Errorf("removing an unused range: %v", err)
	}
	sn, err := subs.Get(ctx, &computepb.GetSubnetworkRequest{Project: p, Region: region, Subnetwork: n("sub")})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range sn.GetSecondaryIpRanges() {
		got[r.GetRangeName()] = r.GetIpCidrRange()
	}
	if len(got) != 3 || got["pods"] != podRange || got["svc"] != svcRange || got[managedPods[0]] != managedPods[1] {
		t.Errorf("the subnet's secondary ranges after the patches: %v", got)
	}

	// Deleted, a cluster's ranges are free again.
	op, err := cg.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: czone + "/clusters/" + named})
	if err != nil {
		t.Fatalf("DeleteCluster: %v", err)
	}
	gkeWait(t, cg, p, zone, op)
	deleted[named] = true
	if err := patch(managedPods); err != nil {
		t.Errorf("removing the deleted cluster's ranges: %v", err)
	}
}
