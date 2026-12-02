package dataproc

import (
	"context"
	"strings"
	"testing"

	dataprocpb "cloud.google.com/go/dataproc/v2/apiv1/dataprocpb"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// TestSecondaryWorkerGroups (#2351): the engine gets the primary and the
// secondary workers as groups of their own (NAME-w-N and NAME-sw-N, the
// API's instanceNames), and a resize of one group leaves the other's
// size as it was.
func TestSecondaryWorkerGroups(t *testing.T) {
	s, eng, _ := newClusterServer(t)
	ctx := context.Background()
	op, err := s.CreateCluster(ctx, &dataprocpb.CreateClusterRequest{ProjectId: "p", Region: "us-central1", Cluster: &dataprocpb.Cluster{
		ClusterName: "c2", Config: &dataprocpb.ClusterConfig{SoftwareConfig: &dataprocpb.SoftwareConfig{ImageVersion: "2.2"},
			WorkerConfig:          &dataprocpb.InstanceGroupConfig{NumInstances: 2},
			SecondaryWorkerConfig: &dataprocpb.InstanceGroupConfig{NumInstances: 1}}}})
	if err != nil {
		t.Fatal(err)
	}
	waitOp(t, s, op.Name)
	n := eng.clusters[0]
	if n.spec.Workers != 2 || n.spec.SecondaryWorkers != 1 {
		t.Fatalf("spec: %d primary and %d secondary workers", n.spec.Workers, n.spec.SecondaryWorkers)
	}
	resize := func(path string, cfg *dataprocpb.ClusterConfig) *dataprocpb.Cluster {
		t.Helper()
		op, err := s.UpdateCluster(ctx, &dataprocpb.UpdateClusterRequest{ProjectId: "p", Region: "us-central1", ClusterName: "c2",
			Cluster: &dataprocpb.Cluster{Config: cfg}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{path}}})
		if err != nil {
			t.Fatal(err)
		}
		waitOp(t, s, op.Name)
		c, err := s.GetCluster(ctx, &dataprocpb.GetClusterRequest{ProjectId: "p", Region: "us-central1", ClusterName: "c2"})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	check := func(c *dataprocpb.Cluster, primary, secondary int, w, sw string) {
		t.Helper()
		n.mu.Lock()
		p, sec := n.primary, n.secondary
		n.mu.Unlock()
		if p != primary || sec != secondary {
			t.Errorf("the engine's groups: %d primary, %d secondary; want %d and %d", p, sec, primary, secondary)
		}
		if got := strings.Join(c.GetConfig().GetWorkerConfig().GetInstanceNames(), ","); got != w {
			t.Errorf("workerConfig.instanceNames %s; want %s", got, w)
		}
		if got := strings.Join(c.GetConfig().GetSecondaryWorkerConfig().GetInstanceNames(), ","); got != sw {
			t.Errorf("secondaryWorkerConfig.instanceNames %s; want %s", got, sw)
		}
	}
	c := resize("config.secondary_worker_config.num_instances", &dataprocpb.ClusterConfig{SecondaryWorkerConfig: &dataprocpb.InstanceGroupConfig{NumInstances: 2}})
	check(c, 2, 2, "c2-w-0,c2-w-1", "c2-sw-0,c2-sw-1")
	c = resize("config.worker_config.num_instances", &dataprocpb.ClusterConfig{WorkerConfig: &dataprocpb.InstanceGroupConfig{NumInstances: 3}})
	check(c, 3, 2, "c2-w-0,c2-w-1,c2-w-2", "c2-sw-0,c2-sw-1")
	c = resize("config.secondary_worker_config.num_instances", &dataprocpb.ClusterConfig{SecondaryWorkerConfig: &dataprocpb.InstanceGroupConfig{NumInstances: 0}})
	check(c, 3, 0, "c2-w-0,c2-w-1,c2-w-2", "")
}
