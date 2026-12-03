//go:build compat

package compat

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// TestGcloudContainerAuthorizedNetworksAndGlobalAccess2365 (#2365, round
// 3): gcloud, configured by gcloud-setup, egress to Google blocked, makes
// a private cluster with `--enable-master-authorized-networks
// --master-authorized-networks` and `--enable-master-global-access`,
// whose describe shows the blocks, global access and GKE's peering;
// `clusters update` replaces the blocks, turns global access off and the
// private endpoint on (the cluster's endpoint becomes the private one);
// more than 100 blocks are refused.
// covers: google.container.v1.ClusterManager/CreateCluster, google.container.v1.ClusterManager/GetCluster, google.container.v1.ClusterManager/UpdateCluster, google.container.v1.ClusterManager/DeleteCluster
func TestGcloudContainerAuthorizedNetworksAndGlobalAccess2365(t *testing.T) {
	h := New(t)
	g, _ := gkeClients(t, h) // skips without CLOUDBURROW_TEST_GKE
	computeOpts(t, h)        // skips without CLOUDBURROW_TEST_COMPUTE
	shardEndpoint(h, "CLOUDBURROW_TEST_GKE_SERVICEUSAGE", EnvServiceUsage)
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	gdir := t.TempDir()
	name := gcloudSetup(t, cli, gdir)
	run := func(args ...string) (string, error) {
		cmd := exec.Command(gcloud, append(args, "--project", h.Project(), "--quiet")...)
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name,
			"CLOUDSDK_CONTAINER_USE_CLIENT_CERTIFICATE=true", "KUBECONFIG="+filepath.Join(t.TempDir(), "kubeconfig"))
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	gc := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	const zone, master = "us-central1-c", "172.16.13.0/28"
	cluster := fmt.Sprintf("gc-an-%d", time.Now().UnixNano()%1e6)
	full := "projects/" + h.Project() + "/locations/" + zone + "/clusters/" + cluster
	t.Cleanup(func() {
		if op, err := g.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: full}); err == nil {
			gkeWait(t, g, h.Project(), zone, op)
		}
	})
	gc("container", "clusters", "create", cluster, "--zone", zone, "--num-nodes", "1", "--issue-client-certificate",
		"--enable-ip-alias", "--enable-private-nodes", "--master-ipv4-cidr", master, "--enable-master-global-access",
		"--enable-master-authorized-networks", "--master-authorized-networks", "127.0.0.1/32,10.70.0.0/24")
	describe := func(format string) string {
		return strings.TrimSpace(gc("container", "clusters", "describe", cluster, "--zone", zone, "--format="+format))
	}
	got := strings.Split(describe("value(masterAuthorizedNetworksConfig.enabled,masterAuthorizedNetworksConfig.cidrBlocks[].cidrBlock.list(),privateClusterConfig.masterGlobalAccessConfig.enabled,privateClusterConfig.peeringName)"), "\t")
	if len(got) != 4 || got[0] != "True" || got[1] != "127.0.0.1/32,10.70.0.0/24" || got[2] != "True" || !strings.HasPrefix(got[3], "gke-n") {
		t.Fatalf("describe after create: %q", got)
	}
	gc("container", "clusters", "update", cluster, "--zone", zone, "--enable-master-authorized-networks", "--master-authorized-networks", "127.0.0.1/32,192.0.2.0/24")
	if b := describe("value(masterAuthorizedNetworksConfig.cidrBlocks[].cidrBlock.list())"); b != "127.0.0.1/32,192.0.2.0/24" {
		t.Errorf("the blocks after update: %q", b)
	}
	gc("container", "clusters", "update", cluster, "--zone", zone, "--no-enable-master-global-access")
	if ga := describe("value(privateClusterConfig.masterGlobalAccessConfig.enabled)"); ga == "True" {
		t.Errorf("global access after --no-enable-master-global-access: %q", ga)
	}
	gc("container", "clusters", "update", cluster, "--zone", zone, "--enable-private-endpoint")
	ep := strings.Split(describe("value(endpoint,privateClusterConfig.privateEndpoint,privateClusterConfig.enablePrivateEndpoint)"), "\t")
	if len(ep) != 3 || ep[0] != ep[1] || !strings.HasPrefix(ep[0], "172.16.13.") || ep[2] != "True" {
		t.Errorf("with the private endpoint on: %q", ep)
	}
	var many []string
	for i := 0; i < 101; i++ {
		many = append(many, fmt.Sprintf("10.80.%d.0/24", i))
	}
	if out, err := run("container", "clusters", "update", cluster, "--zone", zone, "--enable-master-authorized-networks",
		"--master-authorized-networks", strings.Join(many, ",")); err == nil {
		t.Errorf("101 authorized networks were taken:\n%s", out)
	}
	gc("container", "clusters", "delete", cluster, "--zone", zone)
}

