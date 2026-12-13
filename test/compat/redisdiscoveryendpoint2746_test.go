//go:build compat

package compat

import (
	"fmt"
	"net"
	"strconv"
	"testing"
	"time"

	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"github.com/redis/go-redis/v9"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// covers: google.cloud.redis.cluster.v1.CloudRedisCluster/CreateCluster, google.cloud.redis.cluster.v1.CloudRedisCluster/GetCluster, google.cloud.redis.cluster.v1.CloudRedisCluster/UpdateCluster, google.cloud.redis.cluster.v1.CloudRedisCluster/DeleteCluster
//
// TestRedisClusterDiscoveryEndpointFixed2746 (#2746): a cluster's
// discovery endpoint "remains unchanged throughout the lifecycle of the
// cluster instance, even during maintenance, or by any other action you
// take such as scaling in or out or changing replica counts" (Google's
// cluster node specification, "Discovery endpoint"). A one-shard cluster
// of REDIS_SHARED_CORE_NANO with no replica, the case where a client has
// nothing to fall back on but its seed address: a go-redis cluster client
// opened on the discovery endpoint writes keys; cloud.google.com/go/redis/
// cluster/apiv1's UpdateCluster of node_type alone (REDIS_STANDARD_SMALL)
// replaces the node (#2713). After it GetCluster's discovery endpoint and
// its PSC connection are the same address and port (and the REST API's
// pscConnections port is the discovery endpoint's), the same client finds
// the new node (CLUSTER NODES names no old ID, CLUSTER SHARDS the node's
// address) and reads the keys, and a client opened after it too.
func TestRedisClusterDiscoveryEndpointFixed2746(t *testing.T) {
	h := New(t)
	c, project := redisClusterAdminClient(t, h) // skips without the admin API
	v1 := redisRESTClient(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("disc-%d", time.Now().UnixNano()%1e8)
	name := parent + "/clusters/" + id
	op, err := c.CreateCluster(h.Context(), &clusterpb.CreateClusterRequest{Parent: parent, ClusterId: id, Cluster: &clusterpb.Cluster{
		ShardCount: proto.Int32(1), ReplicaCount: proto.Int32(0), NodeType: clusterpb.NodeType_REDIS_SHARED_CORE_NANO,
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
	cl, err := waitLRO(memorystoreWait(t), op)
	if err != nil {
		t.Fatalf("CreateCluster operation: %v", err)
	}
	if len(cl.GetDiscoveryEndpoints()) != 1 || len(cl.GetPscConnections()) != 1 {
		t.Fatalf("created cluster = %v", cl)
	}
	ep := cl.GetDiscoveryEndpoints()[0]
	disc := net.JoinHostPort(ep.GetAddress(), strconv.Itoa(int(ep.GetPort())))
	pscAddr := cl.GetPscConnections()[0].GetAddress()
	rc := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{disc}})
	t.Cleanup(func() { rc.Close() })
	clusterKeys(t, h, rc, "disc", 20, true)
	before := clusterNodeIDs(h, rc)
	if len(before) != 1 {
		t.Fatalf("CLUSTER NODES before = %v", before)
	}

	uop, err := c.UpdateCluster(h.Context(), &clusterpb.UpdateClusterRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"node_type"}},
		Cluster: &clusterpb.Cluster{Name: name, NodeType: clusterpb.NodeType_REDIS_STANDARD_SMALL}})
	if err != nil {
		t.Fatalf("UpdateCluster node_type: %v", err)
	}
	if cl, err = waitLRO(memorystoreWait(t), uop); err != nil || cl.GetNodeType() != clusterpb.NodeType_REDIS_STANDARD_SMALL {
		t.Fatalf("UpdateCluster node_type operation = %v, %v", cl, err)
	}
	got, err := c.GetCluster(h.Context(), &clusterpb.GetClusterRequest{Name: name})
	if err != nil {
		t.Fatal(err)
	}
	if eps := got.GetDiscoveryEndpoints(); len(eps) != 1 || net.JoinHostPort(eps[0].GetAddress(), strconv.Itoa(int(eps[0].GetPort()))) != disc {
		t.Errorf("after the node type change discovery_endpoints = %v; want %s, as before it", eps, disc)
	}
	if pcs := got.GetPscConnections(); len(pcs) != 1 || pcs[0].GetAddress() != pscAddr {
		t.Errorf("after the node type change psc_connections = %v; want the address %s, as before it", pcs, pscAddr)
	}
	rest, err := v1.Projects.Locations.Clusters.Get(name).Context(h.Context()).Do()
	if err != nil {
		t.Fatalf("v1 clusters.get: %v", err)
	}
	if len(rest.PscConnections) != 1 || rest.PscConnections[0].Port != int64(ep.GetPort()) || rest.PscConnections[0].Address != ep.GetAddress() {
		t.Errorf("v1 pscConnections = %+v; want %s", rest.PscConnections, disc)
	}

	// The client opened before the replacement, through the same seed.
	var after map[string]bool
	eventuallyTrue(t, "the first client finds the new node", func() bool {
		after = clusterNodeIDs(h, rc)
		if len(after) != 1 {
			return false
		}
		for id := range after {
			if before[id] {
				return false
			}
		}
		return true
	})
	shards, err := rc.ClusterShards(h.Context()).Result()
	if err != nil || len(shards) != 1 || len(shards[0].Nodes) != 1 {
		t.Fatalf("CLUSTER SHARDS through the first client = %+v, %v", shards, err)
	}
	if n := shards[0].Nodes[0]; n.Role != "master" || n.Port == 0 || net.JoinHostPort(n.IP, strconv.FormatInt(n.Port, 10)) == disc {
		t.Errorf("CLUSTER SHARDS node = %+v; want the new primary at a node address of its own", n)
	}
	eventuallyTrue(t, "the first client reads the keys after the replacement", func() bool {
		for i := 0; i < 20; i++ {
			if v, err := rc.Get(h.Context(), fmt.Sprintf("disc-%d", i)).Result(); err != nil || v != strconv.Itoa(i) {
				return false
			}
		}
		return true
	})
	fresh := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{disc}})
	t.Cleanup(func() { fresh.Close() })
	clusterKeys(t, h, fresh, "disc", 20, false)
}
