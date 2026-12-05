package redisadmin

import (
	"context"
	"testing"
	"time"

	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/lro"
)

// TestClusterMaintenanceInProcess2447: the console's View and apply and
// Simulate maintenance event call UpdateCluster in process through
// WithClusterMaintenance, taking the JSON API's path: with a newer
// release listed, ClusterMaintenanceVersions offers it and an update to it
// moves the cluster; the running version is refused; without the context
// the mask path stays refused, as over gRPC; and a simulated event is
// accepted.
func TestClusterMaintenanceInProcess2447(t *testing.T) {
	ctx := context.Background()
	api := NewServer(Instance{Project: "p"}, nil)
	api.clusters = &clusters{api: api, byName: map[string]*clusterRecord{}, busy: map[string]string{}, now: time.Now, bg: ctx}
	api.created = &instances{byID: map[string]*record{}, ops: lro.NewStore(nil)}
	const name = "projects/p/locations/us-central1/clusters/c"
	saved := maintenanceReleases[clusterLine]
	defer func() { maintenanceReleases[clusterLine] = saved }()
	maintenanceReleases[clusterLine] = []string{"20261101_00_00", "20261201_00_00"}
	api.clusters.byName[name] = &clusterRecord{Name: name, ShardCount: 1, NodeType: "REDIS_SHARED_CORE_NANO",
		Release: "20261101_00_00", state: clusterpb.Cluster_ACTIVE}
	cs := NewClusterServer(api)
	eff, av, ok := api.ClusterMaintenanceVersions(name)
	if !ok || eff != "20261101_00_00" || len(av) != 1 || av[0] != "20261201_00_00" {
		t.Fatalf("ClusterMaintenanceVersions = %q %v %v", eff, av, ok)
	}
	if _, _, ok := api.ClusterMaintenanceVersions(name + "x"); ok {
		t.Error("an unknown cluster has maintenance versions")
	}
	update := func(ctx context.Context, path string) error {
		_, err := cs.UpdateCluster(ctx, &clusterpb.UpdateClusterRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{path}},
			Cluster: &clusterpb.Cluster{Name: name}})
		return err
	}
	if err := update(ctx, "maintenance_version"); err == nil {
		t.Error("maintenance_version without the JSON API's context was accepted over gRPC")
	}
	if err := update(WithClusterMaintenance(ctx, "20261101_00_00", false), "maintenance_version"); err == nil {
		t.Error("an update to the running maintenance version was accepted")
	}
	if err := update(WithClusterMaintenance(ctx, "20261201_00_00", false), "maintenance_version"); err != nil {
		t.Fatalf("self-service maintenance to the newer version: %v", err)
	}
	// The update's operation is done once the nodes are replaced
	// (#2458), the cluster UPDATING until then.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		api.clusters.mu.Lock()
		_, busy := api.clusters.busy[name]
		st := api.clusters.byName[name].state
		api.clusters.mu.Unlock()
		if !busy && st == clusterpb.Cluster_ACTIVE {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the self-service update the cluster is %v, busy %v", st, busy)
		}
	}
	if eff, av, _ := api.ClusterMaintenanceVersions(name); eff != "20261201_00_00" || len(av) != 0 {
		t.Errorf("after the update: %q %v", eff, av)
	}
	if err := update(WithClusterMaintenance(ctx, "", true), "simulate_maintenance_event"); err != nil {
		t.Errorf("simulate maintenance event: %v", err)
	}
}
