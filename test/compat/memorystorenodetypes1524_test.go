//go:build compat

package compat

import (
	"context"
	"fmt"
	"net"
	"strconv"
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

// covers: google.cloud.memorystore.v1.Memorystore/CreateInstance, google.cloud.memorystore.v1.Memorystore/UpdateInstance
//
// TestMemorystoreValkeyNodeTypes1524, with cloud.google.com/go/memorystore/
// apiv1: the node types beyond the first four, as Google's node
// specification lists them. A CLUSTER_DISABLED instance of custom-mini
// (3.75 GB) runs a primary whose maxmemory is 3.75 GB and serves SET/GET;
// UpdateInstance to standard-large sets 26 GB on the running node, the key
// kept. custom-pico in CLUSTER mode is 400, as Google takes the custom
// types for Cluster Mode Disabled instances only.
func TestMemorystoreValkeyNodeTypes1524(t *testing.T) {
	ops, cancelOps := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancelOps()
	h := New(t)
	c, project := valkeyAdminClient(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	network := "projects/" + project + "/global/networks/default"
	psc := []*memorystorepb.PscAutoConnection{{ProjectId: project, Network: network}}

	_, err := c.CreateInstance(h.Context(), &memorystorepb.CreateInstanceRequest{Parent: parent, InstanceId: fmt.Sprintf("compat-vp-%d", time.Now().UnixNano()%1e8),
		Instance: &memorystorepb.Instance{ShardCount: 1, NodeType: memorystorepb.Instance_CUSTOM_PICO, PscAutoConnections: psc}})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("CreateInstance of CUSTOM_PICO in CLUSTER mode: %v, want InvalidArgument", err)
	}

	id := fmt.Sprintf("compat-vn-%d", time.Now().UnixNano()%1e8)
	name := parent + "/instances/" + id
	op, err := c.CreateInstance(h.Context(), &memorystorepb.CreateInstanceRequest{Parent: parent, InstanceId: id, Instance: &memorystorepb.Instance{
		Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(0), NodeType: memorystorepb.Instance_CUSTOM_MINI, PscAutoConnections: psc}})
	if err != nil {
		t.Fatalf("CreateInstance: %v", err)
	}
	t.Cleanup(func() {
		if op, err := c.DeleteInstance(h.Context(), &memorystorepb.DeleteInstanceRequest{Name: name}); err == nil {
			_ = waitLRODone(h.Context(), op)
		}
	})
	inst, err := waitLRO(ops, op)
	if err != nil {
		t.Fatalf("CreateInstance operation: %v", err)
	}
	if inst.GetNodeType() != memorystorepb.Instance_CUSTOM_MINI || inst.GetNodeConfig().GetSizeGb() != 3.75 {
		t.Fatalf("created instance = %v", inst)
	}
	primary := redis.NewClient(&redis.Options{Addr: valkeyEndpoint(t, inst, memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY)})
	defer primary.Close()
	maxmemory := func(gb float64) {
		t.Helper()
		var cfg map[string]string
		for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
			if cfg, err = primary.ConfigGet(h.Context(), "maxmemory").Result(); err == nil && cfg["maxmemory"] == strconv.FormatInt(int64(gb*(1<<30)), 10) {
				return
			}
		}
		t.Errorf("maxmemory = %v, %v; want %v GB", cfg, err, gb)
	}
	maxmemory(3.75)
	if err := primary.Set(h.Context(), "greeting", "hello", 0).Err(); err != nil {
		t.Fatalf("SET: %v", err)
	}

	_, err = c.UpdateInstance(h.Context(), &memorystorepb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"node_type"}},
		Instance: &memorystorepb.Instance{Name: name, NodeType: 99}})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("UpdateInstance to node type 99: %v, want InvalidArgument", err)
	}
	uop, err := c.UpdateInstance(h.Context(), &memorystorepb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"node_type"}},
		Instance: &memorystorepb.Instance{Name: name, NodeType: memorystorepb.Instance_STANDARD_LARGE}})
	if err != nil {
		t.Fatalf("UpdateInstance node_type: %v", err)
	}
	if inst, err = waitValkeyOp(t, h, uop); err != nil || inst.GetNodeType() != memorystorepb.Instance_STANDARD_LARGE || inst.GetNodeConfig().GetSizeGb() != 26 {
		t.Fatalf("UpdateInstance node_type operation = %v, %v", inst, err)
	}
	maxmemory(26)
	if v, err := primary.Get(h.Context(), "greeting").Result(); v != "hello" {
		t.Errorf("GET after the node type change = %q, %v", v, err)
	}
}

