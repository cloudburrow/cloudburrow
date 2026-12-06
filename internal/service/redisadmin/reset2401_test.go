package redisadmin

import (
	"context"
	"sync"
	"testing"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// removingVK is vkNodes that records what is removed.
type removingVK struct {
	*vkNodes
	rmu     sync.Mutex
	removed map[string]bool
	bases   []string
}

func (r *removingVK) Remove(_ context.Context, server string) error {
	r.rmu.Lock()
	defer r.rmu.Unlock()
	r.removed[server] = true
	return nil
}

func (r *removingVK) RemoveRoles(_ context.Context, base string) error {
	r.rmu.Lock()
	defer r.rmu.Unlock()
	r.bases = append(r.bases, base)
	return nil
}

// TestResetProjectRemovesValkeyNodes (#2401): a project's reset removes
// its Memorystore for Valkey instances' nodes and their primary and
// reader Services, and forgets the instances; it reset Redis instances
// only before.
func TestResetProjectRemovesValkeyNodes(t *testing.T) {
	s, _ := newHA(t)
	inner := &vkNodes{t: t, nodes: map[string]*vkNode{}, byAddr: map[string]*vkNode{}}
	f := &removingVK{vkNodes: inner, removed: map[string]bool{}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.EnableValkey(ctx, f, func(addr, _, _ string) ClusterNode { return vkConn{inner, addr} }, nil)
	ms := NewMemorystoreServer(s)
	psc := []*memorystorepb.PscAutoConnection{{ProjectId: "test-project", Network: "projects/test-project/global/networks/default"}}
	name := haParent + "/instances/vk-reset"
	if _, err := ms.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: haParent, InstanceId: "vk-reset", Instance: &memorystorepb.Instance{
		Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(1), NodeType: memorystorepb.Instance_SHARED_CORE_NANO, PscAutoConnections: psc}}); err != nil {
		t.Fatal(err)
	}
	// The reset waits for the create in progress.
	if err := s.ResetProject(ctx, "test-project"); err != nil {
		t.Fatalf("ResetProject: %v", err)
	}
	if _, err := ms.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: name}); status.Code(err) != codes.NotFound {
		t.Errorf("GetInstance after the reset = %v, want NOT_FOUND", err)
	}
	inner.mu.Lock()
	var started []string
	for server := range inner.nodes {
		started = append(started, server)
	}
	inner.mu.Unlock()
	if len(started) != 2 {
		t.Fatalf("started nodes %v, want a primary and a replica", started)
	}
	f.rmu.Lock()
	defer f.rmu.Unlock()
	for _, server := range started {
		if !f.removed[server] {
			t.Errorf("node %s not removed by the reset (removed %v)", server, f.removed)
		}
	}
	found := false
	for _, b := range f.bases {
		found = found || b == ValkeyServerBase(name)
	}
	if !found {
		t.Errorf("the primary and reader Services of %s not removed (bases %v)", name, f.bases)
	}
}
