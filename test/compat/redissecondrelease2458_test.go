//go:build compat

package compat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	redispb "cloud.google.com/go/redis/apiv1/redispb"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"github.com/redis/go-redis/v9"
	"google.golang.org/api/option"
	redisrest "google.golang.org/api/redis/v1"
	redisbetarest "google.golang.org/api/redis/v1beta1"
)

// The releases of every Memorystore for Redis line (#2446).
const (
	previousRedisRelease = "20261101_00_00"
	currentRedisRelease  = "20261201_00_00"
)

// setRedisRelease puts a Redis instance or cluster on release through
// CloudBurrow's control endpoint (:setMaintenanceVersion, #2446), not a
// Memorystore API, and answers the operation it runs.
func setRedisRelease(t *testing.T, h *Harness, name, release string) string {
	t.Helper()
	url := "http://" + h.Endpoint(EnvMemorystoreAdmin) + "/cloudburrow/v1/" + name + ":setMaintenanceVersion"
	res, err := http.Post(url, "application/json", bytes.NewBufferString(`{"maintenanceVersion":"`+release+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out struct {
		Name, Operation string
	}
	if err := json.NewDecoder(res.Body).Decode(&out); err != nil || res.StatusCode != http.StatusOK || out.Operation == "" {
		t.Fatalf("setMaintenanceVersion %s: %d %+v %v", release, res.StatusCode, out, err)
	}
	return out.Operation
}

// serverVersion is INFO server's version line, key (redis_version or
// valkey_version).
func serverVersion(info, key string) string {
	for _, l := range strings.Split(info, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(l), key+":"); ok {
			return v
		}
	}
	return ""
}

// covers: google.cloud.redis.v1.CloudRedis/UpdateInstance, google.cloud.redis.v1.CloudRedis/GetInstance, google.cloud.redis.cluster.v1.CloudRedisCluster/UpdateCluster, google.cloud.redis.cluster.v1.CloudRedisCluster/GetCluster, google.cloud.redis.cluster.v1.CloudRedisCluster/BackupCluster, google.cloud.redis.cluster.v1.CloudRedisCluster/GetBackupCollection, google.cloud.redis.cluster.v1.CloudRedisCluster/CreateAclPolicy, google.cloud.redis.cluster.v1.CloudRedisCluster/UpdateAclPolicy, google.cloud.redis.cluster.v1.CloudRedisCluster/GetAclPolicy
//
// TestRedisSecondMaintenanceRelease2458 (#2446, #2458), with Google's REST
// clients of redis.googleapis.com (google.golang.org/api/redis/v1 and
// v1beta1), gcloud and go-redis: a REDIS_7_0 instance put on the line's
// previous release (CloudBurrow's control endpoint) runs Redis 7.0.14 and
// lists the newer release in availableMaintenanceVersions; a v1 update of
// maintenanceVersion moves it onto Redis 7.0.15, the key written before
// kept, and so does `gcloud redis instances update --maintenance-version`.
// A Redis cluster on the previous release runs Valkey 8.1.9; `gcloud redis
// clusters update --maintenance-version`, and a v1 update, move it onto
// 8.1.10 with its data, and their operations are done only once the nodes
// run it (#2458). The nested fields read back over JSON:
// pscConnections[].port, a backup collection's counts and times and an ACL
// policy's version.
func TestRedisSecondMaintenanceRelease2458(t *testing.T) {
	h := New(t)
	v1grpc, project := memorystoreAdminClient(t, h) // skips without the admin API
	clusters, _ := redisClusterAdminClient(t, h)
	endpoint := h.Endpoint(EnvMemorystoreAdmin)
	if endpoint == "" {
		t.Skip("no Memorystore admin endpoint")
	}
	v1, err := redisrest.NewService(h.Context(), option.WithEndpoint("http://"+endpoint+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	beta, err := redisbetarest.NewService(h.Context(), option.WithEndpoint("http://"+endpoint+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	g := newGcloudSession(t, h)
	parent := "projects/" + project + "/locations/us-central1"
	p, region := "--project="+project, "--region=us-central1"
	wait := func(name string) {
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

	// An instance of REDIS_7_0.
	id := fmt.Sprintf("sr-%d", time.Now().UnixNano()%1e8)
	name := parent + "/instances/" + id
	t.Cleanup(func() {
		if op, err := v1grpc.DeleteInstance(h.Context(), &redispb.DeleteInstanceRequest{Name: name}); err == nil {
			_ = waitLRODone(h.Context(), op)
		}
	})
	op, err := v1.Projects.Locations.Instances.Create(parent, &redisrest.Instance{Tier: "BASIC", MemorySizeGb: 1, RedisVersion: "REDIS_7_0"}).
		InstanceId(id).Context(h.Context()).Do()
	if err != nil {
		t.Fatalf("v1 instances.create: %v", err)
	}
	wait(op.Name)
	instanceInfo := func(want string) *redis.Client {
		t.Helper()
		inst, err := v1.Projects.Locations.Instances.Get(name).Context(h.Context()).Do()
		if err != nil {
			t.Fatalf("v1 instances.get: %v", err)
		}
		rc := redis.NewClient(&redis.Options{Addr: net.JoinHostPort(inst.Host, strconv.Itoa(int(inst.Port)))})
		t.Cleanup(func() { _ = rc.Close() })
		info, err := rc.Info(h.Context(), "server").Result()
		if err != nil || serverVersion(info, "redis_version") != want {
			t.Fatalf("INFO server's redis_version = %q, %v; want %s", serverVersion(info, "redis_version"), err, want)
		}
		return rc
	}
	instanceRelease := func(want string, available []string) {
		t.Helper()
		got, err := v1.Projects.Locations.Instances.Get(name).Context(h.Context()).Do()
		if err != nil || got.MaintenanceVersion != want || strings.Join(got.AvailableMaintenanceVersions, ",") != strings.Join(available, ",") || got.State != "READY" {
			t.Fatalf("v1 instances.get = %+v, %v; want maintenanceVersion %s, available %v, READY", got, err, want, available)
		}
		if b, err := beta.Projects.Locations.Instances.Get(name).Context(h.Context()).Do(); err != nil || b.MaintenanceVersion != want {
			t.Errorf("v1beta1 instances.get = %+v, %v; want maintenanceVersion %s", b, err, want)
		}
	}
	instanceRelease(currentRedisRelease, nil)
	wait(setRedisRelease(t, h, name, previousRedisRelease))
	instanceRelease(previousRedisRelease, []string{currentRedisRelease})
	if err := instanceInfo("7.0.14").Set(h.Context(), "before-move", "kept", 0).Err(); err != nil {
		t.Fatalf("SET: %v", err)
	}
	pop, err := v1.Projects.Locations.Instances.Patch(name, &redisrest.Instance{MaintenanceVersion: currentRedisRelease}).
		UpdateMask("maintenanceVersion").Context(h.Context()).Do()
	if err != nil {
		t.Fatalf("v1 instances.patch maintenanceVersion=%s: %v", currentRedisRelease, err)
	}
	wait(pop.Name)
	instanceRelease(currentRedisRelease, nil)
	if got, err := instanceInfo("7.0.15").Get(h.Context(), "before-move").Result(); err != nil || got != "kept" {
		t.Errorf("after the move GET before-move = %q, %v", got, err)
	}
	// Again with gcloud.
	wait(setRedisRelease(t, h, name, previousRedisRelease))
	if err := instanceInfo("7.0.14").Set(h.Context(), "before-gcloud", "kept", 0).Err(); err != nil {
		t.Fatalf("SET: %v", err)
	}
	if got := strings.TrimSpace(g.must("redis", "instances", "describe", id, p, region, "--format=value(availableMaintenanceVersions)")); got != currentRedisRelease {
		t.Errorf("gcloud describe's availableMaintenanceVersions = %q", got)
	}
	g.must("redis", "instances", "update", id, p, region, "--maintenance-version="+currentRedisRelease, "--quiet")
	instanceRelease(currentRedisRelease, nil)
	if got, err := instanceInfo("7.0.15").Get(h.Context(), "before-gcloud").Result(); err != nil || got != "kept" {
		t.Errorf("after gcloud's move GET before-gcloud = %q, %v", got, err)
	}

	// A cluster of one shard.
	cid := fmt.Sprintf("src-%d", time.Now().UnixNano()%1e8)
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
	wait(cop.Name)
	clusterInfo := func(want string) *redis.ClusterClient {
		t.Helper()
		cl, err := v1.Projects.Locations.Clusters.Get(cname).Context(h.Context()).Do()
		if err != nil || len(cl.DiscoveryEndpoints) == 0 {
			t.Fatalf("v1 clusters.get = %+v, %v", cl, err)
		}
		rc := redis.NewClusterClient(&redis.ClusterOptions{Addrs: []string{net.JoinHostPort(cl.DiscoveryEndpoints[0].Address, strconv.Itoa(int(cl.DiscoveryEndpoints[0].Port)))}})
		t.Cleanup(func() { _ = rc.Close() })
		// Every node runs want.
		err = rc.ForEachShard(h.Context(), func(ctx2 context.Context, c *redis.Client) error {
			info, err := c.Info(ctx2, "server").Result()
			if err != nil {
				return err
			}
			if v := serverVersion(info, "valkey_version"); v != want {
				return fmt.Errorf("node %s runs valkey %q", c.Options().Addr, v)
			}
			return nil
		})
		if err != nil {
			t.Fatalf("want every node on Valkey %s: %v", want, err)
		}
		return rc
	}
	clusterRelease := func(want string, available []string) {
		t.Helper()
		cl, err := v1.Projects.Locations.Clusters.Get(cname).Context(h.Context()).Do()
		if err != nil || cl.EffectiveMaintenanceVersion != want || strings.Join(cl.AvailableMaintenanceVersions, ",") != strings.Join(available, ",") || cl.State != "ACTIVE" {
			t.Fatalf("v1 clusters.get = %+v, %v; want effectiveMaintenanceVersion %s, available %v, ACTIVE", cl, err, want, available)
		}
	}
	clusterRelease(currentRedisRelease, nil)
	wait(setRedisRelease(t, h, cname, previousRedisRelease))
	clusterRelease(previousRedisRelease, []string{currentRedisRelease})
	if err := clusterInfo("8.1.9").Set(h.Context(), "before-gcloud", "kept", 0).Err(); err != nil {
		t.Fatalf("SET: %v", err)
	}
	g.must("redis", "clusters", "update", cid, p, region, "--maintenance-version="+currentRedisRelease, "--quiet")
	// gcloud waits for the operation, which is done once the nodes run the
	// new release (#2458).
	clusterRelease(currentRedisRelease, nil)
	if got, err := clusterInfo("8.1.10").Get(h.Context(), "before-gcloud").Result(); err != nil || got != "kept" {
		t.Errorf("after gcloud's move GET before-gcloud = %q, %v", got, err)
	}
	// Again over v1.
	wait(setRedisRelease(t, h, cname, previousRedisRelease))
	if err := clusterInfo("8.1.9").Set(h.Context(), "before-rest", "kept", 0).Err(); err != nil {
		t.Fatalf("SET: %v", err)
	}
	cpop, err := v1.Projects.Locations.Clusters.Patch(cname, &redisrest.Cluster{MaintenanceVersion: currentRedisRelease}).
		UpdateMask("maintenanceVersion").Context(h.Context()).Do()
	if err != nil {
		t.Fatalf("v1 clusters.patch maintenanceVersion=%s: %v", currentRedisRelease, err)
	}
	if cl, err := v1.Projects.Locations.Clusters.Get(cname).Context(h.Context()).Do(); err != nil || cl.State != "UPDATING" {
		t.Errorf("v1 clusters.get during the move = %+v, %v; want UPDATING", cl, err)
	}
	wait(cpop.Name)
	clusterRelease(currentRedisRelease, nil)
	rc := clusterInfo("8.1.10")
	for _, k := range []string{"before-gcloud", "before-rest"} {
		if got, err := rc.Get(h.Context(), k).Result(); err != nil || got != "kept" {
			t.Errorf("after the v1 move GET %s = %q, %v", k, got, err)
		}
	}

	// The nested fields (#2446).
	cl, err := v1.Projects.Locations.Clusters.Get(cname).Context(h.Context()).Do()
	if err != nil || len(cl.PscConnections) == 0 {
		t.Fatalf("v1 clusters.get = %+v, %v; want pscConnections", cl, err)
	}
	for _, c := range cl.PscConnections {
		if c.Port != cl.DiscoveryEndpoints[0].Port {
			t.Errorf("pscConnections port = %d, want the discovery endpoint's %d", c.Port, cl.DiscoveryEndpoints[0].Port)
		}
	}
	bop, err := v1.Projects.Locations.Clusters.Backup(cname, &redisrest.BackupClusterRequest{BackupId: "first"}).Context(h.Context()).Do()
	if err != nil {
		t.Fatalf("v1 clusters.backup: %v", err)
	}
	wait(bop.Name)
	if cl, err = v1.Projects.Locations.Clusters.Get(cname).Context(h.Context()).Do(); err != nil || cl.BackupCollection == "" {
		t.Fatalf("v1 clusters.get = %+v, %v; want a backupCollection", cl, err)
	}
	col, err := v1.Projects.Locations.BackupCollections.Get(cl.BackupCollection).Context(h.Context()).Do()
	if err != nil || col.TotalBackupCount != 1 || col.TotalBackupSizeBytes <= 0 || col.CreateTime == "" || col.LastBackupTime == "" {
		t.Errorf("v1 backupCollections.get = %+v, %v; want 1 backup, its size and times", col, err)
	}
	pid := fmt.Sprintf("sracl-%d", time.Now().UnixNano()%1e8)
	pname := parent + "/aclPolicies/" + pid
	t.Cleanup(func() {
		if op, err := v1.Projects.Locations.AclPolicies.Delete(pname).Context(h.Context()).Do(); err == nil {
			wait(op.Name)
		}
	})
	// aclPolicies.create answers the policy itself, not an operation.
	created, err := v1.Projects.Locations.AclPolicies.Create(parent, &redisrest.AclPolicy{Rules: []*redisrest.AclRule{{Username: "reader", Rule: "on >readerpass ~app:* +@read"}}}).
		AclPolicyId(pid).Context(h.Context()).Do()
	if err != nil {
		t.Fatalf("v1 aclPolicies.create: %v", err)
	}
	if created.Name != pname || created.Version != 1 {
		t.Errorf("v1 aclPolicies.create = %+v; want %s at version 1", created, pname)
	}
	if got, err := v1.Projects.Locations.AclPolicies.Get(pname).Context(h.Context()).Do(); err != nil || got.Version != 1 {
		t.Errorf("v1 aclPolicies.get = %+v, %v; want version 1", got, err)
	}
	uop, err := v1.Projects.Locations.AclPolicies.Patch(pname, &redisrest.AclPolicy{Rules: []*redisrest.AclRule{{Username: "reader", Rule: "on >readerpass ~app:* +@read +ping"}}}).
		UpdateMask("rules").Context(h.Context()).Do()
	if err != nil {
		t.Fatalf("v1 aclPolicies.patch: %v", err)
	}
	wait(uop.Name)
	if got, err := v1.Projects.Locations.AclPolicies.Get(pname).Context(h.Context()).Do(); err != nil || got.Version != 2 {
		t.Errorf("v1 aclPolicies.get after an update = %+v, %v; want version 2", got, err)
	}
}
