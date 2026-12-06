package gke

import (
	"context"
	"strings"
	"sync"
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
	// ClusterUp runs on the create operation's goroutine, possibly before
	// CreateCluster has returned, so it finds the operation by its type and
	// target rather than by a name set after the call, and mu guards what it
	// records.
	var (
		mu            sync.Mutex
		calls         []NodeNetwork
		opStatus      containerpb.Operation_Status
		opFound       bool
		clusterStatus containerpb.Cluster_Status
	)
	s.opts.ClusterUp = func(_ context.Context, nn NodeNetwork) {
		ops, err := s.ListOperations(ctx, &containerpb.ListOperationsRequest{Parent: parent})
		if err != nil {
			t.Error(err)
			return
		}
		c, err := s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: name})
		if err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, nn)
		for _, o := range ops.GetOperations() {
			if o.GetOperationType() == containerpb.Operation_CREATE_CLUSTER && strings.HasSuffix(o.GetTargetLink(), "/clusters/c1") {
				opStatus, opFound = o.GetStatus(), true
			}
		}
		clusterStatus = c.GetStatus()
	}
	op, err := s.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: parent, Cluster: &containerpb.Cluster{Name: "c1", InitialNodeCount: 1,
		IpAllocationPolicy: &containerpb.IPAllocationPolicy{UseIpAliases: true}}})
	if err != nil {
		t.Fatal(err)
	}
	if done := wait(t, s, "p", "us-central1-a", op); done.Error != nil {
		t.Fatal(done.Error)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(calls) != 1 {
		t.Fatalf("ClusterUp called %d times, want once", len(calls))
	}
	if !opFound {
		t.Fatal("at ClusterUp the cluster's CREATE_CLUSTER operation was not listed")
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
