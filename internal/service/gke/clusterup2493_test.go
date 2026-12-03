package gke

import (
	"context"
	"testing"

	"cloud.google.com/go/container/apiv1/containerpb"
)

// A new cluster's ClusterUp is called once its API is up and before its
// create operation is DONE (#2493), with the cluster as NodeNetworks
// gives it once it runs: the load balancer controller's Service watch
// starts there, as ingress-gce's informer runs from the control plane's
// start.
func TestClusterUpBeforeCreateIsDone2493(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestServer(t, "")
	parent := "projects/p/locations/us-central1-a"
	name := parent + "/clusters/c1"
	var calls []NodeNetwork
	var opStatus containerpb.Operation_Status
	var clusterStatus containerpb.Cluster_Status
	opName := ""
	s.opts.ClusterUp = func(_ context.Context, nn NodeNetwork) {
		calls = append(calls, nn)
		ops, err := s.ListOperations(ctx, &containerpb.ListOperationsRequest{Parent: parent})
		if err != nil {
			t.Error(err)
			return
		}
		for _, o := range ops.GetOperations() {
			if o.GetName() == opName {
				opStatus = o.GetStatus()
			}
		}
		c, err := s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: name})
		if err != nil {
			t.Error(err)
			return
		}
		clusterStatus = c.GetStatus()
	}
	op, err := s.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{Name: "c1", InitialNodeCount: 1,
		IpAllocationPolicy: &containerpb.IPAllocationPolicy{UseIpAliases: true}}})
	if err != nil {
		t.Fatal(err)
	}
	opName = op.GetName()
	if done := wait(t, s, "p", "us-central1-a", op); done.Error != nil {
		t.Fatal(done.Error)
	}
	if len(calls) != 1 {
		t.Fatalf("ClusterUp called %d times, want once", len(calls))
	}
	if opStatus == containerpb.Operation_DONE || clusterStatus == containerpb.Cluster_RUNNING {
		t.Errorf("at ClusterUp the operation was %v and the cluster %v, want neither DONE nor RUNNING", opStatus, clusterStatus)
	}
	var want NodeNetwork
	for _, nn := range s.NodeNetworks() {
		if nn.Cluster == name {
			want = nn
		}
	}
	got := calls[0]
	if got.Cluster != name || got.Kind != want.Kind || got.Kind == "" || got.ClusterID != want.ClusterID || got.PodRange != want.PodRange ||
		got.MasterVersion != want.MasterVersion || got.L4Subsetting != want.L4Subsetting {
		t.Errorf("ClusterUp's %+v, want NodeNetworks' %+v", got, want)
	}
}