// TestTerraformContainerAuthorizedNetworks2365 (#2365, round 3): a
// google_container_cluster with master_authorized_networks_config and
// private_cluster_config's master_global_access_config applies through
// `cloudburrow terraform` with egress to Google blocked; the official
// client reads back the blocks, global access and GKE's peering; the plan
// is clean; a changed block list applies in place; destroy removes it.
// covers: google.container.v1.ClusterManager/CreateCluster, google.container.v1.ClusterManager/GetCluster, google.container.v1.ClusterManager/UpdateCluster, google.container.v1.ClusterManager/DeleteCluster
func TestTerraformContainerAuthorizedNetworks2365(t *testing.T) {
	h := New(t)
	c, _ := gkeClients(t, h) // skips without CLOUDBURROW_TEST_GKE
	computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	t.Cleanup(cancel)
	m := newTFModule(t)
	name := fmt.Sprintf("tfan-%d", time.Now().UnixNano()%1e6)
	const zone, master = "us-central1-a", "172.16.14.0/28"
	clusterName := "projects/" + m.project + "/locations/" + zone + "/clusters/" + name
	t.Cleanup(func() {
		if _, err := c.GetCluster(context.Background(), &containerpb.GetClusterRequest{Name: clusterName}); err == nil {
			if op, err := c.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: clusterName}); err == nil {
				gkeWait(t, c, m.project, zone, op)
			}
		}
	})
	module := func(blocks string) string {
		return fmt.Sprintf(`
resource "google_container_cluster" "c" {
  project             = %[1]q
  name                = %[2]q
  location            = %[3]q
  initial_node_count  = 1
  deletion_protection = false
  private_cluster_config {
    enable_private_nodes   = true
    master_ipv4_cidr_block = %[4]q
    master_global_access_config {
      enabled = true
    }
  }
  master_authorized_networks_config {
%[5]s
  }
  master_auth {
    client_certificate_config {
      issue_client_certificate = true
    }
  }
}
`, m.project, name, zone, master, blocks)
	}
	block := func(cidr, display string) string {
		return fmt.Sprintf("    cidr_blocks {\n      cidr_block   = %q\n      display_name = %q\n    }\n", cidr, display)
	}
	m.write(module(block("127.0.0.1/32", "this machine")))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	get := func() *containerpb.Cluster {
		t.Helper()
		got, err := c.GetCluster(ctx, &containerpb.GetClusterRequest{Name: clusterName})
		if err != nil {
			t.Fatalf("the cluster Terraform made: %v", err)
		}
		return got
	}
	got := get()
	a := got.GetMasterAuthorizedNetworksConfig()
	if !a.GetEnabled() || len(a.GetCidrBlocks()) != 1 || a.GetCidrBlocks()[0].GetCidrBlock() != "127.0.0.1/32" || a.GetCidrBlocks()[0].GetDisplayName() != "this machine" ||
		!got.GetPrivateClusterConfig().GetMasterGlobalAccessConfig().GetEnabled() || got.GetPrivateClusterConfig().GetPeeringName() == "" {
		t.Fatalf("the cluster: authorized networks %v, privateClusterConfig %v", a, got.GetPrivateClusterConfig())
	}
	gkePlanClean(t, m)
	m.write(module(block("127.0.0.1/32", "this machine") + block("10.72.0.0/16", "office")))
	m.apply()
	// The provider keeps cidr_blocks as a set: their order is its own.
	have := map[string]string{}
	for _, b := range get().GetMasterAuthorizedNetworksConfig().GetCidrBlocks() {
		have[b.GetCidrBlock()] = b.GetDisplayName()
	}
	if len(have) != 2 || have["10.72.0.0/16"] != "office" || have["127.0.0.1/32"] != "this machine" {
		t.Errorf("the blocks after the change: %v", have)
	}
	if got2 := get(); got2.GetId() != got.GetId() {
		t.Errorf("the change re-created the cluster (%s, then %s)", got.GetId(), got2.GetId())
	}
	gkePlanClean(t, m)
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := c.GetCluster(ctx, &containerpb.GetClusterRequest{Name: clusterName}); err == nil {
		t.Errorf("the cluster survived destroy")
	}
}

