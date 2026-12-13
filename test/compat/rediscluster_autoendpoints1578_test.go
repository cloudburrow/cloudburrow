//go:build compat

package compat

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// covers: google.cloud.redis.cluster.v1.CloudRedisCluster/CreateCluster, google.cloud.redis.cluster.v1.CloudRedisCluster/GetCluster, google.cloud.redis.cluster.v1.CloudRedisCluster/UpdateCluster, google.cloud.redis.cluster.v1.CloudRedisCluster/DeleteCluster
//
// TestRedisClusterAutoAndUserEndpoints1578 (#1578): a google_redis_cluster
// made with psc_configs lists its automatically registered connection in
// cluster_endpoints under psc_auto_connection, as Google's
// multiple-VPC guide's describe shows it, the same connection
// psc_connections lists. A google_redis_cluster_user_created_connections in
// a second network adds its endpoint after it, the plan staying clean. The
// official client's read-modify-write of cluster_endpoints (gcloud's
// add-cluster-endpoints does the same) keeps both; a psc_auto_connection in
// another network is INVALID_ARGUMENT, as is a psc_connection or a second
// automatically registered network on create. The real gcloud's
// remove-cluster-endpoints and add-cluster-endpoints, which send the
// automatic endpoint back, deregister and register the user's pair, and
// Terraform's destroy deregisters them and deletes the cluster. Over JSON
// (google.golang.org/api/redis/v1), the user's discovery connection has
// the discovery endpoint's port and the internal one none (#2458).
func TestRedisClusterAutoAndUserEndpoints1578(t *testing.T) {
	h := New(t)
	if os.Getenv(envMemorystoreCompute) == "" {
		t.Skipf("%s is not set: the networks and forwarding rules need Compute Engine beside Memorystore", envMemorystoreCompute)
	}
	c, _ := redisClusterAdminClient(t, h)
	m := newTFModule(t)
	sfx := time.Now().UnixNano() % 1e7
	id, net := fmt.Sprintf("tf-rcauto-%d", sfx), fmt.Sprintf("rcauto-%d", sfx)
	name := "projects/" + m.project + "/locations/us-central1/clusters/" + id
	autoNet := "projects/" + m.project + "/global/networks/" + net + "-auto"
	t.Cleanup(func() {
		if op, err := c.UpdateCluster(h.Context(), &clusterpb.UpdateClusterRequest{Cluster: &clusterpb.Cluster{Name: name},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"cluster_endpoints"}}}); err == nil {
			_, _ = op.Wait(h.Context())
		}
		if op, err := c.DeleteCluster(h.Context(), &clusterpb.DeleteClusterRequest{Name: name}); err == nil {
			_ = waitLRODone(h.Context(), op)
		}
	})
	att := func(i int) string {
		return fmt.Sprintf("google_redis_cluster.c.psc_service_attachments[%d].service_attachment", i)
	}
	cluster := fmt.Sprintf(`
resource "google_compute_network" "auto" {
  project                 = %[1]q
  name                    = "%[3]s-auto"
  auto_create_subnetworks = false
}

resource "google_redis_cluster" "c" {
  project                     = %[1]q
  region                      = "us-central1"
  name                        = %[2]q
  shard_count                 = 1
  replica_count               = 0
  node_type                   = "REDIS_SHARED_CORE_NANO"
  authorization_mode          = "AUTH_MODE_DISABLED"
  transit_encryption_mode     = "TRANSIT_ENCRYPTION_MODE_DISABLED"
  deletion_protection_enabled = false
  psc_configs {
    network = google_compute_network.auto.id
  }
}
`, m.project, id, net) + userPSCNetwork(m.project, net, "10.79.0.0/24", att(0), att(1))
	m.write(cluster)
	m.must("init", "-input=false", "-no-color")
	m.apply()
	get := func() *clusterpb.Cluster {
		t.Helper()
		cl, err := c.GetCluster(h.Context(), &clusterpb.GetClusterRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		return cl
	}
	// checkAuto checks the first endpoint is the automatically registered
	// connection psc_connections lists.
	checkAuto := func(cl *clusterpb.Cluster) {
		t.Helper()
		eps := cl.GetClusterEndpoints()
		if len(eps) == 0 || len(eps[0].GetConnections()) != 1 || len(cl.GetPscConnections()) != 1 {
			t.Fatalf("cluster_endpoints = %v, psc_connections = %v", eps, cl.GetPscConnections())
		}
		pa, pc := eps[0].GetConnections()[0].GetPscAutoConnection(), cl.GetPscConnections()[0]
		if pa == nil || pa.GetNetwork() != autoNet || pa.GetProjectId() != m.project ||
			pa.GetPscConnectionId() != pc.GetPscConnectionId() || pa.GetAddress() != pc.GetAddress() ||
			pa.GetForwardingRule() != pc.GetForwardingRule() || pa.GetAddress() == "" ||
			pa.GetServiceAttachment() != cl.GetPscServiceAttachments()[0].GetServiceAttachment() ||
			pa.GetConnectionType() != clusterpb.ConnectionType_CONNECTION_TYPE_DISCOVERY ||
			pa.GetPscConnectionStatus() != clusterpb.PscConnectionStatus_PSC_CONNECTION_STATUS_ACTIVE {
			t.Errorf("psc_auto_connection = %v, psc_connections[0] = %v", pa, pc)
		}
	}
	cl := get()
	checkAuto(cl)
	if len(cl.GetClusterEndpoints()) != 1 {
		t.Errorf("before any registration, cluster_endpoints = %v", cl.GetClusterEndpoints())
	}
	m.planClean()

	m.write(cluster + fmt.Sprintf(`
resource "google_redis_cluster_user_created_connections" "e" {
  project = %q
  region  = "us-central1"
  name    = google_redis_cluster.c.name
  cluster_endpoints {`, m.project) + userPSCConnection(m.project, "address           ", 0, att(0)) +
		userPSCConnection(m.project, "address           ", 1, att(1)) + `
  }
}
`)
	m.apply()
	cl = get()
	checkAuto(cl)
	user := func(cl *clusterpb.Cluster) []*clusterpb.PscConnection {
		var out []*clusterpb.PscConnection
		for _, ep := range cl.GetClusterEndpoints()[1:] {
			for _, cn := range ep.GetConnections() {
				out = append(out, cn.GetPscConnection())
			}
		}
		return out
	}
	us := user(cl)
	if len(cl.GetClusterEndpoints()) != 2 || len(us) != 2 || us[0] == nil || us[1] == nil ||
		!strings.HasPrefix(us[0].GetAddress(), "10.79.0.") || !strings.HasSuffix(us[0].GetNetwork(), "/networks/"+net) {
		t.Fatalf("after registration, cluster_endpoints = %v", cl.GetClusterEndpoints())
	}
	m.planClean()

	// Over JSON (Google's REST client, google.golang.org/api/redis/v1), each
	// user-registered discovery connection has the discovery endpoint's
	// port, and the internal one none: Google sets PscConnection.port "only
	// ... for Primary/Reader or Discovery endpoint" connections (#2458).
	v1 := redisRESTClient(t, h)
	rcl, err := v1.Projects.Locations.Clusters.Get(name).Context(h.Context()).Do()
	if err != nil || len(rcl.DiscoveryEndpoints) == 0 || len(rcl.ClusterEndpoints) != 2 {
		t.Fatalf("v1 clusters.get = %+v, %v; want a discovery endpoint and 2 cluster endpoints", rcl, err)
	}
	ported := 0
	for _, cn := range rcl.ClusterEndpoints[1].Connections {
		pc := cn.PscConnection
		if pc == nil {
			t.Fatalf("user endpoint connection without pscConnection: %+v", cn)
		}
		switch pc.ConnectionType {
		case "CONNECTION_TYPE_DISCOVERY":
			ported++
			if pc.Port != rcl.DiscoveryEndpoints[0].Port {
				t.Errorf("clusterEndpoints[1] discovery pscConnection port = %d, want the discovery endpoint's %d", pc.Port, rcl.DiscoveryEndpoints[0].Port)
			}
		default:
			if pc.Port != 0 {
				t.Errorf("clusterEndpoints[1] internal pscConnection (type %q) port = %d, want none", pc.ConnectionType, pc.Port)
			}
		}
	}
	if ported != 1 {
		t.Errorf("clusterEndpoints[1] has %d discovery connections, want 1: %+v", ported, rcl.ClusterEndpoints[1].Connections)
	}

	// The read-modify-write gcloud's add-cluster-endpoints does, with
	// nothing added: both endpoints stay.
	op, err := c.UpdateCluster(h.Context(), &clusterpb.UpdateClusterRequest{
		Cluster:    &clusterpb.Cluster{Name: name, ClusterEndpoints: cl.GetClusterEndpoints()},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"cluster_endpoints"}}})
	if err != nil {
		t.Fatalf("UpdateCluster with the endpoints read back: %v", err)
	}
	if _, err := op.Wait(h.Context()); err != nil {
		t.Fatal(err)
	}
	if again := get(); !proto.Equal(&clusterpb.Cluster{ClusterEndpoints: again.GetClusterEndpoints()}, &clusterpb.Cluster{ClusterEndpoints: cl.GetClusterEndpoints()}) {
		t.Errorf("after the round trip, cluster_endpoints = %v, want %v", again.GetClusterEndpoints(), cl.GetClusterEndpoints())
	}
	wrong := &clusterpb.ClusterEndpoint{Connections: []*clusterpb.ConnectionDetail{{Connection: &clusterpb.ConnectionDetail_PscAutoConnection{
		PscAutoConnection: &clusterpb.PscAutoConnection{ProjectId: m.project, Network: "projects/" + m.project + "/global/networks/" + net}}}}}
	if _, err := c.UpdateCluster(h.Context(), &clusterpb.UpdateClusterRequest{
		Cluster:    &clusterpb.Cluster{Name: name, ClusterEndpoints: append(cl.GetClusterEndpoints(), wrong)},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"cluster_endpoints"}}}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("UpdateCluster with a psc_auto_connection in another network = %v, want INVALID_ARGUMENT", err)
	}
	shape := func(id string, eps ...*clusterpb.ClusterEndpoint) *clusterpb.CreateClusterRequest {
		return &clusterpb.CreateClusterRequest{Parent: "projects/" + m.project + "/locations/us-central1", ClusterId: id,
			Cluster: &clusterpb.Cluster{ShardCount: proto.Int32(1), NodeType: clusterpb.NodeType_REDIS_SHARED_CORE_NANO,
				PscConfigs: []*clusterpb.PscConfig{{Network: autoNet}}, ClusterEndpoints: eps}}
	}
	if _, err := c.CreateCluster(h.Context(), shape(id+"-u", cl.GetClusterEndpoints()[1])); status.Code(err) != codes.InvalidArgument {
		t.Errorf("CreateCluster with a psc_connection = %v, want INVALID_ARGUMENT", err)
	}
	if _, err := c.CreateCluster(h.Context(), shape(id+"-2", wrong)); status.Code(err) != codes.InvalidArgument {
		t.Errorf("CreateCluster with two automatically registered networks = %v, want INVALID_ARGUMENT", err)
	}

	// gcloud: remove the user's pair, then add it back, each sending the
	// automatic endpoint as it read it.
	g := newGcloudSession(t, h)
	p, region := "--project="+m.project, "--region=us-central1"
	g.must("redis", "clusters", "remove-cluster-endpoints", id, p, region, fmt.Sprintf(
		`--cluster-endpoint={"psc-connection":[{"psc-connection-id":%q},{"psc-connection-id":%q}]}`, us[0].GetPscConnectionId(), us[1].GetPscConnectionId()))
	if after := get(); len(after.GetClusterEndpoints()) != 1 {
		t.Errorf("after remove-cluster-endpoints, cluster_endpoints = %v", after.GetClusterEndpoints())
	} else {
		checkAuto(after)
	}
	conn := func(u *clusterpb.PscConnection) string {
		return fmt.Sprintf(`{"psc-connection-id":%q,"address":%q,"network":%q,"forwarding-rule":%q,"service-attachment":%q}`,
			u.GetPscConnectionId(), u.GetAddress(), u.GetNetwork(), u.GetForwardingRule(), u.GetServiceAttachment())
	}
	g.must("redis", "clusters", "add-cluster-endpoints", id, p, region,
		`--cluster-endpoint={"psc-connection":[`+conn(us[0])+","+conn(us[1])+`]}`)
	after := get()
	checkAuto(after)
	if got := user(after); len(got) != 2 || got[0].GetPscConnectionId() != us[0].GetPscConnectionId() ||
		got[1].GetPscConnectionStatus() != clusterpb.PscConnectionStatus_PSC_CONNECTION_STATUS_ACTIVE {
		t.Errorf("after add-cluster-endpoints, the user's connections = %v", got)
	}
	m.planClean()

	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := c.GetCluster(h.Context(), &clusterpb.GetClusterRequest{Name: name}); status.Code(err) != codes.NotFound {
		t.Errorf("GetCluster after destroy = %v, want NOT_FOUND", err)
	}
}
