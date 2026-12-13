//go:build compat

package compat

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// TestGKEAdditionalPodRanges2665 (#2665), with the official Go clients
// (container/apiv1, compute) and gcloud: a cluster on its subnet's "pods"
// range (a /24: one node of 110 pods) gets "more" as an additional pod
// range through `gcloud container clusters update
// --additional-pod-ipv4-ranges`; a pool made with `gcloud container
// node-pools create --pod-ipv4-range=extra` reports extra as its range,
// and its node's podCIDR, and its pods' addresses, are of extra; the
// cluster's -all firewall rule's sources hold every range; utilization is
// reported; a pod of extra and a pod of the default range reach each other
// with their own addresses (no masquerade); removing a range a pool uses
// is refused, and one no pool uses is removed with
// --remove-additional-pod-ipv4-ranges.
//
// covers: google.container.v1.ClusterManager/CreateCluster, google.container.v1.ClusterManager/UpdateCluster, google.container.v1.ClusterManager/CreateNodePool, google.container.v1.ClusterManager/GetCluster, google.container.v1.ClusterManager/GetNodePool, google.container.v1.ClusterManager/ListUsableSubnetworks, google.container.v1.ClusterManager/DeleteCluster
func TestGKEAdditionalPodRanges2665(t *testing.T) {
	h := New(t)
	_ = h.Endpoint(EnvCompute) // skips without it
	cg, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	sfx := time.Now().UnixNano() % 1e6
	n := func(s string) string { return fmt.Sprintf("apr-%s-%d", s, sfx) }
	gdir := t.TempDir()
	cfg := gcloudSetup(t, cli, gdir)
	conf, _ := os.ReadFile(filepath.Join(gdir, "configurations", "config_"+cfg))
	if !strings.Contains(string(conf), "container = http://") || !strings.Contains(string(conf), "compute = http://") {
		t.Fatalf("the configuration lacks the container or compute override:\n%s", conf)
	}
	run := func(args ...string) (string, error) {
		cmd := exec.Command(gcloud, append(args, "--project", p, "--quiet")...)
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+cfg,
			"CLOUDSDK_CONTAINER_USE_CLIENT_CERTIFICATE=true", "KUBECONFIG="+filepath.Join(t.TempDir(), "kubeconfig"))
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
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
	fws, _ := computeapi.NewFirewallsRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = fws.Close() })

	const podRange, moreRange, extraRange = "10.72.0.0/24", "10.73.0.0/22", "10.74.0.0/22"
	wait("the network")(nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(n("net")), AutoCreateSubnetworks: proto.Bool(false)}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: n("net")})
	})
	wait("the subnetwork")(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(n("sub")), IpCidrRange: proto.String("10.75.0.0/24"), Network: proto.String("projects/" + p + "/global/networks/" + n("net")),
		SecondaryIpRanges: []*computepb.SubnetworkSecondaryRange{
			{RangeName: proto.String("pods"), IpCidrRange: proto.String(podRange)},
			{RangeName: proto.String("more"), IpCidrRange: proto.String(moreRange)},
			{RangeName: proto.String("extra"), IpCidrRange: proto.String(extraRange)}}}}))
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: n("sub")})
	})

	czone := "projects/" + p + "/locations/" + zone
	full := czone + "/clusters/" + n("c")
	t.Cleanup(func() {
		if op, err := cg.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: full}); err == nil {
			gkeWait(t, cg, p, zone, op)
		}
	})
	op, err := cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: n("c"), InitialNodeCount: 1,
		Network: n("net"), Subnetwork: n("sub"), IpAllocationPolicy: &containerpb.IPAllocationPolicy{UseIpAliases: true, ClusterSecondaryRangeName: "pods"},
		MasterAuth: &containerpb.MasterAuth{ClientCertificateConfig: &containerpb.ClientCertificateConfig{IssueClientCertificate: true}}}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	gkeWait(t, cg, p, zone, op)

	// gcloud adds the additional range.
	if out, err := run("container", "clusters", "update", n("c"), "--zone", zone, "--additional-pod-ipv4-ranges=more"); err != nil {
		t.Fatalf("gcloud container clusters update --additional-pod-ipv4-ranges: %v\n%s", err, out)
	}
	// and makes a pool on its own range.
	if out, err := run("container", "node-pools", "create", "extra-pool", "--cluster", n("c"), "--zone", zone, "--num-nodes", "1",
		"--pod-ipv4-range=extra"); err != nil {
		t.Fatalf("gcloud container node-pools create --pod-ipv4-range: %v\n%s", err, out)
	}

	c, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: full})
	if err != nil {
		t.Fatal(err)
	}
	ip := c.GetIpAllocationPolicy()
	if got := ip.GetAdditionalPodRangesConfig().GetPodRangeNames(); len(got) != 1 || got[0] != "more" {
		t.Errorf("additionalPodRangesConfig %v, want [more]", got)
	}
	if ip.GetDefaultPodIpv4RangeUtilization() != 1 {
		t.Errorf("defaultPodIpv4RangeUtilization %v, want 1 (one /24 node of a /24)", ip.GetDefaultPodIpv4RangeUtilization())
	}
	np, err := cg.GetNodePool(ctx, &containerpb.GetNodePoolRequest{Name: full + "/nodePools/extra-pool"})
	if err != nil {
		t.Fatal(err)
	}
	if nc := np.GetNetworkConfig(); nc.GetPodRange() != "extra" || nc.GetPodIpv4CidrBlock() != extraRange || nc.GetPodIpv4RangeUtilization() != 0.25 {
		t.Errorf("extra-pool's networkConfig %v, want extra %s at 0.25", nc, extraRange)
	}
	fw, err := fws.Get(ctx, &computepb.GetFirewallRequest{Project: p, Firewall: "gke-" + c.GetName() + "-" + c.GetId()[:8] + "-all"})
	if err != nil {
		t.Fatalf("the -all rule: %v", err)
	}
	if got := strings.Join(fw.GetSourceRanges(), ","); got != podRange+","+moreRange+","+extraRange {
		t.Errorf("the -all rule's sources %s, want every pod range", got)
	}
	it := cg.ListUsableSubnetworks(ctx, &containerpb.ListUsableSubnetworksRequest{Parent: "projects/" + p})
	for {
		sn, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			t.Fatalf("ListUsableSubnetworks: %v", err)
		}
		for _, r := range sn.GetSecondaryIpRanges() {
			if strings.HasSuffix(sn.GetSubnetwork(), n("sub")) && (r.GetRangeName() == "more" || r.GetRangeName() == "extra") &&
				r.GetStatus() != containerpb.UsableSubnetworkSecondaryRange_IN_USE_SHAREABLE_POD {
				t.Errorf("range %s is %v, want IN_USE_SHAREABLE_POD", r.GetRangeName(), r.GetStatus())
			}
		}
	}

	// The removal of a range a pool uses is refused; of "more", done.
	if out, err := run("container", "clusters", "update", n("c"), "--zone", zone, "--remove-additional-pod-ipv4-ranges=extra"); err == nil {
		t.Errorf("removing a range that is no additional range succeeded:\n%s", out)
	}
	_, err = cg.UpdateCluster(ctx, &containerpb.UpdateClusterRequest{Name: full, Update: &containerpb.ClusterUpdate{
		AdditionalPodRangesConfig: &containerpb.AdditionalPodRangesConfig{PodRangeNames: []string{"pods"}}}})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("adding the default range: %v, want INVALID_ARGUMENT", err)
	}

	// On the cluster: the pool's node takes its range of extra, its pods
	// their addresses of it, and they reach the default range's pods with
	// their own addresses.
	kc := gkeKubeconfig(t, c)
	nodes := gkeNodes(t, kc, "extra-pool")
	if len(nodes) != 1 {
		t.Fatalf("extra-pool's nodes %v", nodes)
	}
	out, _ := kubectlRun(kc, "", time.Minute, "get", "node", nodes[0], "-o", "jsonpath={.spec.podCIDR}")
	extra := netip.MustParsePrefix(extraRange)
	if r, err := netip.ParsePrefix(strings.TrimSpace(out)); err != nil || r.Bits() != 24 || !extra.Contains(r.Addr()) {
		t.Errorf("extra-pool's node's podCIDR %q, want a /24 of %s", out, extraRange)
	}
	if out, err := kubectlRun(kc, `apiVersion: v1
kind: Pod
metadata: {name: srv}
spec:
  terminationGracePeriodSeconds: 1
  nodeSelector: {cloud.google.com/gke-nodepool: extra-pool}
  containers: [{name: c, image: "busybox:1.36", command: ["sh", "-c", "while true; do nc -l -p 8080 -e sh -c 'sleep 3; echo ok'; done"]}]
---
apiVersion: v1
kind: Pod
metadata: {name: cli}
spec:
  terminationGracePeriodSeconds: 1
  nodeSelector: {cloud.google.com/gke-nodepool: default-pool}
  containers: [{name: c, image: "busybox:1.36", command: ["sleep", "100000"]}]
`, time.Minute, "apply", "-f", "-"); err != nil {
		t.Fatalf("kubectl apply: %v\n%s", err, out)
	}
	waitPodRunning(t, kc, "srv")
	waitPodRunning(t, kc, "cli")
	srvIP, _ := kubectlRun(kc, "", time.Minute, "get", "pod", "srv", "-o", "jsonpath={.status.podIP}")
	cliIP, _ := kubectlRun(kc, "", time.Minute, "get", "pod", "cli", "-o", "jsonpath={.status.podIP}")
	if a, err := netip.ParseAddr(strings.TrimSpace(srvIP)); err != nil || !extra.Contains(a) {
		t.Fatalf("the extra-pool pod's address %q is not of %s", srvIP, extraRange)
	}
	if a, err := netip.ParseAddr(strings.TrimSpace(cliIP)); err != nil || !netip.MustParsePrefix(podRange).Contains(a) {
		t.Fatalf("the default-pool pod's address %q is not of %s", cliIP, podRange)
	}
	var seen, got string
	if !gkeEventually(2*time.Minute, func() bool {
		done := make(chan string, 1)
		go func() {
			o, _ := kubectlRun(kc, "", time.Minute, "exec", "cli", "--", "sh", "-c", "nc -w 10 "+strings.TrimSpace(srvIP)+" 8080 </dev/null")
			done <- o
		}()
		time.Sleep(time.Second)
		seen, _ = kubectlRun(kc, "", time.Minute, "exec", "srv", "--", "netstat", "-tn")
		got = <-done
		return strings.Contains(got, "ok") && strings.Contains(seen, strings.TrimSpace(cliIP)+":")
	}) {
		t.Errorf("the default range's pod did not reach the extra range's with its own address: reply %q, server's connections:\n%s", got, seen)
	}

	if out, err := run("container", "clusters", "update", n("c"), "--zone", zone, "--remove-additional-pod-ipv4-ranges=more"); err != nil {
		t.Fatalf("gcloud --remove-additional-pod-ipv4-ranges: %v\n%s", err, out)
	}
	c, err = cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: full})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.GetIpAllocationPolicy().GetAdditionalPodRangesConfig().GetPodRangeNames(); len(got) != 0 {
		t.Errorf("additional ranges after the removal %v", got)
	}
}