// TestGKEDualStackIPv6AllRule2365 (#2365, round 3): with the official Go
// clients, a dual-stack cluster (ipAllocationPolicy.stackType IPV4_IPV6)
// on a dual-stack subnet reports the subnet's IPv6 range as
// subnetIpv6CidrBlock, and GKE's gke-CLUSTER-HASH-ipv6-all rule allows
// tcp, udp, sctp, icmpv6 (58), esp and ah from it to the node tag; it is
// removed with the cluster. A dual-stack cluster on an IPv4 subnet is
// refused.
// covers: google.container.v1.ClusterManager/CreateCluster, compute.firewalls.get
func TestGKEDualStackIPv6AllRule2365(t *testing.T) {
	h := New(t)
	cg, _ := gkeClients(t, h)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	t.Cleanup(cancel)
	p := h.Project()
	const zone, region = "us-central1-a", "us-central1"
	sfx := time.Now().UnixNano() % 1e6
	n := func(s string) string { return fmt.Sprintf("gds-%s-%d", s, sfx) }
	nets, _ := computeapi.NewNetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = nets.Close() })
	subs, _ := computeapi.NewSubnetworksRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = subs.Close() })
	fws, _ := computeapi.NewFirewallsRESTClient(ctx, opts...)
	t.Cleanup(func() { _ = fws.Close() })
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
	netRel := "projects/" + p + "/global/networks/" + n("net")
	for _, s := range []struct{ name, cidr, stack string }{{n("ds"), "10.73.0.0/24", "IPV4_IPV6"}, {n("v4"), "10.74.0.0/24", ""}} {
		sub := &computepb.Subnetwork{Name: proto.String(s.name), IpCidrRange: proto.String(s.cidr), Network: proto.String(netRel)}
		if s.stack != "" {
			sub.StackType, sub.Ipv6AccessType = proto.String(s.stack), proto.String("INTERNAL")
		}
		wait("the subnetwork " + s.name)(subs.Insert(ctx, &computepb.InsertSubnetworkRequest{Project: p, Region: region, SubnetworkResource: sub}))
		name := s.name
		later(t, func(c context.Context) (*computeapi.Operation, error) {
			return subs.Delete(c, &computepb.DeleteSubnetworkRequest{Project: p, Region: region, Subnetwork: name})
		})
	}
	czone := "projects/" + p + "/locations/" + zone
	cname := n("c")
	t.Cleanup(func() {
		if op, err := cg.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: czone + "/clusters/" + cname}); err == nil {
			gkeWait(t, cg, p, zone, op)
		}
	})
	create := func(name, sub string) (*containerpb.Operation, error) {
		return cg.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: czone, Cluster: &containerpb.Cluster{Name: name, InitialNodeCount: 1,
			Network: n("net"), Subnetwork: sub,
			IpAllocationPolicy: &containerpb.IPAllocationPolicy{UseIpAliases: true, StackType: containerpb.StackType_IPV4_IPV6}}})
	}
	if _, err := create(cname+"-x", n("v4")); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a dual-stack cluster on an IPv4 subnet: %v", err)
	}
	op, err := create(cname, n("ds"))
	if err != nil {
		t.Fatal(err)
	}
	gkeWait(t, cg, p, zone, op)
	c, err := cg.GetCluster(ctx, &containerpb.GetClusterRequest{Name: czone + "/clusters/" + cname})
	if err != nil {
		t.Fatal(err)
	}
	sub, err := subs.Get(ctx, &computepb.GetSubnetworkRequest{Project: p, Region: region, Subnetwork: n("ds")})
	if err != nil {
		t.Fatal(err)
	}
	v6 := sub.GetIpv6CidrRange()
	if v6 == "" || c.GetIpAllocationPolicy().GetSubnetIpv6CidrBlock() != v6 {
		t.Fatalf("subnetIpv6CidrBlock %q, the subnet's IPv6 range %q", c.GetIpAllocationPolicy().GetSubnetIpv6CidrBlock(), v6)
	}
	prefix := "gke-" + cname + "-" + c.GetId()[:8]
	f, err := fws.Get(ctx, &computepb.GetFirewallRequest{Project: p, Firewall: prefix + "-ipv6-all"})
	if err != nil {
		t.Fatalf("the -ipv6-all rule: %v", err)
	}
	var protos []string
	for _, a := range f.GetAllowed() {
		protos = append(protos, a.GetIPProtocol())
	}
	if strings.Join(f.GetSourceRanges(), ",") != v6 || strings.Join(protos, ",") != "tcp,udp,sctp,58,esp,ah" ||
		strings.Join(f.GetTargetTags(), ",") != prefix+"-node" || f.GetPriority() != 1000 {
		t.Errorf("-ipv6-all: sources %v, protocols %v, targets %v, priority %d", f.GetSourceRanges(), protos, f.GetTargetTags(), f.GetPriority())
	}
	op, err = cg.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: czone + "/clusters/" + cname})
	if err != nil {
		t.Fatal(err)
	}
	gkeWait(t, cg, p, zone, op)
	if _, err := fws.Get(ctx, &computepb.GetFirewallRequest{Project: p, Firewall: prefix + "-ipv6-all"}); err == nil {
		t.Errorf("-ipv6-all outlived the cluster")
	}
}
