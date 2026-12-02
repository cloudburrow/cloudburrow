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

// mkHeartbeat is a MirrorMaker 2 heartbeat connector's configurations
// from and to a cluster: the one connector that needs nothing but Kafka.
func mkHeartbeat(bootstrap string) map[string]string {
	return map[string]string{"connector.class": "org.apache.kafka.connect.mirror.MirrorHeartbeatConnector", "tasks.max": "1",
		"source.cluster.alias": "source", "target.cluster.alias": "target",
		"source.cluster.bootstrap.servers": bootstrap, "target.cluster.bootstrap.servers": bootstrap}
}

// TestGcloudManagedKafkaAclsAndConnect (#2358 round 2): gcloud
// managed-kafka acls, connect-clusters and connectors, configured by
// `cloudburrow gcloud-setup` alone, each step checked with the official
// client: an ACL created with --acl-entry, described, an entry added and
// removed, replaced with update --etag, listed and deleted; a Connect
// cluster created on the cluster (waiting for the operation), described,
// listed and updated; a MirrorMaker 2 heartbeat connector created with
// --configs, described, listed, paused, resumed, stopped, restarted,
// updated and deleted; the Connect cluster deleted.
//
// covers: google.cloud.managedkafka.v1.ManagedKafka/CreateAcl, google.cloud.managedkafka.v1.ManagedKafka/GetAcl, google.cloud.managedkafka.v1.ManagedKafka/ListAcls, google.cloud.managedkafka.v1.ManagedKafka/UpdateAcl, google.cloud.managedkafka.v1.ManagedKafka/DeleteAcl, google.cloud.managedkafka.v1.ManagedKafka/AddAclEntry, google.cloud.managedkafka.v1.ManagedKafka/RemoveAclEntry, google.cloud.managedkafka.v1.ManagedKafkaConnect/CreateConnectCluster, google.cloud.managedkafka.v1.ManagedKafkaConnect/GetConnectCluster, google.cloud.managedkafka.v1.ManagedKafkaConnect/ListConnectClusters, google.cloud.managedkafka.v1.ManagedKafkaConnect/UpdateConnectCluster, google.cloud.managedkafka.v1.ManagedKafkaConnect/DeleteConnectCluster, google.cloud.managedkafka.v1.ManagedKafkaConnect/CreateConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/GetConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/ListConnectors, google.cloud.managedkafka.v1.ManagedKafkaConnect/UpdateConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/DeleteConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/PauseConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/ResumeConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/StopConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/RestartConnector
func TestGcloudManagedKafkaAclsAndConnect(t *testing.T) {
	h := New(t)
	run, project := gcloudManagedKafka(t, h)
	g := mkClients(t, h)["grpc"]
	cc, _ := mkConnectClients(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 13*time.Minute)
	defer cancel()
	gc := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	id := fmt.Sprintf("gc-acl-%d", time.Now().UnixNano()%1e6)
	cl := mkCreate(t, h, g, project, id)
	loc, cf := "--location=us-central1", "--cluster="+id
	acl := cl.GetName() + "/acls/topic/orders"
	a, b := "User:a@"+project+".iam.gserviceaccount.com", "User:b@"+project+".iam.gserviceaccount.com"
	gc("managed-kafka", "acls", "create", "topic/orders", cf, loc,
		"--acl-entry=principal="+a+",operation=ALL,permission-type=ALLOW,host=*")
	if got, err := g.GetAcl(ctx, &mkpb.GetAclRequest{Name: acl}); err != nil || len(got.GetAclEntries()) != 1 || got.GetResourceName() != "orders" {
		t.Fatalf("after acls create, GetAcl = %v, %v", got, err)
	}
	gc("managed-kafka", "acls", "add-acl-entry", "topic/orders", cf, loc, "--principal="+b, "--operation=READ")
	var desc struct {
		Etag       string `json:"etag"`
		AclEntries []struct {
			Principal string `json:"principal"`
		} `json:"aclEntries"`
	}
	if err := json.Unmarshal([]byte(gc("managed-kafka", "acls", "describe", "topic/orders", cf, loc, "--format=json")), &desc); err != nil ||
		len(desc.AclEntries) != 2 || desc.Etag == "" {
		t.Fatalf("acls describe = %+v, %v", desc, err)
	}
	gc("managed-kafka", "acls", "remove-acl-entry", "topic/orders", cf, loc, "--principal="+b, "--operation=READ")
	if got, err := g.GetAcl(ctx, &mkpb.GetAclRequest{Name: acl}); err != nil || len(got.GetAclEntries()) != 1 {
		t.Fatalf("after remove-acl-entry, GetAcl = %v, %v", got, err)
	}
	if out, err := run("managed-kafka", "acls", "update", "topic/orders", cf, loc, "--etag="+desc.Etag,
		"--acl-entry=principal="+b+",operation=WRITE,permission-type=ALLOW,host=*"); err == nil {
		t.Errorf("acls update with a stale etag succeeded:\n%s", out)
	}
	cur, err := g.GetAcl(ctx, &mkpb.GetAclRequest{Name: acl})
	if err != nil {
		t.Fatal(err)
	}
	gc("managed-kafka", "acls", "update", "topic/orders", cf, loc, "--etag="+cur.GetEtag(),
		"--acl-entry=principal="+b+",operation=WRITE,permission-type=ALLOW,host=*")
	if got, err := g.GetAcl(ctx, &mkpb.GetAclRequest{Name: acl}); err != nil || len(got.GetAclEntries()) != 1 ||
		got.GetAclEntries()[0].GetPrincipal() != b || got.GetAclEntries()[0].GetOperation() != "WRITE" {
		t.Fatalf("after acls update, GetAcl = %v, %v", got, err)
	}
	if out := gc("managed-kafka", "acls", "list", id, loc, "--format=value(name)"); !strings.Contains(out, "topic/orders") {
		t.Errorf("acls list lacks topic/orders:\n%s", out)
	}
	gc("managed-kafka", "acls", "delete", "topic/orders", cf, loc)
	if _, err := g.GetAcl(ctx, &mkpb.GetAclRequest{Name: acl}); mkCode(err) != codes.NotFound {
		t.Errorf("GetAcl after acls delete = %v, want NOT_FOUND", err)
	}

	ccID := fmt.Sprintf("gc-cc-%d", time.Now().UnixNano()%1e6)
	ccName := "projects/" + project + "/locations/us-central1/connectClusters/" + ccID
	t.Cleanup(func() { _, _ = run("managed-kafka", "connect-clusters", "delete", ccID, loc) })
	gc("managed-kafka", "connect-clusters", "create", ccID, loc, "--cpu=3", "--memory=3GiB", "--kafka-cluster="+cl.GetName(),
		"--primary-subnet=projects/"+project+"/regions/us-central1/subnetworks/default", "--labels=env=a")
	if got, err := cc.GetConnectCluster(ctx, &mkpb.GetConnectClusterRequest{Name: ccName}); err != nil ||
		got.GetState() != mkpb.ConnectCluster_ACTIVE || got.GetLabels()["env"] != "a" || got.GetKafkaCluster() != cl.GetName() {
		t.Fatalf("after connect-clusters create, GetConnectCluster = %v, %v", got, err)
	}
	if out := gc("managed-kafka", "connect-clusters", "describe", ccID, loc, "--format=value(state)"); strings.TrimSpace(out) != "ACTIVE" {
		t.Errorf("connect-clusters describe state = %q", out)
	}
	if out := gc("managed-kafka", "connect-clusters", "list", loc, "--format=value(name)"); !strings.Contains(out, ccID) {
		t.Errorf("connect-clusters list lacks %s:\n%s", ccID, out)
	}
	gc("managed-kafka", "connect-clusters", "update", ccID, loc, "--labels=env=b")
	if got, err := cc.GetConnectCluster(ctx, &mkpb.GetConnectClusterRequest{Name: ccName}); err != nil || got.GetLabels()["env"] != "b" {
		t.Errorf("after connect-clusters update, GetConnectCluster = %v, %v", got, err)
	}

	kf := "--connect-cluster=" + ccID
	var configs []string
	for k, v := range mkHeartbeat(mkBootstrap(t, h, cl)) {
		configs = append(configs, k+"="+v)
	}
	gc("managed-kafka", "connectors", "create", "hb", kf, loc, "--configs="+strings.Join(configs, ","))
	kn := ccName + "/connectors/hb"
	waitState := func(want mkpb.Connector_State) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Minute)
		for {
			got, err := cc.GetConnector(ctx, &mkpb.GetConnectorRequest{Name: kn})
			if err == nil && got.GetState() == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("connector hb: %v, %v, want %v", got.GetState(), err, want)
			}
			time.Sleep(2 * time.Second)
		}
	}
	waitState(mkpb.Connector_RUNNING)
	if out := gc("managed-kafka", "connectors", "describe", "hb", kf, loc, "--format=value(state)"); strings.TrimSpace(out) != "RUNNING" {
		t.Errorf("connectors describe state = %q", out)
	}
	if out := gc("managed-kafka", "connectors", "list", ccID, loc, "--format=value(name)"); !strings.Contains(out, "hb") {
		t.Errorf("connectors list lacks hb:\n%s", out)
	}
	gc("managed-kafka", "connectors", "pause", "hb", kf, loc)
	waitState(mkpb.Connector_PAUSED)
	gc("managed-kafka", "connectors", "resume", "hb", kf, loc)
	waitState(mkpb.Connector_RUNNING)
	gc("managed-kafka", "connectors", "stop", "hb", kf, loc)
	waitState(mkpb.Connector_STOPPED)
	gc("managed-kafka", "connectors", "restart", "hb", kf, loc)
	waitState(mkpb.Connector_RUNNING)
	gc("managed-kafka", "connectors", "update", "hb", kf, loc, "--configs="+strings.Join(append(configs, "emit.heartbeats.interval.seconds=2"), ","))
	if got, err := cc.GetConnector(ctx, &mkpb.GetConnectorRequest{Name: kn}); err != nil || got.GetConfigs()["emit.heartbeats.interval.seconds"] != "2" {
		t.Errorf("after connectors update, GetConnector = %v, %v", got, err)
	}
	gc("managed-kafka", "connectors", "delete", "hb", kf, loc)
	if _, err := cc.GetConnector(ctx, &mkpb.GetConnectorRequest{Name: kn}); mkCode(err) != codes.NotFound {
		t.Errorf("GetConnector after connectors delete = %v, want NOT_FOUND", err)
	}
	gc("managed-kafka", "connect-clusters", "delete", ccID, loc)
	if _, err := cc.GetConnectCluster(ctx, &mkpb.GetConnectClusterRequest{Name: ccName}); mkCode(err) != codes.NotFound {
		t.Errorf("GetConnectCluster after delete = %v, want NOT_FOUND", err)
	}
}

