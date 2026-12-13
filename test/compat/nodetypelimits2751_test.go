//go:build compat

package compat

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// covers: google.cloud.redis.cluster.v1.CloudRedisCluster/CreateCluster, google.cloud.redis.cluster.v1.CloudRedisCluster/UpdateCluster, google.cloud.memorystore.v1.Memorystore/CreateInstance, google.cloud.memorystore.v1.Memorystore/UpdateInstance
//
// TestMemorystoreNodeTypeLimits2751 (#2751): Google's node specifications
// give each node type a default writable keyspace (the default
// maxmemory), default and maximum client connections and a
// maxmemory-clients, and "About scaling instance capacity" says a node
// type change fails when the new node type cannot hold the data (naming
// "a recommended node type"), does not accept the configs set, or a key
// is 128 MB or more; settings the user has not set move to the new node
// type's defaults.
//
// Redis Cluster, with cloud.google.com/go/redis/cluster/apiv1 and gcloud:
// a 1-shard REDIS_STANDARD_SMALL cluster's node runs maxmemory 5.2 GB,
// maxclients 16000 and maxmemory-clients 7%; `gcloud redis clusters
// update --update-redis-config=maxclients=40000` is refused (32000 at
// most); `gcloud redis clusters update --node-type=redis-highmem-medium`
// gives the new node 10.4 GB and 32000. There, maxclients 50000 and
// maxmemory 12gb are accepted, and a change back to REDIS_STANDARD_SMALL
// is INVALID_ARGUMENT for each; with a 130 MB key it is
// FAILED_PRECONDITION; without the configs and the key it replaces the
// node, which has REDIS_STANDARD_SMALL's defaults again.
//
// Valkey, with cloud.google.com/go/memorystore/apiv1 and gcloud: a
// CLUSTER_DISABLED CUSTOM_MINI instance's primary runs maxmemory 3 GB,
// maxclients 16000 and maxmemory-clients 12%; `gcloud memorystore
// instances update --update-engine-configs=maxclients=40000` is refused.
// Holding 1.2 GB, `gcloud memorystore instances update
// --node-type=custom-pico` (1.08 GB) is refused naming CUSTOM_MICRO, and
// UpdateInstance to CUSTOM_MICRO (2 GB) is FAILED_PRECONDITION while one
// key is 130 MB.
func TestMemorystoreNodeTypeLimits2751(t *testing.T) {
	h := New(t)
	cc, project := redisClusterAdminClient(t, h) // skips without the admin API
	vc, _ := valkeyAdminClient(t, h)
	g := newGcloudSession(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	sfx := time.Now().UnixNano() % 1e8
	gb := func(v float64) string { return strconv.FormatInt(int64(v*(1<<30)), 10) }
	// want checks a node's CONFIG GET values.
	want := func(what string, cl *redis.Client, settings map[string]string) {
		t.Helper()
		for k, v := range settings {
			got, err := cl.ConfigGet(h.Context(), k).Result()
			if err != nil || got[k] != v {
				t.Errorf("%s: CONFIG GET %s = %v, %v; want %s", what, k, got, err, v)
			}
		}
	}
	gcloud := func(wantErr string, args ...string) {
		t.Helper()
		out, err := g.run(nil, args...)
		if wantErr == "" && err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		if wantErr != "" && (err == nil || !strings.Contains(out, wantErr)) {
			t.Errorf("gcloud %s: %v\n%s\nwant a refusal naming %q", strings.Join(args, " "), err, out, wantErr)
		}
	}

	// Redis Cluster.
	id := fmt.Sprintf("ntl-%d", sfx)
	name := parent + "/clusters/" + id
	op, err := cc.CreateCluster(h.Context(), &clusterpb.CreateClusterRequest{Parent: parent, ClusterId: id, Cluster: &clusterpb.Cluster{
		ShardCount: proto.Int32(1), ReplicaCount: proto.Int32(0), NodeType: clusterpb.NodeType_REDIS_STANDARD_SMALL,
		AuthorizationMode: clusterpb.AuthorizationMode_AUTH_MODE_DISABLED,
		PscConfigs:        []*clusterpb.PscConfig{{Network: "projects/" + project + "/global/networks/default"}},
	}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	t.Cleanup(func() {
		if op, err := cc.DeleteCluster(context.Background(), &clusterpb.DeleteClusterRequest{Name: name}); err == nil {
			_ = waitLRODone(memorystoreWait(t), op)
		}
	})
	cl, err := waitLRO(memorystoreWait(t), op)
	if err != nil {
		t.Fatalf("CreateCluster operation: %v", err)
	}
	// node is a client of the cluster's one node, through its discovery
	// endpoint, which stays across a node replacement (#2746).
	ep := cl.GetDiscoveryEndpoints()[0]
	node := func() *redis.Client {
		rc := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{net.JoinHostPort(ep.GetAddress(), strconv.Itoa(int(ep.GetPort())))},
			ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second})
		t.Cleanup(func() { rc.Close() })
		var one *redis.Client
		if err := rc.ForEachMaster(h.Context(), func(_ context.Context, c *redis.Client) error { one = c; return nil }); err != nil || one == nil {
			t.Fatalf("the cluster's node: %v", err)
		}
		return one
	}
	want("REDIS_STANDARD_SMALL", node(), map[string]string{"maxmemory": gb(5.2), "maxclients": "16000", "maxmemory-clients": "7%"})
	p, region := "--project="+project, "--region=us-central1"
	gcloud("maxclients=40000", "redis", "clusters", "update", id, p, region, "--update-redis-config=maxclients=40000")
	gcloud("", "redis", "clusters", "update", id, p, region, "--node-type=redis-highmem-medium")
	want("REDIS_HIGHMEM_MEDIUM", node(), map[string]string{"maxmemory": gb(10.4), "maxclients": "32000", "maxmemory-clients": "7%"})
	updateCluster := func(paths []string, in *clusterpb.Cluster) error {
		t.Helper()
		in.Name = name
		op, err := cc.UpdateCluster(h.Context(), &clusterpb.UpdateClusterRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: paths}, Cluster: in})
		if err != nil {
			return err
		}
		_, err = waitLRO(memorystoreWait(t), op)
		return err
	}
	if err := updateCluster([]string{"redis_configs"}, &clusterpb.Cluster{RedisConfigs: map[string]string{"maxclients": "50000", "maxmemory": "12gb"}}); err != nil {
		t.Fatalf("UpdateCluster redis_configs maxclients=50000 maxmemory=12gb: %v", err)
	}
	want("REDIS_HIGHMEM_MEDIUM with configs", node(), map[string]string{"maxmemory": gb(12), "maxclients": "50000"})
	for _, tc := range []struct {
		cfg  map[string]string
		code codes.Code
		want string
	}{
		{map[string]string{"maxclients": "50000"}, codes.InvalidArgument, "maxclients=50000"},
		{map[string]string{"maxmemory": "12gb"}, codes.InvalidArgument, "maxmemory"},
	} {
		err := updateCluster([]string{"node_type", "redis_configs"}, &clusterpb.Cluster{NodeType: clusterpb.NodeType_REDIS_STANDARD_SMALL, RedisConfigs: tc.cfg})
		if status.Code(err) != tc.code || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("UpdateCluster to REDIS_STANDARD_SMALL with %v: %v, want %v naming %q", tc.cfg, err, tc.code, tc.want)
		}
	}
	if err := updateCluster([]string{"redis_configs"}, &clusterpb.Cluster{}); err != nil {
		t.Fatalf("UpdateCluster redis_configs (none): %v", err)
	}
	want("REDIS_HIGHMEM_MEDIUM without configs", node(), map[string]string{"maxmemory": gb(10.4), "maxclients": "32000"})
	big := strings.Repeat("x", 130<<20)
	if err := node().Set(h.Context(), "big", big, 0).Err(); err != nil {
		t.Fatalf("SET a 130 MB key: %v", err)
	}
	err = updateCluster([]string{"node_type"}, &clusterpb.Cluster{NodeType: clusterpb.NodeType_REDIS_STANDARD_SMALL})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "128 MB") {
		t.Errorf("UpdateCluster to REDIS_STANDARD_SMALL with a 130 MB key: %v, want FAILED_PRECONDITION", err)
	}
	if err := node().Del(h.Context(), "big").Err(); err != nil {
		t.Fatal(err)
	}
	if err := updateCluster([]string{"node_type"}, &clusterpb.Cluster{NodeType: clusterpb.NodeType_REDIS_STANDARD_SMALL}); err != nil {
		t.Fatalf("UpdateCluster to REDIS_STANDARD_SMALL: %v", err)
	}
	want("REDIS_STANDARD_SMALL again", node(), map[string]string{"maxmemory": gb(5.2), "maxclients": "16000", "maxmemory-clients": "7%"})

	// Valkey, CLUSTER_DISABLED.
	vid := fmt.Sprintf("ntl-v-%d", sfx)
	vname := parent + "/instances/" + vid
	vop, err := vc.CreateInstance(h.Context(), &memorystorepb.CreateInstanceRequest{Parent: parent, InstanceId: vid, Instance: &memorystorepb.Instance{
		Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(0), NodeType: memorystorepb.Instance_CUSTOM_MINI,
		PscAutoConnections: []*memorystorepb.PscAutoConnection{{ProjectId: project, Network: "projects/" + project + "/global/networks/default"}}}})
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	t.Cleanup(func() {
		if op, err := vc.DeleteInstance(context.Background(), &memorystorepb.DeleteInstanceRequest{Name: vname}); err == nil {
			_ = waitLRODone(memorystoreWait(t), op)
		}
	})
	inst, err := waitLRO(memorystoreWait(t), vop)
	if err != nil {
		t.Fatalf("CreateInstance operation: %v", err)
	}
	primary := redis.NewClient(&redis.Options{Addr: valkeyEndpoint(t, inst, memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY),
		ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second})
	t.Cleanup(func() { primary.Close() })
	want("CUSTOM_MINI", primary, map[string]string{"maxmemory": gb(3), "maxclients": "16000", "maxmemory-clients": "12%"})
	gcloud("maxclients=40000", "memorystore", "instances", "update", vid, p, "--location=us-central1", "--update-engine-configs=maxclients=40000")
	// 11 values of 100 MB and one of 130 MB: 1.2 GB.
	value := strings.Repeat("v", 100<<20)
	for i := 0; i < 11; i++ {
		if err := primary.Set(h.Context(), fmt.Sprintf("v%d", i), value, 0).Err(); err != nil {
			t.Fatalf("SET a 100 MB value: %v", err)
		}
	}
	if err := primary.Set(h.Context(), "big", big, 0).Err(); err != nil {
		t.Fatalf("SET a 130 MB value: %v", err)
	}
	gcloud("recommended node type is CUSTOM_MICRO", "memorystore", "instances", "update", vid, p, "--location=us-central1", "--node-type=custom-pico")
	_, err = vc.UpdateInstance(h.Context(), &memorystorepb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"node_type"}},
		Instance: &memorystorepb.Instance{Name: vname, NodeType: memorystorepb.Instance_CUSTOM_MICRO}})
	if status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "128 MB") {
		t.Errorf("UpdateInstance to CUSTOM_MICRO with a 130 MB key: %v, want FAILED_PRECONDITION", err)
	}
	if got, err := vc.GetInstance(h.Context(), &memorystorepb.GetInstanceRequest{Name: vname}); err != nil || got.GetNodeType() != memorystorepb.Instance_CUSTOM_MINI || got.GetState() != memorystorepb.Instance_ACTIVE {
		t.Errorf("after the refusals: %v, %v; want ACTIVE CUSTOM_MINI", got, err)
	}
}
