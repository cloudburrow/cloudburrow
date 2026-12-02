//go:build compat

package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	mkpb "cloud.google.com/go/managedkafka/apiv1/managedkafkapb"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kerr"
	"google.golang.org/grpc/codes"
)

// gcloudManagedKafka is an isolated gcloud configured by `cloudburrow
// gcloud-setup`, whose managedkafka override is the harness's endpoint.
func gcloudManagedKafka(t *testing.T, h *Harness) (func(args ...string) (string, error), string) {
	t.Helper()
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	h.Endpoint(EnvManagedKafka)
	out, _ := exec.Command(cli, append([]string{"status", "--format", "json"}, cliArgs()...)...).Output()
	var st struct{ Project string }
	if err := json.Unmarshal(out, &st); err != nil || st.Project == "" {
		t.Fatalf("status gave no project: %s", out)
	}
	gdir := t.TempDir()
	name := gcloudSetup(t, cli, gdir)
	if conf, _ := os.ReadFile(filepath.Join(gdir, "configurations", "config_"+name)); !strings.Contains(string(conf), "managedkafka = http://") {
		t.Fatalf("the configuration has no managedkafka override:\n%s", conf)
	}
	return func(args ...string) (string, error) {
		cmd := exec.Command(gcloud, append(args, "--quiet", "--project", st.Project)...)
		cmd.Env = append(gcloudTargetEnv(os.Environ()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}, st.Project
}

// TestGcloudManagedKafka (#2358): gcloud managed-kafka, configured by
// `cloudburrow gcloud-setup` alone: clusters create (waiting for the
// operation), describe with the bootstrap address gcloud makes, list,
// update; topics create, describe, list, update and delete; a consumer
// group a Kafka client committed through the cluster's listener,
// described, listed, its offsets set from a file, and deleted; and the
// cluster deleted. The official client checks each step.
//
// covers: google.cloud.managedkafka.v1.ManagedKafka/CreateCluster, google.cloud.managedkafka.v1.ManagedKafka/GetCluster, google.cloud.managedkafka.v1.ManagedKafka/ListClusters, google.cloud.managedkafka.v1.ManagedKafka/UpdateCluster, google.cloud.managedkafka.v1.ManagedKafka/DeleteCluster, google.cloud.managedkafka.v1.ManagedKafka/CreateTopic, google.cloud.managedkafka.v1.ManagedKafka/GetTopic, google.cloud.managedkafka.v1.ManagedKafka/ListTopics, google.cloud.managedkafka.v1.ManagedKafka/UpdateTopic, google.cloud.managedkafka.v1.ManagedKafka/DeleteTopic, google.cloud.managedkafka.v1.ManagedKafka/ListConsumerGroups, google.cloud.managedkafka.v1.ManagedKafka/GetConsumerGroup, google.cloud.managedkafka.v1.ManagedKafka/UpdateConsumerGroup, google.cloud.managedkafka.v1.ManagedKafka/DeleteConsumerGroup
func TestGcloudManagedKafka(t *testing.T) {
	h := New(t)
	run, project := gcloudManagedKafka(t, h)
	g := mkClients(t, h)["grpc"]
	// A cluster takes minutes to create: longer than h.Context.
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
	id := fmt.Sprintf("gc-mk-%d", time.Now().UnixNano()%1e6)
	loc := "--location=us-central1"
	name := "projects/" + project + "/locations/us-central1/clusters/" + id
	t.Cleanup(func() { _, _ = run("managed-kafka", "clusters", "delete", id, loc) })
	gc("managed-kafka", "clusters", "create", id, loc, "--cpu=3", "--memory=3GiB",
		"--subnets=projects/"+project+"/regions/us-central1/subnetworks/default", "--labels=env=a")
	cl, err := g.GetCluster(ctx, &mkpb.GetClusterRequest{Name: name})
	if err != nil || cl.GetState() != mkpb.Cluster_ACTIVE || cl.GetLabels()["env"] != "a" || cl.GetCapacityConfig().GetMemoryBytes() != 3<<30 ||
		cl.GetRebalanceConfig().GetMode() != mkpb.RebalanceConfig_AUTO_REBALANCE_ON_SCALE_UP {
		t.Fatalf("after create, GetCluster = %v, %v", cl, err)
	}
	var desc struct {
		BootstrapAddress string `json:"bootstrapAddress"`
		State            string `json:"state"`
	}
	if err := json.Unmarshal([]byte(gc("managed-kafka", "clusters", "describe", id, loc, "--format=json")), &desc); err != nil ||
		desc.State != "ACTIVE" || desc.BootstrapAddress != "bootstrap."+id+".us-central1.managedkafka."+project+".cloud.goog:9092" {
		t.Fatalf("describe = %+v, %v", desc, err)
	}
	if out := gc("managed-kafka", "clusters", "list", loc, "--format=value(name)"); !strings.Contains(out, id) {
		t.Fatalf("list lacks %s:\n%s", id, out)
	}
	gc("managed-kafka", "clusters", "update", id, loc, "--labels=env=b", "--cpu=4", "--memory=4GiB")
	if cl, err = g.GetCluster(ctx, &mkpb.GetClusterRequest{Name: name}); err != nil || cl.GetLabels()["env"] != "b" || cl.GetCapacityConfig().GetVcpuCount() != 4 {
		t.Fatalf("after update, GetCluster = %v, %v", cl, err)
	}

	cf := "--cluster=" + id
	gc("managed-kafka", "topics", "create", "events", cf, loc, "--partitions=2", "--replication-factor=3", "--configs=cleanup.policy=compact")
	tn := name + "/topics/events"
	if tp, err := g.GetTopic(ctx, &mkpb.GetTopicRequest{Name: tn}); err != nil || tp.GetPartitionCount() != 2 || tp.GetConfigs()["cleanup.policy"] != "compact" {
		t.Fatalf("after topics create, GetTopic = %v, %v", tp, err)
	}
	gc("managed-kafka", "topics", "update", "events", cf, loc, "--partitions=4", "--configs=retention.ms=7200000")
	if tp, err := g.GetTopic(ctx, &mkpb.GetTopicRequest{Name: tn}); err != nil || tp.GetPartitionCount() != 4 ||
		tp.GetConfigs()["retention.ms"] != "7200000" || tp.GetConfigs()["cleanup.policy"] != "compact" {
		t.Fatalf("after topics update, GetTopic = %v, %v", tp, err)
	}
	gc("managed-kafka", "topics", "update", "events", cf, loc, "--clear-configs")
	if tp, err := g.GetTopic(ctx, &mkpb.GetTopicRequest{Name: tn}); err != nil || len(tp.GetConfigs()) != 0 {
		t.Fatalf("after --clear-configs, GetTopic = %v, %v", tp, err)
	}
	if out := gc("managed-kafka", "topics", "describe", "events", cf, loc, "--format=value(partitionCount)"); strings.TrimSpace(out) != "4" {
		t.Errorf("topics describe partitionCount = %q", out)
	}
	if out := gc("managed-kafka", "topics", "list", id, loc, "--format=value(name)"); !strings.Contains(out, "events") {
		t.Errorf("topics list lacks events:\n%s", out)
	}

	// A group a client committed through the listener.
	mech, _, _ := mkOAuth(t)
	adm := kadm.NewClient(mkKafka(t, h, cl, mech))
	var offs kadm.Offsets
	offs.Add(kadm.Offset{Topic: "events", Partition: 1, At: 0})
	// A group's coordinator can be loading or moving just after the
	// cluster starts (NOT_COORDINATOR, COORDINATOR_LOAD_IN_PROGRESS, main CI
	// 46951818774): Kafka clients retry those, so this does too, for up to
	// a minute; any other error fails at once.
	for start := time.Now(); ; {
		r, err := adm.CommitOffsets(ctx, "audit", offs)
		if err == nil && r.Error() == nil {
			break
		}
		e := err
		if e == nil {
			e = r.Error()
		}
		if !kerr.IsRetriable(e) || time.Since(start) > time.Minute {
			t.Fatalf("CommitOffsets: %v, %v", err, r.Error())
		}
		time.Sleep(time.Second)
	}
	if out := gc("managed-kafka", "consumer-groups", "list", id, loc, "--format=value(name)"); !strings.Contains(out, "audit") {
		t.Errorf("consumer-groups list lacks audit:\n%s", out)
	}
	gc("managed-kafka", "consumer-groups", "describe", "audit", cf, loc)
	file := filepath.Join(t.TempDir(), "topics.json")
	if err := os.WriteFile(file, []byte(`{"events": {"partitions": {"1": {"offset": 0}, "3": {"offset": 0}}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	gc("managed-kafka", "consumer-groups", "update", "audit", cf, loc, "--topics-file="+file)
	cg, err := g.GetConsumerGroup(ctx, &mkpb.GetConsumerGroupRequest{Name: name + "/consumerGroups/audit"})
	if err != nil || len(cg.GetTopics()[tn].GetPartitions()) != 2 {
		t.Fatalf("after consumer-groups update, GetConsumerGroup = %v, %v", cg, err)
	}
	gc("managed-kafka", "consumer-groups", "delete", "audit", cf, loc)
	gc("managed-kafka", "topics", "delete", "events", cf, loc)
	if _, err := g.GetTopic(ctx, &mkpb.GetTopicRequest{Name: tn}); mkCode(err) != codes.NotFound {
		t.Errorf("GetTopic after topics delete = %v, want NOT_FOUND", err)
	}
	gc("managed-kafka", "clusters", "delete", id, loc)
	if _, err := g.GetCluster(ctx, &mkpb.GetClusterRequest{Name: name}); mkCode(err) != codes.NotFound {
		t.Errorf("GetCluster after delete = %v, want NOT_FOUND", err)
	}
}

// TestTerraformManagedKafka (#2358): google_managed_kafka_cluster and
// google_managed_kafka_topic apply, plan clean, update in place and
// destroy, through `cloudburrow terraform` (managed_kafka_custom_endpoint).
//
// covers: google.cloud.managedkafka.v1.ManagedKafka/CreateCluster, google.cloud.managedkafka.v1.ManagedKafka/GetCluster, google.cloud.managedkafka.v1.ManagedKafka/UpdateCluster, google.cloud.managedkafka.v1.ManagedKafka/DeleteCluster, google.cloud.managedkafka.v1.ManagedKafka/CreateTopic, google.cloud.managedkafka.v1.ManagedKafka/GetTopic, google.cloud.managedkafka.v1.ManagedKafka/UpdateTopic, google.cloud.managedkafka.v1.ManagedKafka/DeleteTopic
func TestTerraformManagedKafka(t *testing.T) {
	h := New(t)
	g := mkClients(t, h)["grpc"]
	m := newTFModule(t)
	id := fmt.Sprintf("tf-mk-%d", time.Now().UnixNano()%1e6)
	name := "projects/" + m.project + "/locations/us-central1/clusters/" + id
	module := func(env string, vcpus, partitions int) string {
		return fmt.Sprintf(`
resource "google_managed_kafka_cluster" "c" {
  project    = %q
  cluster_id = %q
  location   = "us-central1"
  labels     = { env = %q }
  capacity_config {
    vcpu_count   = %d
    memory_bytes = %d
  }
  gcp_config {
    access_config {
      network_configs {
        subnet = "projects/%s/regions/us-central1/subnetworks/default"
      }
    }
  }
  rebalance_config {
    mode = "NO_REBALANCE"
  }
}
resource "google_managed_kafka_topic" "t" {
  project            = %q
  topic_id           = "tf-topic"
  cluster            = google_managed_kafka_cluster.c.cluster_id
  location           = "us-central1"
  partition_count    = %d
  replication_factor = 3
  configs            = { "cleanup.policy" = "compact" }
}
`, m.project, id, env, vcpus, int64(vcpus)<<30, m.project, m.project, partitions)
	}
	t.Cleanup(func() {
		if op, err := g.DeleteCluster(h.Context(), &mkpb.DeleteClusterRequest{Name: name}); err == nil {
			_ = op.Wait(h.Context())
		}
	})
	m.write(module("a", 3, 2))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	cl, err := g.GetCluster(h.Context(), &mkpb.GetClusterRequest{Name: name})
	if err != nil || cl.GetState() != mkpb.Cluster_ACTIVE || cl.GetLabels()["env"] != "a" {
		t.Fatalf("after apply, GetCluster = %v, %v", cl, err)
	}
	if tp, err := g.GetTopic(h.Context(), &mkpb.GetTopicRequest{Name: name + "/topics/tf-topic"}); err != nil || tp.GetPartitionCount() != 2 {
		t.Fatalf("after apply, GetTopic = %v, %v", tp, err)
	}
	m.planClean()
	m.write(module("b", 4, 3))
	m.apply()
	if cl, err = g.GetCluster(h.Context(), &mkpb.GetClusterRequest{Name: name}); err != nil || cl.GetLabels()["env"] != "b" || cl.GetCapacityConfig().GetVcpuCount() != 4 {
		t.Errorf("after the update, GetCluster = %v, %v", cl, err)
	}
	if tp, err := g.GetTopic(h.Context(), &mkpb.GetTopicRequest{Name: name + "/topics/tf-topic"}); err != nil || tp.GetPartitionCount() != 3 {
		t.Errorf("after the update, GetTopic = %v, %v", tp, err)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := g.GetCluster(h.Context(), &mkpb.GetClusterRequest{Name: name}); mkCode(err) != codes.NotFound {
		t.Errorf("GetCluster after destroy = %v, want NOT_FOUND", err)
	}
}