// TestTerraformManagedKafkaAclsAndConnect (#2358 round 2):
// google_managed_kafka_acl, google_managed_kafka_connect_cluster and
// google_managed_kafka_connector apply, plan clean, update in place and
// destroy through `cloudburrow terraform`, on a cluster the official
// client made; the connector a MirrorMaker 2 heartbeat.
//
// covers: google.cloud.managedkafka.v1.ManagedKafka/CreateAcl, google.cloud.managedkafka.v1.ManagedKafka/GetAcl, google.cloud.managedkafka.v1.ManagedKafka/UpdateAcl, google.cloud.managedkafka.v1.ManagedKafka/DeleteAcl, google.cloud.managedkafka.v1.ManagedKafkaConnect/CreateConnectCluster, google.cloud.managedkafka.v1.ManagedKafkaConnect/GetConnectCluster, google.cloud.managedkafka.v1.ManagedKafkaConnect/UpdateConnectCluster, google.cloud.managedkafka.v1.ManagedKafkaConnect/DeleteConnectCluster, google.cloud.managedkafka.v1.ManagedKafkaConnect/CreateConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/GetConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/UpdateConnector, google.cloud.managedkafka.v1.ManagedKafkaConnect/DeleteConnector
func TestTerraformManagedKafkaAclsAndConnect(t *testing.T) {
	h := New(t)
	g := mkClients(t, h)["grpc"]
	cc, _ := mkConnectClients(t, h)
	m := newTFModule(t)
	id := fmt.Sprintf("tf-acl-%d", time.Now().UnixNano()%1e6)
	cl := mkCreate(t, h, g, m.project, id)
	bootstrap := mkBootstrap(t, h, cl)
	ccID := fmt.Sprintf("tf-cc-%d", time.Now().UnixNano()%1e6)
	ccName := "projects/" + m.project + "/locations/us-central1/connectClusters/" + ccID
	module := func(env, op, interval string) string {
		hb := mkHeartbeat(bootstrap)
		hb["emit.heartbeats.interval.seconds"] = interval
		cfg, _ := json.Marshal(hb)
		return fmt.Sprintf(`
resource "google_managed_kafka_acl" "a" {
  project  = %[1]q
  cluster  = %[2]q
  location = "us-central1"
  acl_id   = "topicPrefixed/app-"
  acl_entries {
    principal       = "User:app@%[1]s.iam.gserviceaccount.com"
    permission_type = "ALLOW"
    operation       = %[4]q
    host            = "*"
  }
}
resource "google_managed_kafka_connect_cluster" "c" {
  project            = %[1]q
  connect_cluster_id = %[3]q
  location           = "us-central1"
  kafka_cluster      = %[5]q
  labels             = { env = %[6]q }
  capacity_config {
    vcpu_count   = 3
    memory_bytes = 3221225472
  }
  gcp_config {
    access_config {
      network_configs {
        primary_subnet = "projects/%[1]s/regions/us-central1/subnetworks/default"
      }
    }
  }
}
resource "google_managed_kafka_connector" "hb" {
  project         = %[1]q
  location        = "us-central1"
  connect_cluster = google_managed_kafka_connect_cluster.c.connect_cluster_id
  connector_id    = "hb"
  configs         = jsondecode(%[7]q)
}
`, m.project, id, ccID, op, cl.GetName(), env, string(cfg))
	}
	m.write(module("a", "READ", "1"))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	acl := cl.GetName() + "/acls/topicPrefixed/app-"
	if got, err := g.GetAcl(h.Context(), &mkpb.GetAclRequest{Name: acl}); err != nil || got.GetPatternType() != "PREFIXED" ||
		len(got.GetAclEntries()) != 1 || got.GetAclEntries()[0].GetOperation() != "READ" {
		t.Fatalf("after apply, GetAcl = %v, %v", got, err)
	}
	if got, err := cc.GetConnectCluster(h.Context(), &mkpb.GetConnectClusterRequest{Name: ccName}); err != nil || got.GetState() != mkpb.ConnectCluster_ACTIVE {
		t.Fatalf("after apply, GetConnectCluster = %v, %v", got, err)
	}
	if got, err := cc.GetConnector(h.Context(), &mkpb.GetConnectorRequest{Name: ccName + "/connectors/hb"}); err != nil || got.GetConfigs()["emit.heartbeats.interval.seconds"] != "1" {
		t.Fatalf("after apply, GetConnector = %v, %v", got, err)
	}
	m.planClean()
	m.write(module("b", "WRITE", "2"))
	m.apply()
	if got, err := g.GetAcl(h.Context(), &mkpb.GetAclRequest{Name: acl}); err != nil || got.GetAclEntries()[0].GetOperation() != "WRITE" {
		t.Errorf("after the update, GetAcl = %v, %v", got, err)
	}
	if got, err := cc.GetConnectCluster(h.Context(), &mkpb.GetConnectClusterRequest{Name: ccName}); err != nil || got.GetLabels()["env"] != "b" {
		t.Errorf("after the update, GetConnectCluster = %v, %v", got, err)
	}
	if got, err := cc.GetConnector(h.Context(), &mkpb.GetConnectorRequest{Name: ccName + "/connectors/hb"}); err != nil || got.GetConfigs()["emit.heartbeats.interval.seconds"] != "2" {
		t.Errorf("after the update, GetConnector = %v, %v", got, err)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := g.GetAcl(h.Context(), &mkpb.GetAclRequest{Name: acl}); mkCode(err) != codes.NotFound {
		t.Errorf("GetAcl after destroy = %v, want NOT_FOUND", err)
	}
	if _, err := cc.GetConnectCluster(h.Context(), &mkpb.GetConnectClusterRequest{Name: ccName}); mkCode(err) != codes.NotFound {
		t.Errorf("GetConnectCluster after destroy = %v, want NOT_FOUND", err)
	}
}
