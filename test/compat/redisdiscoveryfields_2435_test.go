//go:build compat

package compat

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	redispb "cloud.google.com/go/redis/apiv1/redispb"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	redisrest "google.golang.org/api/redis/v1"
	redisbetarest "google.golang.org/api/redis/v1beta1"
)

// maintenanceVersionShape is Google's date-based maintenance version,
// such as "20210712_00_00".
func maintenanceVersionShape(v string) bool {
	return len(v) == len("20210712_00_00") && v[8] == '_' && v[11] == '_'
}

func isBadRequest(err error) bool {
	var ge *googleapi.Error
	return errors.As(err, &ge) && ge.Code == http.StatusBadRequest
}

// TestRedisDiscoveryFields2435 (#2435): Google's REST clients of
// redis.googleapis.com v1 and v1beta1 (google.golang.org/api/redis/v1,
// v1beta1) send and read the fields their discovery documents list and
// no published proto has. An instance is created over v1beta1 with tags
// (a Resource Manager tag key and value made first: Google binds
// Instance.tags at create and refuses a key or value that does not exist)
// and reads back its maintenanceVersion (v1's, which v1beta1's proto
// lacks) over both versions; a self-service update to the running
// version is refused and one to current_default succeeds. A cluster
// reads back effectiveMaintenanceVersion and allowFewerZonesDeployment,
// refuses a self-service update that is not newer, and runs a simulated
// maintenance event.
func TestRedisDiscoveryFields2435(t *testing.T) {
	h := New(t)
	v1grpc, project := memorystoreAdminClient(t, h) // skips without the admin API
	clusters, _ := redisClusterAdminClient(t, h)
	endpoint := h.Endpoint(EnvMemorystoreAdmin)
	if endpoint == "" {
		t.Skip("no Memorystore admin endpoint")
	}
	shardEndpoint(h, envMemorystoreResourceManager, EnvResourceManager)
	env, _ := regionalTagValues(t, h, newTagClients(t, h))
	envKey := strings.TrimSuffix(env.GetNamespacedName(), "/v")
	v1, err := redisrest.NewService(h.Context(), option.WithEndpoint("http://"+endpoint+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	beta, err := redisbetarest.NewService(h.Context(), option.WithEndpoint("http://"+endpoint+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatal(err)
	}
	parent := "projects/" + project + "/locations/us-central1"
	wait := func(name string, done bool, opErr *redisrest.Status) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Minute); !done; time.Sleep(time.Second) {
			if time.Now().After(deadline) {
				t.Fatalf("operation %s is not done", name)
			}
			op, err := v1.Projects.Locations.Operations.Get(name).Context(h.Context()).Do()
			if err != nil {
				t.Fatalf("operations.get: %v", err)
			}
			done, opErr = op.Done, op.Error
		}
		if opErr != nil {
			t.Fatalf("operation %s failed: %s", name, opErr.Message)
		}
	}

	// An instance, over v1beta1.
	id := fmt.Sprintf("df-%d", time.Now().UnixNano()%1e8)
	name := parent + "/instances/" + id
	t.Cleanup(func() {
		if op, err := v1grpc.DeleteInstance(h.Context(), &redispb.DeleteInstanceRequest{Name: name}); err == nil {
			_ = waitLRODone(h.Context(), op)
		}
	})
	op, err := beta.Projects.Locations.Instances.Create(parent, &redisbetarest.Instance{Tier: "BASIC", MemorySizeGb: 1,
		Tags: map[string]string{envKey: "v"}}).InstanceId(id).Context(h.Context()).Do()
	if err != nil {
		t.Fatalf("v1beta1 instances.create with tags: %v", err)
	}
	wait(op.Name, op.Done, nil)
	got, err := beta.Projects.Locations.Instances.Get(name).Context(h.Context()).Do()
	if err != nil || !maintenanceVersionShape(got.MaintenanceVersion) || len(got.AvailableMaintenanceVersions) != 0 || got.SatisfiesPzi {
		t.Fatalf("v1beta1 instances.get = %+v, %v; want a maintenanceVersion and none newer", got, err)
	}
	if g1, err := v1.Projects.Locations.Instances.Get(name).Context(h.Context()).Do(); err != nil || g1.MaintenanceVersion != got.MaintenanceVersion {
		t.Errorf("v1 instances.get = %+v, %v; want maintenanceVersion %s", g1, err, got.MaintenanceVersion)
	}
	if _, err := beta.Projects.Locations.Instances.Patch(name, &redisbetarest.Instance{MaintenanceVersion: got.MaintenanceVersion}).
		UpdateMask("maintenance_version").Context(h.Context()).Do(); !isBadRequest(err) {
		t.Errorf("a self-service update to the running version = %v; want 400", err)
	}
	if _, err := beta.Projects.Locations.Instances.Patch(name, &redisbetarest.Instance{Tags: map[string]string{envKey: "v"}}).
		UpdateMask("labels").Context(h.Context()).Do(); !isBadRequest(err) {
		t.Errorf("an update of the immutable tags = %v; want 400", err)
	}
	pop, err := v1.Projects.Locations.Instances.Patch(name, &redisrest.Instance{MaintenanceVersion: "current_default"}).
		UpdateMask("maintenanceVersion").Context(h.Context()).Do()
	if err != nil {
		t.Fatalf("v1 instances.patch maintenanceVersion=current_default: %v", err)
	}
	wait(pop.Name, pop.Done, pop.Error)

	// A cluster, over v1.
	cid := fmt.Sprintf("dfc-%d", time.Now().UnixNano()%1e8)
	cname := parent + "/clusters/" + cid
	t.Cleanup(func() {
		if op, err := clusters.DeleteCluster(h.Context(), &clusterpb.DeleteClusterRequest{Name: cname}); err == nil {
			_ = waitLRODone(h.Context(), op)
		}
	})
	cop, err := v1.Projects.Locations.Clusters.Create(parent, &redisrest.Cluster{
		ShardCount: 1, NodeType: "REDIS_SHARED_CORE_NANO", AllowFewerZonesDeployment: true,
		PscConfigs: []*redisrest.PscConfig{{Network: "projects/" + project + "/global/networks/default"}},
	}).ClusterId(cid).Context(h.Context()).Do()
	if err != nil {
		t.Fatalf("v1 clusters.create with allowFewerZonesDeployment: %v", err)
	}
	wait(cop.Name, cop.Done, cop.Error)
	cl, err := v1.Projects.Locations.Clusters.Get(cname).Context(h.Context()).Do()
	if err != nil || !maintenanceVersionShape(cl.EffectiveMaintenanceVersion) || len(cl.AvailableMaintenanceVersions) != 0 || !cl.AllowFewerZonesDeployment {
		t.Fatalf("v1 clusters.get = %+v, %v", cl, err)
	}
	if cb, err := beta.Projects.Locations.Clusters.Get(cname).Context(h.Context()).Do(); err != nil || cb.EffectiveMaintenanceVersion != cl.EffectiveMaintenanceVersion {
		t.Errorf("v1beta1 clusters.get = %+v, %v", cb, err)
	}
	if _, err := v1.Projects.Locations.Clusters.Patch(cname, &redisrest.Cluster{MaintenanceVersion: cl.EffectiveMaintenanceVersion}).
		UpdateMask("maintenanceVersion").Context(h.Context()).Do(); !isBadRequest(err) {
		t.Errorf("a cluster self-service update to the running version = %v; want 400", err)
	}
	sop, err := v1.Projects.Locations.Clusters.Patch(cname, &redisrest.Cluster{SimulateMaintenanceEvent: true}).
		UpdateMask("simulateMaintenanceEvent").Context(h.Context()).Do()
	if err != nil {
		t.Fatalf("v1 clusters.patch simulateMaintenanceEvent: %v", err)
	}
	wait(sop.Name, sop.Done, sop.Error)
	// The event runs at once and leaves the cluster ACTIVE, with no event
	// left scheduled.
	for deadline := time.Now().Add(4 * time.Minute); ; time.Sleep(2 * time.Second) {
		c, err := clusters.GetCluster(h.Context(), &clusterpb.GetClusterRequest{Name: cname})
		if err == nil && c.GetState() == clusterpb.Cluster_ACTIVE && c.GetMaintenanceSchedule() == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the simulated maintenance event the cluster is %v, %v", c, err)
		}
	}
}

