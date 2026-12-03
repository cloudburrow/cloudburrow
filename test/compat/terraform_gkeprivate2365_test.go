//go:build compat

package compat

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/container/apiv1/containerpb"
)

// TestTerraformContainerPrivateCluster2365 (#2365): a
// google_container_cluster with private_cluster_config
// (enable_private_nodes, master_ipv4_cidr_block) applies through
// `cloudburrow terraform` with egress to Google blocked; the official
// clients read back the private endpoint in the range and GKE's -master
// rule from it in the network; the plan is clean; destroy removes the
// cluster and its rules.
// covers: google.container.v1.ClusterManager/CreateCluster, google.container.v1.ClusterManager/GetCluster, google.container.v1.ClusterManager/DeleteCluster, compute.firewalls.get
func TestTerraformContainerPrivateCluster2365(t *testing.T) {
	h := New(t)
	c, _ := gkeClients(t, h) // skips without CLOUDBURROW_TEST_GKE
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 14*time.Minute)
	t.Cleanup(cancel)
	m := newTFModule(t)
	name := fmt.Sprintf("tfpriv-%d", time.Now().UnixNano()%1e6)
	const zone, master = "us-central1-a", "172.16.12.0/28"
	clusterName := "projects/" + m.project + "/locations/" + zone + "/clusters/" + name
	t.Cleanup(func() {
		if _, err := c.GetCluster(context.Background(), &containerpb.GetClusterRequest{Name: clusterName}); err == nil {
			if op, err := c.DeleteCluster(context.Background(), &containerpb.DeleteClusterRequest{Name: clusterName}); err == nil {
				gkeWait(t, c, m.project, zone, op)
			}
		}
	})
	m.write(fmt.Sprintf(`
resource "google_container_cluster" "c" {
  project             = %[1]q
  name                = %[2]q
  location            = %[3]q
  initial_node_count  = 1
  deletion_protection = false
  private_cluster_config {
    enable_private_nodes   = true
    master_ipv4_cidr_block = %[4]q
  }
  master_auth {
    client_certificate_config {
      issue_client_certificate = true
    }
  }
}
output "private_endpoint" {
  value = google_container_cluster.c.private_cluster_config[0].private_endpoint
}
`, m.project, name, zone, master))
	m.must("init", "-input=false", "-no-color")
	m.apply()

	got, err := c.GetCluster(ctx, &containerpb.GetClusterRequest{Name: clusterName})
	if err != nil {
		t.Fatalf("the cluster Terraform made: %v", err)
	}
	pc := got.GetPrivateClusterConfig()
	if !pc.GetEnablePrivateNodes() || pc.GetMasterIpv4CidrBlock() != master || !strings.HasPrefix(pc.GetPrivateEndpoint(), "172.16.12.") {
		t.Fatalf("the cluster's privateClusterConfig: %v", pc)
	}
	if out, err := m.tf("output", "-raw", "private_endpoint"); err != nil || strings.TrimSpace(out) != pc.GetPrivateEndpoint() {
		t.Errorf("Terraform's private_endpoint = %q (%v), want %s", out, err, pc.GetPrivateEndpoint())
	}
	fws, err := computeapi.NewFirewallsRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fws.Close() })
	rule := "gke-" + name + "-" + got.GetId()[:8] + "-master"
	f, err := fws.Get(ctx, &computepb.GetFirewallRequest{Project: m.project, Firewall: rule})
	if err != nil || strings.Join(f.GetSourceRanges(), ",") != master || !strings.HasSuffix(f.GetNetwork(), "/networks/default") {
		var names []string
		it := fws.List(ctx, &computepb.ListFirewallsRequest{Project: m.project})
		for {
			x, err := it.Next()
			if err != nil {
				break
			}
			names = append(names, x.GetName())
		}
		t.Fatalf("GKE's -master rule %s: %v, %v (the project's rules: %v; the cluster's network %q)", rule, f, err, names, got.GetNetworkConfig().GetNetwork())
	}
	gkePlanClean(t, m)

	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := c.GetCluster(ctx, &containerpb.GetClusterRequest{Name: clusterName}); err == nil {
		t.Errorf("the cluster survived destroy")
	}
	if _, err := fws.Get(ctx, &computepb.GetFirewallRequest{Project: m.project, Firewall: rule}); err == nil {
		t.Errorf("GKE's -master rule survived the cluster")
	}
}