// covers: google.cloud.redis.cluster.v1.CloudRedisCluster/CreateCluster, google.cloud.redis.cluster.v1.CloudRedisCluster/UpdateCluster
//
// TestMemorystoreRedisClusterNodeTypes1524, with cloud.google.com/go/redis/
// cluster/apiv1: redis-highcpu-medium (13 GB) and redis-highmem-2xlarge
// (110 GB), two of the node types Google's node specification lists beyond
// the first four: a 1-shard cluster of redis-highcpu-medium is 13 GB with
// that maxmemory on its node; UpdateCluster to redis-highmem-2xlarge makes
// it 110 GB, the keys kept. The update replaces the node (#2713), so the
// keys and size are read through a client of the discovery endpoint the
// cluster has after it, which moves with the nodes here (#2746), as
// TestRedisClusterRescheduleMaintenance reads them after a maintenance
// event.
func TestMemorystoreRedisClusterNodeTypes1524(t *testing.T) {
	ops, cancelOps := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancelOps()
	h := New(t)
	c, project := redisClusterAdminClient(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("compat-cn-%d", time.Now().UnixNano()%1e8)
	name := parent + "/clusters/" + id
	op, err := c.CreateCluster(h.Context(), &clusterpb.CreateClusterRequest{Parent: parent, ClusterId: id, Cluster: &clusterpb.Cluster{
		ShardCount: proto.Int32(1), ReplicaCount: proto.Int32(0), NodeType: clusterpb.NodeType_REDIS_HIGHCPU_MEDIUM,
		AuthorizationMode: clusterpb.AuthorizationMode_AUTH_MODE_DISABLED,
		PscConfigs:        []*clusterpb.PscConfig{{Network: "projects/" + project + "/global/networks/default"}},
	}})
	if err != nil {
		t.Fatalf("CreateCluster: %v", err)
	}
	t.Cleanup(func() {
		if op, err := c.DeleteCluster(h.Context(), &clusterpb.DeleteClusterRequest{Name: name}); err == nil {
			_ = waitLRODone(h.Context(), op)
		}
	})
	cl, err := waitLRO(ops, op)
	if err != nil {
		t.Fatalf("CreateCluster operation: %v", err)
	}
	if cl.GetNodeType() != clusterpb.NodeType_REDIS_HIGHCPU_MEDIUM || cl.GetSizeGb() != 13 || len(cl.GetDiscoveryEndpoints()) != 1 {
		t.Fatalf("created cluster = %v", cl)
	}
	ep := cl.GetDiscoveryEndpoints()[0]
	rc := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{net.JoinHostPort(ep.GetAddress(), strconv.Itoa(int(ep.GetPort())))}})
	t.Cleanup(func() { rc.Close() })
	maxmemory := func(gb float64) {
		t.Helper()
		var last error
		for deadline := time.Now().Add(time.Minute); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
			last = rc.ForEachShard(h.Context(), func(ctx2 context.Context, m *redis.Client) error {
				cfg, err := m.ConfigGet(ctx2, "maxmemory").Result()
				if err != nil {
					return err
				}
				if cfg["maxmemory"] != strconv.FormatInt(int64(gb*(1<<30)), 10) {
					return fmt.Errorf("node %s: maxmemory %s, want %v GB", m.Options().Addr, cfg["maxmemory"], gb)
				}
				return nil
			})
			if last == nil {
				return
			}
		}
		t.Error(last)
	}
	maxmemory(13)
	clusterKeys(t, h, rc, "nt", 20, true)

	uop, err := c.UpdateCluster(h.Context(), &clusterpb.UpdateClusterRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"node_type"}},
		Cluster: &clusterpb.Cluster{Name: name, NodeType: clusterpb.NodeType_REDIS_HIGHMEM_2XLARGE}})
	if err != nil {
		t.Fatalf("UpdateCluster node_type: %v", err)
	}
	if cl, err = waitLRO(ops, uop); err != nil || cl.GetNodeType() != clusterpb.NodeType_REDIS_HIGHMEM_2XLARGE || cl.GetSizeGb() != 110 {
		t.Fatalf("UpdateCluster node_type operation = %v, %v", cl, err)
	}
	ep = cl.GetDiscoveryEndpoints()[0]
	rc = redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{net.JoinHostPort(ep.GetAddress(), strconv.Itoa(int(ep.GetPort())))}})
	t.Cleanup(func() { rc.Close() })
	maxmemory(110)
	clusterKeys(t, h, rc, "nt", 20, false)
}
