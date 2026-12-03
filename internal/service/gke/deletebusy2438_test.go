package gke

import (
	"context"
	"testing"

	"cloud.google.com/go/container/apiv1/containerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The operation #2438's DeleteCluster met after the GKE load balancer
// tests: their clusters run the older served version (1.35), so within a
// minute the automatic upgrade (AutoUpgrade, every minute, no maintenance
// policy) starts the control plane's UPGRADE_MASTER to the channel's
// target. GKE runs one cluster-level operation at a time, its automatic
// ones included, and refuses a delete meanwhile with "Cluster is running
// incompatible operation OPERATION_NAME"
// (kubernetes-engine/docs/troubleshooting/concurrent-operations, read
// 2026-12-03, which names creating or deleting the cluster and control
// plane upgrades as cluster operations); once it is done the delete is
// accepted.
func TestDeleteClusterDuringAutoUpgrade2438(t *testing.T) {
	s, f := newUpServer(t, nil)
	ctx := context.Background()
	name := makeOld(t, s, "c2438", 1, nil, nil)
	reached, release := make(chan struct{}), make(chan struct{})
	f.setHook(func(verb, _ string) {
		if verb == "master" {
			close(reached)
			<-release
		}
	})
	ops := s.AutoUpgrade()
	if len(ops) != 1 || ops[0].OperationType != containerpb.Operation_UPGRADE_MASTER {
		t.Fatalf("auto-upgrade = %v", ops)
	}
	<-reached
	_, err := s.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: name})
	if st, _ := status.FromError(err); st.Code() != codes.FailedPrecondition ||
		st.Message() != "Cluster is running incompatible operation "+ops[0].Name+"." {
		t.Errorf("DeleteCluster during the auto-upgrade: %v", err)
	}
	close(release)
	f.setHook(nil)
	if got := wait(t, s, "p", "us-central1-a", ops[0]); got.Error != nil {
		t.Fatal(got.Error)
	}
	op, err := s.DeleteCluster(ctx, &containerpb.DeleteClusterRequest{Name: name})
	if err != nil {
		t.Fatalf("DeleteCluster after the auto-upgrade: %v", err)
	}
	if got := wait(t, s, "p", "us-central1-a", op); got.Error != nil {
		t.Fatal(got.Error)
	}
	if _, err := s.GetCluster(ctx, &containerpb.GetClusterRequest{Name: name}); status.Code(err) != codes.NotFound {
		t.Errorf("GetCluster after the delete: %v", err)
	}
}
