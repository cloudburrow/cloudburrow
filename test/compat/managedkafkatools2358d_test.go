//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	"google.golang.org/grpc/codes"
)

// mkFullJSON is a cluster's FULL view through the discovery-based client,
// as JSON.
func mkFullJSON(t *testing.T, ctx context.Context, h *Harness, name string) string {
	t.Helper()
	c, err := mkDiscovery(t, h).Projects.Locations.Clusters.Get(name).View("CLUSTER_VIEW_FULL").Context(ctx).Do()
	if err != nil {
		t.Fatalf("clusters.get FULL %s: %v", name, err)
	}
	b, _ := json.Marshal(c)
	return string(b)
}

// TestGcloudManagedKafkaPublicClusterAndDisk (#2358 round 4): gcloud
// managed-kafka clusters create with --public-cluster,
// --allowed-source-ip-ranges and --broker-disk, as Google's public
// cluster and disk guides run it; --public-cluster without ranges is
// refused by gcloud itself; clusters update --allowed-source-ip-ranges and
// --broker-disk change them, a smaller disk is refused, and
// --no-public-cluster clears the setting. The discovery-based client
// checks each step.
//
// covers: google.cloud.managedkafka.v1.ManagedKafka/CreateCluster, google.cloud.managedkafka.v1.ManagedKafka/GetCluster, google.cloud.managedkafka.v1.ManagedKafka/UpdateCluster, google.cloud.managedkafka.v1.ManagedKafka/DeleteCluster
func TestGcloudManagedKafkaPublicClusterAndDisk(t *testing.T) {
	h := New(t)
	run, project := gcloudManagedKafka(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	gc := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	id := fmt.Sprintf("gc-pub-%d", time.Now().UnixNano()%1e6)
	loc := "--location=us-central1"
	name := "projects/" + project + "/locations/us-central1/clusters/" + id
	t.Cleanup(func() { _, _ = run("managed-kafka", "clusters", "delete", id, loc) })
	base := []string{"managed-kafka", "clusters", "create", id, loc, "--cpu=3", "--memory=3GiB",
		"--subnets=projects/" + project + "/regions/us-central1/subnetworks/default"}
	if out, err := run(append(base, "--public-cluster")...); err == nil || !strings.Contains(out, "allowed-source-ip-ranges") {
		t.Fatalf("--public-cluster without ranges: %v\n%s", err, out)
	}
	if out, err := run(append(base, "--broker-disk=50GiB")...); err == nil {
		t.Fatalf("--broker-disk=50GiB: no error\n%s", out)
	}
	gc(append(base, "--public-cluster", "--allowed-source-ip-ranges=203.0.113.0/24,198.51.100.0/24", "--broker-disk=200GiB")...)
	js := mkFullJSON(t, ctx, h, name)
	for _, want := range []string{`"allowedSourceIpRanges":["203.0.113.0/24","198.51.100.0/24"]`, `"brokerCapacityConfig":{"diskSizeGib":"200"}`,
		`"brokerDiskSizeGib":"200"`, `"publicClusterDetails"`} {
		if !strings.Contains(js, want) {
			t.Errorf("after create, the cluster has no %s: %s", want, js)
		}
	}
	if out := gc("managed-kafka", "clusters", "describe", id, loc, "--format=value(gcpConfig.accessConfig.publicClusterConfig.allowedSourceIpRanges)"); !strings.Contains(out, "203.0.113.0/24") {
		t.Errorf("describe = %q", out)
	}
	// Round 5: the discovery DNS record, as view-cluster shows it.
	if out := gc("managed-kafka", "clusters", "describe", id, loc, "--format=value(publicClusterDetails.discoveryDnsRecords)"); strings.TrimSpace(out) != "discovery-1."+id+".us-central1.managedkafka."+project+".cloud.goog" {
		t.Errorf("describe's discoveryDnsRecords = %q", out)
	}
	// And a private range is refused.
	if out, err := run("managed-kafka", "clusters", "update", id, loc, "--allowed-source-ip-ranges=100.64.0.0/16"); err == nil {
		t.Errorf("--allowed-source-ip-ranges=100.64.0.0/16: no error\n%s", out)
	}
	gc("managed-kafka", "clusters", "update", id, loc, "--allowed-source-ip-ranges=198.51.100.0/24", "--broker-disk=300")
	js = mkFullJSON(t, ctx, h, name)
	if !strings.Contains(js, `"allowedSourceIpRanges":["198.51.100.0/24"]`) || !strings.Contains(js, `"brokerDiskSizeGib":"300"`) || !strings.Contains(js, `"networkConfigs"`) {
		t.Errorf("after update: %s", js)
	}
	if out, err := run("managed-kafka", "clusters", "update", id, loc, "--broker-disk=250GiB"); err == nil {
		t.Errorf("a smaller disk: no error\n%s", out)
	}
	gc("managed-kafka", "clusters", "update", id, loc, "--no-public-cluster")
	if js = mkFullJSON(t, ctx, h, name); strings.Contains(js, "publicCluster") {
		t.Errorf("after --no-public-cluster: %s", js)
	}
	gc("managed-kafka", "clusters", "delete", id, loc)
}

// TestTerraformManagedKafkaPublicClusterAndDisk (#2358 round 4):
// google_managed_kafka_cluster with
// gcp_config.access_config.public_cluster_config and
// broker_capacity_config.disk_size_gib applies, plans clean, updates the
// ranges and the disk in place (update masks gcpConfig and
// brokerCapacityConfig), and destroys.
//
// covers: google.cloud.managedkafka.v1.ManagedKafka/CreateCluster, google.cloud.managedkafka.v1.ManagedKafka/GetCluster, google.cloud.managedkafka.v1.ManagedKafka/UpdateCluster, google.cloud.managedkafka.v1.ManagedKafka/DeleteCluster
func TestTerraformManagedKafkaPublicClusterAndDisk(t *testing.T) {
	h := New(t)
	g := mkClients(t, h)["grpc"]
	m := newTFModule(t)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	id := fmt.Sprintf("tf-pub-%d", time.Now().UnixNano()%1e6)
	name := "projects/" + m.project + "/locations/us-central1/clusters/" + id
	module := func(ranges string, disk int) string {
		return fmt.Sprintf(`
resource "google_managed_kafka_cluster" "c" {
  project    = %q
  cluster_id = %q
  location   = "us-central1"
  capacity_config {
    vcpu_count   = 3
    memory_bytes = 3221225472
  }
  gcp_config {
    access_config {
      network_configs {
        subnet = "projects/%s/regions/us-central1/subnetworks/default"
      }
      public_cluster_config {
        allowed_source_ip_ranges = [%s]
      }
    }
  }
  broker_capacity_config {
    disk_size_gib = "%d"
  }
  rebalance_config {
    mode = "NO_REBALANCE"
  }
}
output "external" {
  value = google_managed_kafka_cluster.c.public_cluster_details[0].external_ip_addresses
}
output "discovery" {
  value = google_managed_kafka_cluster.c.public_cluster_details[0].discovery_dns_records
}
`, m.project, id, m.project, ranges, disk)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		if op, err := g.DeleteCluster(ctx, &mkpb.DeleteClusterRequest{Name: name}); err == nil {
			_ = op.Wait(ctx)
		}
	})
	m.write(module(`"203.0.113.0/24"`, 200))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	js := mkFullJSON(t, ctx, h, name)
	if !strings.Contains(js, `"allowedSourceIpRanges":["203.0.113.0/24"]`) || !strings.Contains(js, `"brokerDiskSizeGib":"200"`) {
		t.Fatalf("after apply: %s", js)
	}
	if out := m.stdout("output", "-json", "external"); !strings.Contains(out, ".") {
		t.Errorf("public_cluster_details external_ip_addresses = %s", out)
	}
	// Round 5: Google's discovery DNS record.
	if out := m.stdout("output", "-json", "discovery"); !strings.Contains(out, `"discovery-1.`+id+`.us-central1.managedkafka.`+m.project+`.cloud.goog"`) {
		t.Errorf("public_cluster_details discovery_dns_records = %s", out)
	}
	m.planClean()
	m.write(module(`"203.0.113.0/24", "198.51.100.0/24"`, 300))
	m.apply()
	js = mkFullJSON(t, ctx, h, name)
	if !strings.Contains(js, `"allowedSourceIpRanges":["203.0.113.0/24","198.51.100.0/24"]`) || !strings.Contains(js, `"brokerDiskSizeGib":"300"`) {
		t.Errorf("after the update: %s", js)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := g.GetCluster(ctx, &mkpb.GetClusterRequest{Name: name}); mkCode(err) != codes.NotFound {
		t.Errorf("GetCluster after destroy = %v, want NOT_FOUND", err)
	}
}