// TestTerraformContainerAdditionalPodRanges2665 (#2665): through
// `cloudburrow terraform`, a google_container_cluster on its subnet's
// "pods" range with ip_allocation_policy.additional_pod_ranges_config
// naming "more", a google_container_node_pool on the subnet's "extra"
// (network_config.pod_range) and one on a range GKE creates
// (network_config.create_pod_range with pod_range and
// pod_ipv4_cidr_block): the API reports each, the created range is a
// secondary range of the subnet until the pool goes, each pool's node takes
// its range of its pool's range; the plan stays clean and destroy removes
// all. The network is made with the compute client, outside the module, as
// the created range would otherwise show as drift on a Terraform subnet.
//
// covers: google.container.v1.ClusterManager/CreateCluster, google.container.v1.ClusterManager/CreateNodePool, google.container.v1.ClusterManager/GetCluster, google.container.v1.ClusterManager/GetNodePool, google.container.v1.ClusterManager/DeleteNodePool, google.container.v1.ClusterManager/DeleteCluster
func TestTerraformContainerAdditionalPodRanges2665(t *testing.T) {
	h := New(t)
	_ = h.Endpoint(EnvCompute) // skips without it
	c, _ := gkeClients(t, h)
	if _, err := exec.LookPath("kubectl"); err != nil {
		t.Skip("kubectl is required")
	}
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	t.Cleanup(cancel)
	m := newTFModule(t)
	sfx := time.Now().UnixNano() % 1e6
	name, net, sub := fmt.Sprintf("tfpr-%d", sfx), fmt.Sprintf("tfpr-net-%d", sfx), fmt.Sprintf("tfpr-sub-%d", sfx)
	const zone, region = "us-central1-a", "us-central1"
	const podRange, moreRange, extraRange, madeRange = "10.82.0.0/22", "10.83.0.0/22", "10.84.0.0/22", "10.86.0.0/22"
	p := m.project
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = nets.Close() })
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = subs.Close() })
	wait := func(what string, op *computeapi.Operation, err error) {
		t.Helper()
		if err == nil {
			err = op.Wait(ctx)
		}
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	op, err := nets.Insert(ctx, &computepb.InsertNetworkRequest{Project: p, NetworkResource: &computepb.Network{
		Name: proto.String(net), AutoCreateSubnetworks: proto.Bool(false)}})
	wait("the network", op, err)
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return nets.Delete(c, &computepb.DeleteNetworkRequest{Project: p, Network: net})
	})
	op, err = subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: &computepb.Subnetwork{
		Name: proto.String(sub), IpCidrRange: proto.String("10.85.0.0/24"), Network: proto.String("projects/" + p + "/global/networks/" + net),
		SecondaryIpRanges: []*computepb.SubnetworkSecondaryRange{
			{RangeName: proto.String("pods"), IpCidrRange: proto.String(podRange)},
			{RangeName: proto.String("more"), IpCidrRange: proto.String(moreRange)},
			{RangeName: proto.String("extra"), IpCidrRange: proto.String(extraRange)}}}})
	wait("the subnetwork", op, err)
	later(t, func(c context.Context) (*computeapi.Operation, error) {
		return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: sub})
	})
	clusterName := "projects/" + p + "/locations/" + zone + "/clusters/" + name
	t.Cleanup(func() {
		if _, err := c.GetCluster(context.Background(), &containerpb.GetClusterRequest{Name: clusterName}); err == nil {
			if op, err := c.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: clusterName}); err == nil {
				gkeWait(t, c, p, zone, op)
			}
		}
	})
	m.write(fmt.Sprintf(`
resource "google_container_cluster" "c" {
  project                  = %[1]q
  name                     = %[2]q
  location                 = %[3]q
  network                  = %[4]q
  subnetwork               = %[5]q
  remove_default_node_pool = true
  initial_node_count       = 1
  deletion_protection      = false
  ip_allocation_policy {
    cluster_secondary_range_name = "pods"
    additional_pod_ranges_config {
      pod_range_names = ["more"]
    }
  }
  master_auth {
    client_certificate_config {
      issue_client_certificate = true
    }
  }
}
resource "google_container_node_pool" "own" {
  project    = %[1]q
  name       = "own"
  location   = %[3]q
  cluster    = google_container_cluster.c.name
  node_count = 1
  network_config {
    pod_range = "extra"
  }
}
resource "google_container_node_pool" "made" {
  project    = %[1]q
  name       = "made"
  location   = %[3]q
  cluster    = google_container_cluster.c.name
  node_count = 1
  network_config {
    create_pod_range    = true
    pod_range           = "made-pods"
    pod_ipv4_cidr_block = %[6]q
  }
  depends_on = [google_container_node_pool.own]
}
`, p, name, zone, net, sub, madeRange))
	m.must("init", "-input=false", "-no-color")
	m.apply()

	got, err := c.GetCluster(ctx, &containerpb.GetClusterRequest{Name: clusterName})
	if err != nil {
		t.Fatal(err)
	}
	if r := got.GetIpAllocationPolicy().GetAdditionalPodRangesConfig().GetPodRangeNames(); len(r) != 1 || r[0] != "more" {
		t.Errorf("additionalPodRangesConfig %v, want [more]", r)
	}
	ranges := func() map[string]string {
		s, err := subs.Get(ctx, &computepb.GetSubnetworkRequest{Project: p, Region: region, Subnetwork: sub})
		if err != nil {
			t.Fatalf("the subnetwork: %v", err)
		}
		out := map[string]string{}
		for _, r := range s.GetSecondaryIpRanges() {
			out[r.GetRangeName()] = r.GetIpCidrRange()
		}
		return out
	}
	if r := ranges(); r["made-pods"] != madeRange {
		t.Errorf("the subnet's secondary ranges %v, want made-pods %s", r, madeRange)
	}
	kc := gkeKubeconfig(t, got)
	for _, pool := range []struct{ name, rng, cidr string }{{"own", "extra", extraRange}, {"made", "made-pods", madeRange}} {
		np, err := c.GetNodePool(ctx, &containerpb.GetNodePoolRequest{Name: clusterName + "/nodePools/" + pool.name})
		if err != nil {
			t.Fatal(err)
		}
		if nc := np.GetNetworkConfig(); nc.GetPodRange() != pool.rng || nc.GetPodIpv4CidrBlock() != pool.cidr {
			t.Errorf("pool %s's networkConfig %v, want %s %s", pool.name, nc, pool.rng, pool.cidr)
		}
		nodes := gkeNodes(t, kc, pool.name)
		if len(nodes) != 1 {
			t.Fatalf("pool %s's nodes %v, want 1", pool.name, nodes)
		}
		out, _ := kubectlRun(kc, "", time.Minute, "get", "node", nodes[0], "-o", "jsonpath={.spec.podCIDR}")
		if r, err := netip.ParsePrefix(strings.TrimSpace(out)); err != nil || !netip.MustParsePrefix(pool.cidr).Contains(r.Addr()) {
			t.Errorf("pool %s's node's podCIDR %q, want a range of %s", pool.name, out, pool.cidr)
		}
	}
	gkePlanClean(t, m)
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := c.GetCluster(ctx, &containerpb.GetClusterRequest{Name: clusterName}); err == nil {
		t.Errorf("the cluster survived destroy")
	}
	if r := ranges(); r["made-pods"] != "" {
		t.Errorf("the range GKE made for the pool survived it: %v", r)
	}
}
