//go:build compat

package compat

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// clusterMaxMemory is every node's INFO memory maxmemory, by node address.
func clusterMaxMemory(h *Harness, rc *redis.ClusterClient) map[string]string {
	var mu sync.Mutex
	out := map[string]string{}
	_ = rc.ForEachShard(h.Context(), func(ctx context.Context, c *redis.Client) error {
		info, err := c.Info(ctx, "memory").Result()
		if err != nil {
			return err
		}
		for _, l := range strings.Split(info, "\n") {
			if v, ok := strings.CutPrefix(strings.TrimSpace(l), "maxmemory:"); ok {
				mu.Lock()
				out[c.Options().Addr] = v
				mu.Unlock()
			}
		}
		return nil
	})
	return out
}

// covers: google.cloud.redis.cluster.v1.CloudRedisCluster/CreateCluster, google.cloud.redis.cluster.v1.CloudRedisCluster/GetCluster, google.cloud.redis.cluster.v1.CloudRedisCluster/UpdateCluster, google.cloud.redis.cluster.v1.CloudRedisCluster/DeleteCluster
//
// TestRedisClusterNodeTypeAlone2713 (#2713): a node type change on its
// own replaces the nodes, as Google's "About scaling instance capacity"
// says vertical scaling is "similar to what happens with a maintenance
// operation" and "the availability of your cluster isn't impacted". A
// one-shard cluster of REDIS_SHARED_CORE_NANO with a replica, keys
// written. cloud.google.com/go/redis/cluster/apiv1's UpdateCluster of
// node_type alone (REDIS_STANDARD_SMALL), then `gcloud redis clusters
// update --node-type=redis-highmem-medium --async`: each time, until the
// operation is done Google's REST client reads the cluster UPDATING with
// stateInfo.updateInfo.targetNodeType, the keys are read throughout, never
// failing for 15 s on end; then the cluster is ACTIVE with no updateInfo,
// every node is new (CLUSTER NODES names none of the old IDs) and has the
// new type's maxmemory, and the keys are kept. A change back to
// redis-shared-core-nano is INVALID_ARGUMENT ("You can't scale your
// cluster down to the redis-shared-core-nano node type").
func TestRedisClusterNodeTypeAlone2713(t *testing.T) {
	h := New(t)
	c, project := redisClusterAdminClient(t, h) // skips without the admin API
	v1 := redisRESTClient(t, h)
	g := newGcloudSession(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	id := fmt.Sprintf("nt-%d", time.Now().UnixNano()%1e8)
	name := parent + "/clusters/" + id
	op, err := c.CreateCluster(h.Context(), &clusterpb.CreateClusterRequest{Parent: parent, ClusterId: id, Cluster: &clusterpb.Cluster{
		ShardCount: proto.Int32(1), ReplicaCount: proto.Int32(1), NodeType: clusterpb.NodeType_REDIS_SHARED_CORE_NANO,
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
	// client is a cluster client on cl's discovery endpoint: a new one
	// for each step, since a client's view keeps the nodes it last saw.
	client := func(cl *clusterpb.Cluster) *redis.ClusterClient {
		ep := cl.GetDiscoveryEndpoints()[0]
		rc := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{net.JoinHostPort(ep.GetAddress(), strconv.Itoa(int(ep.GetPort())))}})
		t.Cleanup(func() { rc.Close() })
		return rc
	}
	clusterKeys(t, h, client(cl), "nt", 20, true)

	// change runs start, then until its operation (opName) is done reads
	// the cluster over REST and the keys, and checks what it ends on.
	change := func(what, want string, start func() string) {
		t.Helper()
		cur, err := c.GetCluster(h.Context(), &clusterpb.GetClusterRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		rc := client(cur)
		before := clusterNodeIDs(h, rc)
		if len(before) != 2 {
			t.Fatalf("%s: CLUSTER NODES before = %v", what, before)
		}
		opName := start()
		sawTarget := false
		lastRead, longest := time.Now(), time.Duration(0)
		for deadline := time.Now().Add(8 * time.Minute); ; time.Sleep(500 * time.Millisecond) {
			cur, err := v1.Projects.Locations.Operations.Get(opName).Context(h.Context()).Do()
			if err != nil {
				t.Fatalf("%s: operations.get: %v", what, err)
			}
			if !cur.Done {
				got, err := v1.Projects.Locations.Clusters.Get(name).Context(h.Context()).Do()
				if err != nil {
					t.Fatalf("%s: v1 clusters.get during the update: %v", what, err)
				}
				// Read again: the operation may have ended meanwhile.
				if cur, err = v1.Projects.Locations.Operations.Get(opName).Context(h.Context()).Do(); err == nil && !cur.Done {
					if got.State != "UPDATING" || got.StateInfo == nil || got.StateInfo.UpdateInfo == nil || got.StateInfo.UpdateInfo.TargetNodeType != want {
						t.Errorf("%s: during the update state %s stateInfo %+v; want UPDATING, targetNodeType %s", what, got.State, got.StateInfo, want)
					} else {
						sawTarget = true
					}
				}
			}
			ok := true
			for i := 0; i < 20 && ok; i++ {
				v, err := rc.Get(h.Context(), fmt.Sprintf("nt-%d", i)).Result()
				ok = err == nil && v == strconv.Itoa(i)
			}
			if ok {
				lastRead = time.Now()
			} else if gap := time.Since(lastRead); gap > longest {
				longest = gap
			}
			if cur != nil && cur.Done {
				if cur.Error != nil {
					t.Fatalf("%s: operation failed: %s", what, cur.Error.Message)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: the operation is not done", what)
			}
		}
		if !sawTarget {
			t.Errorf("%s: the cluster was never read UPDATING with targetNodeType %s", what, want)
		}
		if longest > 15*time.Second {
			t.Errorf("%s: the keys could not be read for %s on end", what, longest.Round(time.Second))
		}
		got, err := c.GetCluster(h.Context(), &clusterpb.GetClusterRequest{Name: name})
		if err != nil || got.GetState() != clusterpb.Cluster_ACTIVE || got.GetNodeType().String() != want || got.GetStateInfo().GetUpdateInfo() != nil {
			t.Fatalf("%s: after the update %v, %v; want ACTIVE %s with no updateInfo", what, got, err, want)
		}
		rc = client(got)
		after := clusterNodeIDs(h, rc)
		replaced := len(after) == 2
		for id := range after {
			replaced = replaced && !before[id]
		}
		if !replaced {
			t.Errorf("%s: CLUSTER NODES before %v, after %v; want every node replaced", what, before, after)
		}
		// Google's default writable keyspace (the default maxmemory,
		// #2751): REDIS_STANDARD_SMALL 5.2 GB, REDIS_HIGHMEM_MEDIUM 10.4 GB.
		gb := map[string]float64{"REDIS_STANDARD_SMALL": 5.2, "REDIS_HIGHMEM_MEDIUM": 10.4}[want]
		wantMax := strconv.FormatInt(int64(gb*(1<<30)), 10)
		mm := clusterMaxMemory(h, rc)
		if len(mm) != 2 {
			t.Errorf("%s: maxmemory of %d nodes: %v", what, len(mm), mm)
		}
		for addr, v := range mm {
			if v != wantMax {
				t.Errorf("%s: node %s maxmemory %s, want %s (%s)", what, addr, v, wantMax, want)
			}
		}
		clusterKeys(t, h, rc, "nt", 20, false)
	}

	change("UpdateCluster node_type", "REDIS_STANDARD_SMALL", func() string {
		op, err := c.UpdateCluster(h.Context(), &clusterpb.UpdateClusterRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"node_type"}},
			Cluster: &clusterpb.Cluster{Name: name, NodeType: clusterpb.NodeType_REDIS_STANDARD_SMALL}})
		if err != nil {
			t.Fatalf("UpdateCluster node_type=REDIS_STANDARD_SMALL: %v", err)
		}
		return op.Name()
	})
	change("gcloud redis clusters update --node-type", "REDIS_HIGHMEM_MEDIUM", func() string {
		out := g.must("redis", "clusters", "update", id, "--project="+project, "--region=us-central1",
			"--node-type=redis-highmem-medium", "--async", "--format=value(name)")
		opName := strings.TrimSpace(out)
		if i := strings.LastIndex(opName, "\n"); i >= 0 {
			opName = strings.TrimSpace(opName[i+1:])
		}
		if !strings.Contains(opName, "/operations/") {
			t.Fatalf("gcloud redis clusters update --async printed %q, want the operation's name", out)
		}
		return opName
	})
	_, err = c.UpdateCluster(h.Context(), &clusterpb.UpdateClusterRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"node_type"}},
		Cluster: &clusterpb.Cluster{Name: name, NodeType: clusterpb.NodeType_REDIS_SHARED_CORE_NANO}})
	wantRedisCode(t, "UpdateCluster node_type=REDIS_SHARED_CORE_NANO", err, codes.InvalidArgument)
}
