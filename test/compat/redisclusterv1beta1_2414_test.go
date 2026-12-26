//go:build compat

package compat

import (
	"fmt"
	"strings"
	"testing"
	"time"

	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	redisbeta "google.golang.org/api/redis/v1beta1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// covers: google.cloud.redis.cluster.v1beta1.CloudRedisCluster/CreateCluster, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/GetCluster, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/ListClusters, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/DeleteCluster, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/ListBackupCollections
//
// TestRedisClusterV1Beta1 (#2414): Google's official Go client of
// redis.googleapis.com/v1beta1 (google.golang.org/api/redis/v1beta1, the
// only Go client of that version Google publishes) creates a cluster,
// waits on its operation, whose metadata names v1beta1's type, reads it
// back, lists it and the backup collections, and deletes it; the official
// v1 gRPC client reads the same cluster, one state behind both versions,
// and a gRPC call of the v1beta1 service lists it too.
func TestRedisClusterV1Beta1(t *testing.T) {
	h := New(t)
	c, project := redisClusterAdminClient(t, h) // skips without the admin API
	endpoint := h.Endpoint(EnvMemorystoreAdmin)
	if endpoint == "" {
		t.Skip("no Memorystore admin endpoint")
	}
	svc, err := redisbeta.NewService(h.Context(), option.WithEndpoint("http://"+endpoint+"/"), instanceREST())
	if err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprintf("b1-%d", time.Now().UnixNano()%1e8)
	parent := "projects/" + project + "/locations/us-central1"
	name := parent + "/clusters/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteCluster(h.Context(), &clusterpb.DeleteClusterRequest{Name: name}); err == nil {
			_ = waitLRODone(h.Context(), op)
		}
	})
	wait := func(op *redisbeta.Operation) *redisbeta.Operation {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Minute); !op.Done; time.Sleep(time.Second) {
			if time.Now().After(deadline) {
				t.Fatalf("operation %s is not done", op.Name)
			}
			if op, err = svc.Projects.Locations.Operations.Get(op.Name).Context(h.Context()).Do(); err != nil {
				t.Fatalf("operations.get: %v", err)
			}
		}
		if op.Error != nil {
			t.Fatalf("operation %s failed: %v", op.Name, op.Error.Message)
		}
		if !strings.Contains(string(op.Metadata), `"type.googleapis.com/google.cloud.redis.cluster.v1beta1.OperationMetadata"`) {
			t.Errorf("v1beta1 operation metadata = %s", op.Metadata)
		}
		return op
	}
	op, err := svc.Projects.Locations.Clusters.Create(parent, &redisbeta.Cluster{
		ShardCount: 1, ReplicaCount: 0, NodeType: "REDIS_SHARED_CORE_NANO",
		PscConfigs: []*redisbeta.PscConfig{{Network: "projects/" + project + "/global/networks/default"}},
	}).ClusterId(id).Context(h.Context()).Do()
	if err != nil {
		t.Fatalf("v1beta1 clusters.create: %v", err)
	}
	if done := wait(op); !strings.Contains(string(done.Response), `"type.googleapis.com/google.cloud.redis.cluster.v1beta1.Cluster"`) {
		t.Errorf("create's response = %s", done.Response)
	}
	got, err := svc.Projects.Locations.Clusters.Get(name).Context(h.Context()).Do()
	if err != nil || got.State != "ACTIVE" || got.ShardCount != 1 || got.NodeType != "REDIS_SHARED_CORE_NANO" {
		t.Fatalf("v1beta1 clusters.get = %+v, %v", got, err)
	}
	v1, err := c.GetCluster(h.Context(), &clusterpb.GetClusterRequest{Name: name})
	if err != nil || v1.GetUid() != got.Uid || v1.GetState() != clusterpb.Cluster_ACTIVE {
		t.Errorf("v1 GetCluster of the v1beta1 cluster = %v, %v", v1, err)
	}
	list, err := svc.Projects.Locations.Clusters.List(parent).Context(h.Context()).Do()
	if err != nil || !hasBetaCluster(list.Clusters, name) {
		t.Errorf("v1beta1 clusters.list = %+v, %v", list, err)
	}
	if _, err := svc.Projects.Locations.BackupCollections.List(parent).Context(h.Context()).Do(); err != nil {
		t.Errorf("v1beta1 backupCollections.list: %v", err)
	}

	conn, err := grpc.NewClient(endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()), instanceDialOption())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var resp clusterpb.ListClustersResponse
	if err := conn.Invoke(h.Context(), "/google.cloud.redis.cluster.v1beta1.CloudRedisCluster/ListClusters",
		&clusterpb.ListClustersRequest{Parent: parent}, &resp); err != nil {
		t.Errorf("gRPC v1beta1 ListClusters: %v", err)
	} else {
		found := false
		for _, cl := range resp.GetClusters() {
			found = found || cl.GetName() == name
		}
		if !found {
			t.Errorf("gRPC v1beta1 ListClusters = %v", &resp)
		}
	}

	op, err = svc.Projects.Locations.Clusters.Delete(name).Context(h.Context()).Do()
	if err != nil {
		t.Fatalf("v1beta1 clusters.delete: %v", err)
	}
	wait(op)
	if _, err := svc.Projects.Locations.Clusters.Get(name).Context(h.Context()).Do(); googleapiCode(err) != 404 {
		t.Errorf("v1beta1 clusters.get after delete: %v; want 404", err)
	}
	if _, err := c.GetCluster(h.Context(), &clusterpb.GetClusterRequest{Name: name}); status.Code(err) != codes.NotFound {
		t.Errorf("v1 GetCluster after delete: %v; want NotFound", err)
	}
}

