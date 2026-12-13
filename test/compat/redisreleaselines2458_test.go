//go:build compat

package compat

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	redispb "cloud.google.com/go/redis/apiv1/redispb"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"github.com/redis/go-redis/v9"
	"google.golang.org/api/option"
	redisrest "google.golang.org/api/redis/v1"
)

// redisRESTClient is Google's REST client of redis.googleapis.com v1
// (google.golang.org/api/redis/v1) on the instance's Memorystore admin
// endpoint. It skips the test without one, so it never dials Google.
func redisRESTClient(t *testing.T, h *Harness) *redisrest.Service {
	t.Helper()
	endpoint := h.Endpoint(EnvMemorystoreAdmin)
	if endpoint == "" {
		t.Skip("no Memorystore admin endpoint")
	}
	v1, err := redisrest.NewService(h.Context(), option.WithEndpoint("http://"+endpoint+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	return v1
}

// waitRedisRESTOperation waits for operation name over the v1 REST client
// and fails the test when it fails.
func waitRedisRESTOperation(t *testing.T, h *Harness, v1 *redisrest.Service, name string) {
	t.Helper()
	for deadline := time.Now().Add(8 * time.Minute); ; time.Sleep(time.Second) {
		op, err := v1.Projects.Locations.Operations.Get(name).Context(h.Context()).Do()
		if err != nil {
			t.Fatalf("operations.get %s: %v", name, err)
		}
		if op.Done {
			if op.Error != nil {
				t.Fatalf("operation %s failed: %s", name, op.Error.Message)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("operation %s is not done", name)
		}
	}
}

// covers: google.cloud.redis.v1.CloudRedis/CreateInstance, google.cloud.redis.v1.CloudRedis/GetInstance, google.cloud.redis.v1.CloudRedis/UpdateInstance, google.cloud.redis.v1.CloudRedis/DeleteInstance
//
// TestRedisEveryLineMaintenanceRelease2458 (#2458): the self-service move
// onto the second maintenance release, for every redis_version line
// TestRedisSecondMaintenanceRelease2458 does not run (REDIS_7_0). An
// instance of each of REDIS_3_2, REDIS_4_0, REDIS_5_0, REDIS_6_X and
// REDIS_7_2, put on the line's previous release (CloudBurrow's control
// endpoint), runs the previous patch build (Redis 3.2.11, 4.0.13, 5.0.13,
// 6.2.23, Valkey 8.1.9) and lists the newer release in
// availableMaintenanceVersions (Google's REST client, and gcloud describe
// for one); a self-service update of maintenanceVersion (a v1
// instances.patch, and `gcloud redis instances update
// --maintenance-version` for REDIS_6_X) moves it onto the line's image
// (3.2.12, 4.0.14, 5.0.14, 6.2.24, 8.1.10) with the key written before.
func TestRedisEveryLineMaintenanceRelease2458(t *testing.T) {
	h := New(t)
	v1grpc, project := memorystoreAdminClient(t, h) // skips without the admin API
	v1 := redisRESTClient(t, h)
	g := newGcloudSession(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	p, region := "--project="+project, "--region=us-central1"

	type line struct {
		version, key, previous, current string
		gcloud                          bool
		id, name                        string
	}
	lines := []*line{
		{version: "REDIS_3_2", key: "redis_version", previous: "3.2.11", current: "3.2.12"},
		{version: "REDIS_4_0", key: "redis_version", previous: "4.0.13", current: "4.0.14"},
		{version: "REDIS_5_0", key: "redis_version", previous: "5.0.13", current: "5.0.14"},
		{version: "REDIS_6_X", key: "redis_version", previous: "6.2.23", current: "6.2.24", gcloud: true},
		{version: "REDIS_7_2", key: "valkey_version", previous: "8.1.9", current: "8.1.10"},
	}
	sfx := time.Now().UnixNano() % 1e7
	// The creates run at once; each is waited for after.
	var ops []string
	for _, l := range lines {
		l.id = fmt.Sprintf("rl-%s-%d", strings.ToLower(strings.ReplaceAll(l.version, "_", "")), sfx)
		l.name = parent + "/instances/" + l.id
		name := l.name
		t.Cleanup(func() {
			if op, err := v1grpc.DeleteInstance(h.Context(), &redispb.DeleteInstanceRequest{Name: name}); err == nil {
				_ = waitLRODone(h.Context(), op)
			}
		})
		op, err := v1.Projects.Locations.Instances.Create(parent, &redisrest.Instance{Tier: "BASIC", MemorySizeGb: 1, RedisVersion: l.version}).
			InstanceId(l.id).Context(h.Context()).Do()
		if err != nil {
			t.Fatalf("v1 instances.create %s: %v", l.version, err)
		}
		ops = append(ops, op.Name)
	}
	for _, op := range ops {
		waitRedisRESTOperation(t, h, v1, op)
	}
	release := func(l *line, want string, available []string) *redisrest.Instance {
		t.Helper()
		got, err := v1.Projects.Locations.Instances.Get(l.name).Context(h.Context()).Do()
		if err != nil || got.MaintenanceVersion != want || strings.Join(got.AvailableMaintenanceVersions, ",") != strings.Join(available, ",") || got.State != "READY" {
			t.Fatalf("%s: v1 instances.get = %+v, %v; want maintenanceVersion %s, available %v, READY", l.version, got, err, want, available)
		}
		return got
	}
	client := func(l *line, inst *redisrest.Instance, want string) *redis.Client {
		t.Helper()
		rc := redis.NewClient(&redis.Options{Addr: net.JoinHostPort(inst.Host, strconv.Itoa(int(inst.Port)))})
		t.Cleanup(func() { _ = rc.Close() })
		info, err := rc.Info(h.Context(), "server").Result()
		if err != nil || serverVersion(info, l.key) != want {
			t.Fatalf("%s: INFO server's %s = %q, %v; want %s", l.version, l.key, serverVersion(info, l.key), err, want)
		}
		return rc
	}
	for _, l := range lines {
		release(l, currentRedisRelease, nil)
	}
	ops = ops[:0]
	for _, l := range lines {
		ops = append(ops, setRedisRelease(t, h, l.name, previousRedisRelease))
	}
	for _, op := range ops {
		waitRedisRESTOperation(t, h, v1, op)
	}
	for _, l := range lines {
		inst := release(l, previousRedisRelease, []string{currentRedisRelease})
		if err := client(l, inst, l.previous).Set(h.Context(), "before-move", l.version, 0).Err(); err != nil {
			t.Fatalf("%s: SET: %v", l.version, err)
		}
	}
	// The moves: v1 patches at once, then gcloud's, which waits.
	ops = ops[:0]
	for _, l := range lines {
		if l.gcloud {
			continue
		}
		op, err := v1.Projects.Locations.Instances.Patch(l.name, &redisrest.Instance{MaintenanceVersion: currentRedisRelease}).
			UpdateMask("maintenanceVersion").Context(h.Context()).Do()
		if err != nil {
			t.Fatalf("%s: v1 instances.patch maintenanceVersion=%s: %v", l.version, currentRedisRelease, err)
		}
		ops = append(ops, op.Name)
	}
	for _, l := range lines {
		if !l.gcloud {
			continue
		}
		if got := strings.TrimSpace(g.must("redis", "instances", "describe", l.id, p, region, "--format=value(availableMaintenanceVersions)")); got != currentRedisRelease {
			t.Errorf("%s: gcloud describe's availableMaintenanceVersions = %q", l.version, got)
		}
		g.must("redis", "instances", "update", l.id, p, region, "--maintenance-version="+currentRedisRelease, "--quiet")
	}
	for _, op := range ops {
		waitRedisRESTOperation(t, h, v1, op)
	}
	for _, l := range lines {
		inst := release(l, currentRedisRelease, nil)
		if got, err := client(l, inst, l.current).Get(h.Context(), "before-move").Result(); err != nil || got != l.version {
			t.Errorf("%s: after the move GET before-move = %q, %v; want %s", l.version, got, err, l.version)
		}
	}
}

// covers: google.cloud.redis.cluster.v1.CloudRedisCluster/CreateCluster, google.cloud.redis.cluster.v1.CloudRedisCluster/GetCluster, google.cloud.redis.cluster.v1.CloudRedisCluster/UpdateCluster, google.cloud.redis.cluster.v1.CloudRedisCluster/DeleteCluster
//
// TestRedisClusterTargetNodeType2458 (#2458): while an update adds a
// shard and changes the node type, Google's REST client
// (google.golang.org/api/redis/v1) reads the cluster UPDATING with
// stateInfo.updateInfo.targetShardCount and targetNodeType, the fields
// no published proto has; once the operation is done the cluster is
// ACTIVE on the new shape and node type, with no updateInfo.
func TestRedisClusterTargetNodeType2458(t *testing.T) {
	h := New(t)
	clusters, project := redisClusterAdminClient(t, h) // skips without the admin API
	v1 := redisRESTClient(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	cid := fmt.Sprintf("tnt-%d", time.Now().UnixNano()%1e8)
	cname := parent + "/clusters/" + cid
	t.Cleanup(func() {
		if op, err := clusters.DeleteCluster(h.Context(), &clusterpb.DeleteClusterRequest{Name: cname}); err == nil {
			_ = waitLRODone(h.Context(), op)
		}
	})
	cop, err := v1.Projects.Locations.Clusters.Create(parent, &redisrest.Cluster{
		ShardCount: 1, NodeType: "REDIS_SHARED_CORE_NANO",
		PscConfigs: []*redisrest.PscConfig{{Network: "projects/" + project + "/global/networks/default"}},
	}).ClusterId(cid).Context(h.Context()).Do()
	if err != nil {
		t.Fatalf("v1 clusters.create: %v", err)
	}
	waitRedisRESTOperation(t, h, v1, cop.Name)

	uop, err := v1.Projects.Locations.Clusters.Patch(cname, &redisrest.Cluster{ShardCount: 2, NodeType: "REDIS_STANDARD_SMALL"}).
		UpdateMask("shardCount,nodeType").Context(h.Context()).Do()
	if err != nil {
		t.Fatalf("v1 clusters.patch shardCount=2 nodeType=REDIS_STANDARD_SMALL: %v", err)
	}
	cl, err := v1.Projects.Locations.Clusters.Get(cname).Context(h.Context()).Do()
	if err != nil {
		t.Fatalf("v1 clusters.get during the update: %v", err)
	}
	if cl.State != "UPDATING" || cl.StateInfo == nil || cl.StateInfo.UpdateInfo == nil ||
		cl.StateInfo.UpdateInfo.TargetShardCount != 2 || cl.StateInfo.UpdateInfo.TargetNodeType != "REDIS_STANDARD_SMALL" {
		t.Errorf("v1 clusters.get during the update: state %s, stateInfo %+v; want UPDATING, targetShardCount 2, targetNodeType REDIS_STANDARD_SMALL",
			cl.State, func() any {
				if cl.StateInfo == nil {
					return nil
				}
				return cl.StateInfo.UpdateInfo
			}())
	}
	waitRedisRESTOperation(t, h, v1, uop.Name)
	cl, err = v1.Projects.Locations.Clusters.Get(cname).Context(h.Context()).Do()
	if err != nil || cl.State != "ACTIVE" || cl.ShardCount != 2 || cl.NodeType != "REDIS_STANDARD_SMALL" ||
		(cl.StateInfo != nil && cl.StateInfo.UpdateInfo != nil) {
		t.Errorf("v1 clusters.get after the update = %+v, %v; want ACTIVE, 2 shards of REDIS_STANDARD_SMALL, no updateInfo", cl, err)
	}
}
