package redisadmin

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// TestValkeyMaintenanceKeepsAPrimaryEndpoint (main221 memorystore 3/18):
// while a maintenance event replaces a CLUSTER_DISABLED instance's only
// node, the instance, ACTIVE throughout, reports its primary endpoint at
// every moment, and afterwards that endpoint reaches the new node. The
// handover once flipped the old node's role (shared with the instance's
// nodes) before the new node was one of them, so between the failover
// and the end of the replacement GetInstance returned an ACTIVE instance
// with no endpoints, and TestValkeyMaintenanceV1Beta2467 failed reading
// its primary.
func TestValkeyMaintenanceKeepsAPrimaryEndpoint(t *testing.T) {
	oldEvery := healthEvery
	healthEvery = time.Hour
	t.Cleanup(func() { healthEvery = oldEvery })
	s, _ := newHA(t)
	f := &vkNodes{t: t, nodes: map[string]*vkNode{}, byAddr: map[string]*vkNode{}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.EnableValkey(ctx, f, func(addr, _, _ string) ClusterNode { return vkConn{f, addr} }, nil)
	ms := NewMemorystoreServer(s)
	c := s.valkey
	name := haParent + "/instances/vk-mnt"
	if _, err := ms.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: haParent, InstanceId: "vk-mnt", Instance: &memorystorepb.Instance{
		Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(0), NodeType: memorystorepb.Instance_SHARED_CORE_NANO,
		EngineVersion:      "VALKEY_9_0",
		PscAutoConnections: []*memorystorepb.PscAutoConnection{{ProjectId: "test-project", Network: "projects/test-project/global/networks/default"}},
	}}); err != nil {
		t.Fatal(err)
	}
	get := func() *memorystorepb.Instance {
		t.Helper()
		inst, err := ms.GetInstance(ctx, &memorystorepb.GetInstanceRequest{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		return inst
	}
	var inst *memorystorepb.Instance
	for i := 0; i < 500; i++ {
		if inst = get(); inst.GetState() == memorystorepb.Instance_ACTIVE {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if inst.GetState() != memorystorepb.Instance_ACTIVE {
		t.Fatalf("instance %v", inst)
	}
	ph, pp := vkEndpoint(t, inst, memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY)
	base := ValkeyServerBase(name)
	if got := greet(t, ph, pp); got != base+"-0" {
		t.Fatalf("the primary endpoint reaches %s, want %s-0", got, base)
	}

	// Before each command the maintenance sends a node, read the instance
	// as GetInstance does, whenever the lock is free.
	var mu sync.Mutex
	var missing []string
	checks := 0
	f.mu.Lock()
	f.hook = func(server string, args []any) error {
		if !c.mu.TryLock() {
			return nil
		}
		r := c.byName[name]
		var out *memorystorepb.Instance
		if r != nil && r.state == clusterpb.Cluster_ACTIVE {
			out = c.renderValkey(r)
		}
		c.mu.Unlock()
		if out == nil {
			return nil
		}
		has := false
		for _, p := range out.GetPscAutoConnections() {
			has = has || p.GetConnectionType() == memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY
		}
		mu.Lock()
		checks++
		if !has {
			missing = append(missing, server+" "+fmt.Sprint(args[0]))
		}
		mu.Unlock()
		return nil
	}
	f.mu.Unlock()

	if _, err := ms.UpdateInstance(ctx, &memorystorepb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"simulate_maintenance_event"}},
		Instance: &memorystorepb.Instance{Name: name, SimulateMaintenanceEvent: proto.Bool(true)}}); err != nil {
		t.Fatal(err)
	}
	replaced := false
	for i := 0; i < 1000 && !replaced; i++ {
		c.mu.Lock()
		r := c.byName[name]
		_, busy := c.busy[name]
		replaced = !busy && len(r.Nodes) == 1 && r.Nodes[0].Server != base+"-0" && r.Nodes[0].Primary
		c.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	f.mu.Lock()
	f.hook = nil
	f.mu.Unlock()
	if !replaced {
		t.Fatal("the maintenance event did not replace the node")
	}
	mu.Lock()
	defer mu.Unlock()
	if checks == 0 {
		t.Fatal("the instance was never read while its node was replaced")
	}
	if len(missing) > 0 {
		t.Errorf("ACTIVE with no primary endpoint before %d of %d commands of the maintenance: %v", len(missing), checks, missing)
	}
	after := get()
	if h, p := vkEndpoint(t, after, memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY); h != ph || p != pp {
		t.Errorf("the primary endpoint moved: %s:%d, was %s:%d", h, p, ph, pp)
	}
	if got := greet(t, ph, pp); got != base+"-1" {
		t.Errorf("after the maintenance the primary endpoint reaches %s, want %s-1", got, base)
	}
}