func hasBetaCluster(cs []*redisbeta.Cluster, name string) bool {
	for _, c := range cs {
		if c.Name == name {
			return true
		}
	}
	return false
}

func googleapiCode(err error) int {
	if e, ok := err.(*googleapi.Error); ok {
		return e.Code
	}
	return 0
}

// covers: google.cloud.redis.cluster.v1beta1.CloudRedisCluster/CreateCluster, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/GetCluster, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/ListClusters, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/UpdateCluster, google.cloud.redis.cluster.v1beta1.CloudRedisCluster/DeleteCluster
//
// TestGcloudBetaRedisCluster (#2414): `gcloud beta redis clusters`, which
// calls redis.googleapis.com/v1beta1, creates a cluster of one shard,
// describes and lists it, adds a replica and deletes it, through the
// configuration `cloudburrow gcloud-setup` writes; the official v1 gRPC
// client reads each change back.
func TestGcloudBetaRedisCluster(t *testing.T) {
	h := New(t)
	c, _ := redisClusterAdminClient(t, h) // skips without the admin API
	g := newGcloudSession(t, h)
	id := fmt.Sprintf("gb-%d", time.Now().UnixNano()%1e8)
	p, region := "--project="+g.project, "--region=us-central1"
	name := "projects/" + g.project + "/locations/us-central1/clusters/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteCluster(h.Context(), &clusterpb.DeleteClusterRequest{Name: name}); err == nil {
			_ = waitLRODone(h.Context(), op)
		}
	})
	g.must("beta", "redis", "clusters", "create", id, p, region, "--shard-count=1", "--replica-count=0",
		"--node-type=redis-shared-core-nano", "--network=projects/"+g.project+"/global/networks/default")
	cl, err := c.GetCluster(h.Context(), &clusterpb.GetClusterRequest{Name: name})
	if err != nil {
		t.Fatalf("GetCluster: %v", err)
	}
	if cl.GetState() != clusterpb.Cluster_ACTIVE || cl.GetShardCount() != 1 || cl.GetNodeType() != clusterpb.NodeType_REDIS_SHARED_CORE_NANO {
		t.Errorf("the created cluster reads back as %v", cl)
	}
	ep := cl.GetDiscoveryEndpoints()[0]
	if got := g.must("beta", "redis", "clusters", "describe", id, p, region, "--format=value(state,discoveryEndpoints[0].port)"); !strings.Contains(got, fmt.Sprintf("ACTIVE\t%d", ep.GetPort())) {
		t.Errorf("describe = %q", got)
	}
	if got := g.must("beta", "redis", "clusters", "list", p, region, "--format=value(name)"); !strings.Contains(got, id) {
		t.Errorf("list = %q", got)
	}
	// gcloud beta calls v1beta1: its HTTP log names the path. The log
	// holds the request headers, so it is not printed.
	if out, err := g.run(nil, "beta", "redis", "clusters", "describe", id, p, region, "--log-http", "--format=value(name)"); err != nil ||
		!strings.Contains(out, "/v1beta1/projects/"+g.project+"/locations/us-central1/clusters/"+id) {
		t.Errorf("gcloud beta redis clusters describe did not call /v1beta1/ (err %v)", err)
	}
	g.must("beta", "redis", "clusters", "update", id, p, region, "--replica-count=1")
	if cl, err := c.GetCluster(h.Context(), &clusterpb.GetClusterRequest{Name: name}); err != nil || cl.GetReplicaCount() != 1 {
		t.Errorf("after update, GetCluster = %v, %v", cl, err)
	}
	// The command Google's manage-basic-auth page gives (#1524).
	g.must("beta", "redis", "clusters", "update", id, p, region, "--auth-mode=token-auth")
	if cl, err := c.GetCluster(h.Context(), &clusterpb.GetClusterRequest{Name: name}); err != nil || !strings.Contains(cl.GetAuthorizationMode().String(), "TOKEN") {
		t.Errorf("after --auth-mode=token-auth, GetCluster = %v, %v", cl.GetAuthorizationMode(), err)
	}
	g.must("beta", "redis", "clusters", "delete", id, p, region, "--quiet")
	if _, err := c.GetCluster(h.Context(), &clusterpb.GetClusterRequest{Name: name}); status.Code(err) != codes.NotFound {
		t.Errorf("GetCluster after delete: %v; want NotFound", err)
	}
}