// TestGcloudRedisMaintenanceVersion2435 (#2435): gcloud's self-service
// maintenance commands, as Google's self-service-maintenance pages give
// them: `gcloud redis instances describe` shows maintenanceVersion,
// `update --maintenance-version=current_default` succeeds and one to the
// running version is refused; `gcloud redis clusters describe` shows
// effectiveMaintenanceVersion.
func TestGcloudRedisMaintenanceVersion2435(t *testing.T) {
	h := New(t)
	c, _ := memorystoreAdminClient(t, h) // skips without the admin API
	clusters, _ := redisClusterAdminClient(t, h)
	g := newGcloudSession(t, h)
	id := fmt.Sprintf("gmv-%d", time.Now().UnixNano()%1e8)
	p, region := "--project="+g.project, "--region=us-central1"
	name := "projects/" + g.project + "/locations/us-central1/instances/" + id
	t.Cleanup(func() {
		if op, err := c.DeleteInstance(h.Context(), &redispb.DeleteInstanceRequest{Name: name}); err == nil {
			_ = waitLRODone(h.Context(), op)
		}
	})
	g.must("redis", "instances", "create", id, p, region, "--size=1", "--tier=basic")
	mv := strings.TrimSpace(g.must("redis", "instances", "describe", id, p, region, "--format=value(maintenanceVersion)"))
	if !maintenanceVersionShape(mv) {
		t.Fatalf("describe's maintenanceVersion = %q", mv)
	}
	if out, err := g.run(nil, "redis", "instances", "update", id, p, region, "--maintenance-version="+mv, "--quiet"); err == nil {
		t.Errorf("update --maintenance-version=%s (the running version) succeeded: %s", mv, out)
	}
	g.must("redis", "instances", "update", id, p, region, "--maintenance-version=current_default", "--quiet")
	if got := strings.TrimSpace(g.must("beta", "redis", "instances", "describe", id, p, region, "--format=value(maintenanceVersion)")); got != mv {
		t.Errorf("gcloud beta describe's maintenanceVersion = %q, want %q", got, mv)
	}

	cid := fmt.Sprintf("gmc-%d", time.Now().UnixNano()%1e8)
	cname := "projects/" + g.project + "/locations/us-central1/clusters/" + cid
	t.Cleanup(func() {
		if op, err := clusters.DeleteCluster(h.Context(), &clusterpb.DeleteClusterRequest{Name: cname}); err == nil {
			_ = waitLRODone(h.Context(), op)
		}
	})
	g.must("redis", "clusters", "create", cid, p, region, "--shard-count=1", "--replica-count=0", "--node-type=redis-shared-core-nano",
		"--network=projects/"+g.project+"/global/networks/default")
	emv := strings.TrimSpace(g.must("redis", "clusters", "describe", cid, p, region, "--format=value(effectiveMaintenanceVersion)"))
	if !maintenanceVersionShape(emv) {
		t.Errorf("clusters describe's effectiveMaintenanceVersion = %q", emv)
	}
}
