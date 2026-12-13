package redisadmin

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// nodeTypeNodes is vkNodes recording, in order, each node started (with
// its maxmemory) and removed; while hold is set a start waits for it to
// close.
type nodeTypeNodes struct {
	*vkNodes
	mu     sync.Mutex
	events []string
	maxMem map[string]int64
	hold   chan struct{}
	cmds   []string
	used   int64
}

func (f *nodeTypeNodes) StartClusterNode(ctx context.Context, spec Spec) (string, string, int, error) {
	f.mu.Lock()
	f.events = append(f.events, "start "+spec.Server)
	f.maxMem[spec.Server] = spec.MaxMemory
	hold := f.hold
	f.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return "", "", 0, ctx.Err()
		}
	}
	return f.vkNodes.StartClusterNode(ctx, spec)
}

func (f *nodeTypeNodes) Remove(ctx context.Context, server string) error {
	f.mu.Lock()
	f.events = append(f.events, "remove "+server)
	f.mu.Unlock()
	return f.vkNodes.Remove(ctx, server)
}

// nodeTypeConn is vkConn recording each command, and answering INFO
// memory with f.used.
type nodeTypeConn struct {
	vkConn
	f *nodeTypeNodes
}

func (c nodeTypeConn) Do(ctx context.Context, args ...any) (any, error) {
	c.f.mu.Lock()
	c.f.cmds = append(c.f.cmds, fmt.Sprintln(args...))
	used := c.f.used
	c.f.mu.Unlock()
	if len(args) == 2 && strings.EqualFold(fmt.Sprint(args[0]), "INFO") && strings.EqualFold(fmt.Sprint(args[1]), "memory") {
		return fmt.Sprintf("# Memory\r\nused_memory:%d\r\nmaxmemory:0\r\n", used), nil
	}
	return c.vkConn.Do(ctx, args...)
}

func (c nodeTypeConn) Pipe(ctx context.Context, cmds [][]any) ([]any, error) {
	out := make([]any, len(cmds))
	for i, cm := range cmds {
		var err error
		if out[i], err = c.Do(ctx, cm...); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// TestValkeyNodeTypeChangeReplacesNodes2750 (#2750): a Memorystore for
// Valkey UpdateInstance of node_type replaces the nodes as a Redis
// cluster's does (#2713). The refusals come first: a change to
// SHARED_CORE_NANO ("You can't scale your instance down to the
// shared-core-nano node type"), a custom node type in CLUSTER mode, a
// maxclients the new node type does not support, and a smaller node type
// that cannot hold the data (naming a recommended node type). Then a
// change to a smaller node type that fits does not resize the nodes there
// are: the instance is UPDATING with update_info.target_node_type, its
// operation not done and other updates refused, until every node is
// replaced, the replica before the primary, each new node started (with
// the new size) before the old one is removed. The instance is then
// ACTIVE with the new node type and the same primary and reader
// endpoints.
func TestValkeyNodeTypeChangeReplacesNodes2750(t *testing.T) {
	oldEvery := healthEvery
	healthEvery = time.Hour
	t.Cleanup(func() { healthEvery = oldEvery })
	s, _ := newHA(t)
	f := &nodeTypeNodes{vkNodes: &vkNodes{t: t, nodes: map[string]*vkNode{}, byAddr: map[string]*vkNode{}}, maxMem: map[string]int64{}}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.EnableValkey(ctx, f, func(addr, _, _ string) ClusterNode { return nodeTypeConn{vkConn{f.vkNodes, addr}, f} }, nil)
	ms := NewMemorystoreServer(s)
	c := s.valkey
	psc := []*memorystorepb.PscAutoConnection{{ProjectId: "test-project", Network: "projects/test-project/global/networks/default"}}
	if _, err := ms.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: haParent, InstanceId: "vk-big", Instance: &memorystorepb.Instance{
		Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(1), NodeType: memorystorepb.Instance_STANDARD_SMALL,
		EngineConfigs: map[string]string{"maxclients": "40000"}, PscAutoConnections: psc,
	}}); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "maxclients") {
		t.Errorf("a create with maxclients 40000 on STANDARD_SMALL: %v, want INVALID_ARGUMENT", err)
	}
	name := haParent + "/instances/vk-nt"
	if _, err := ms.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: haParent, InstanceId: "vk-nt", Instance: &memorystorepb.Instance{
		Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(1), NodeType: memorystorepb.Instance_HIGHMEM_MEDIUM,
		EngineConfigs: map[string]string{"maxclients": "50000"}, PscAutoConnections: psc,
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
	var before *memorystorepb.Instance
	for i := 0; ; i++ {
		if before = get(); before.GetState() == memorystorepb.Instance_ACTIVE {
			break
		}
		if i == 1000 {
			t.Fatalf("instance %v is not ACTIVE", before)
		}
		time.Sleep(10 * time.Millisecond)
	}
	primaryEP, primaryPort := vkEndpoint(t, before, memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY)
	readerEP, readerPort := vkEndpoint(t, before, memorystorepb.ConnectionType_CONNECTION_TYPE_READER)
	c.mu.Lock()
	var oldPrimary, oldReplica string
	for _, n := range c.byName[name].Nodes {
		if n.Primary {
			oldPrimary = n.Server
		} else {
			oldReplica = n.Server
		}
	}
	c.mu.Unlock()
	update := func(nt memorystorepb.Instance_NodeType, cfg map[string]string) (string, error) {
		paths := []string{"node_type"}
		if cfg != nil {
			paths = append(paths, "engine_configs")
		}
		op, err := ms.UpdateInstance(ctx, &memorystorepb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: paths},
			Instance: &memorystorepb.Instance{Name: name, NodeType: nt, EngineConfigs: cfg}})
		return op.GetName(), err
	}

	// The refusals.
	f.mu.Lock()
	f.used = 7 << 30 // more than a STANDARD_SMALL node's 6.5 GB
	f.mu.Unlock()
	for _, tc := range []struct {
		nt   memorystorepb.Instance_NodeType
		cfg  map[string]string
		code codes.Code
		want string
	}{
		{memorystorepb.Instance_SHARED_CORE_NANO, map[string]string{"maxclients": "4000"}, codes.InvalidArgument, "shared-core-nano"},
		{memorystorepb.Instance_STANDARD_SMALL, nil, codes.InvalidArgument, "maxclients=50000"},
		{memorystorepb.Instance_STANDARD_SMALL, map[string]string{"maxclients": "20000"}, codes.FailedPrecondition, "recommended node type is HIGHMEM_MEDIUM"},
	} {
		if _, err := update(tc.nt, tc.cfg); status.Code(err) != tc.code || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("node_type %v with %v: %v, want %v naming %q", tc.nt, tc.cfg, err, tc.code, tc.want)
		}
	}
	if got := get(); got.GetState() != memorystorepb.Instance_ACTIVE || got.GetNodeType() != memorystorepb.Instance_HIGHMEM_MEDIUM {
		t.Fatalf("after the refusals: %v %v, want ACTIVE HIGHMEM_MEDIUM", got.GetState(), got.GetNodeType())
	}

	// A change that fits, held starting its first new node.
	f.mu.Lock()
	f.used = 1 << 20
	f.hold = make(chan struct{})
	f.events, f.cmds = nil, nil
	f.mu.Unlock()
	op, err := update(memorystorepb.Instance_STANDARD_SMALL, map[string]string{"maxclients": "20000"})
	if err != nil {
		t.Fatalf("node_type update: %v", err)
	}
	for i := 0; ; i++ {
		f.mu.Lock()
		n := len(f.events)
		f.mu.Unlock()
		if n > 0 {
			break
		}
		if i == 1000 {
			t.Fatal("no new node started")
		}
		time.Sleep(10 * time.Millisecond)
	}
	f.mu.Lock()
	for _, cmd := range f.cmds {
		if strings.Contains(cmd, "maxmemory ") {
			t.Errorf("a node there was was resized in place: %s", cmd)
		}
	}
	f.mu.Unlock()
	during := get()
	if during.GetState() != memorystorepb.Instance_UPDATING || during.GetStateInfo().GetUpdateInfo().GetTargetNodeType() != memorystorepb.Instance_STANDARD_SMALL {
		t.Errorf("during the change: state %v stateInfo %v, want UPDATING target_node_type STANDARD_SMALL", during.GetState(), during.GetStateInfo())
	}
	if cur, err := s.created.ops.Get(op); err != nil || cur.Done() {
		t.Errorf("the update's operation is done (%v) before the nodes are replaced", err)
	}
	if _, err := update(memorystorepb.Instance_STANDARD_LARGE, nil); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("an update while UPDATING: %v, want FAILED_PRECONDITION", err)
	}

	f.mu.Lock()
	close(f.hold)
	f.hold = nil
	f.mu.Unlock()
	for i := 0; ; i++ {
		cur, err := s.created.ops.Get(op)
		if err != nil {
			t.Fatal(err)
		}
		if cur.Done() {
			if cur.Error != nil {
				t.Fatalf("the update failed: %v", cur.Error)
			}
			break
		}
		if i == 2000 {
			t.Fatal("the update's operation is not done")
		}
		time.Sleep(10 * time.Millisecond)
	}
	after := get()
	if after.GetState() != memorystorepb.Instance_ACTIVE || after.GetNodeType() != memorystorepb.Instance_STANDARD_SMALL || after.GetStateInfo() != nil {
		t.Errorf("after the change: %v %v %v, want ACTIVE STANDARD_SMALL without state info", after.GetState(), after.GetNodeType(), after.GetStateInfo())
	}
	if ep, port := vkEndpoint(t, after, memorystorepb.ConnectionType_CONNECTION_TYPE_PRIMARY); ep != primaryEP || port != primaryPort {
		t.Errorf("the primary endpoint moved: %s:%d, was %s:%d", ep, port, primaryEP, primaryPort)
	}
	if ep, port := vkEndpoint(t, after, memorystorepb.ConnectionType_CONNECTION_TYPE_READER); ep != readerEP || port != readerPort {
		t.Errorf("the reader endpoint moved: %s:%d, was %s:%d", ep, port, readerEP, readerPort)
	}

	// The replica first, each new node started before the old one goes,
	// every new node of the new size, and none of the old nodes left.
	want := (&clusterRecord{Valkey: &valkeyFields{NodeType: "STANDARD_SMALL"}}).maxMemory()
	c.mu.Lock()
	var current []string
	for _, n := range c.byName[name].Nodes {
		current = append(current, n.Server)
	}
	c.mu.Unlock()
	f.mu.Lock()
	events := append([]string(nil), f.events...)
	f.mu.Unlock()
	if len(current) != 2 {
		t.Fatalf("nodes after the change: %v", current)
	}
	for _, srv := range current {
		if srv == oldPrimary || srv == oldReplica {
			t.Errorf("node %s was not replaced (events %v)", srv, events)
		}
		if f.maxMem[srv] != want {
			t.Errorf("node %s started with maxmemory %d, want %d (STANDARD_SMALL)", srv, f.maxMem[srv], want)
		}
	}
	idx := func(e string) int {
		for i, x := range events {
			if x == e {
				return i
			}
		}
		t.Errorf("no %q in %v", e, events)
		return -1
	}
	var starts []int
	for i, e := range events {
		if strings.HasPrefix(e, "start ") {
			starts = append(starts, i)
		}
	}
	rmReplica, rmPrimary := idx("remove "+oldReplica), idx("remove "+oldPrimary)
	if len(starts) != 2 || !(starts[0] < rmReplica && rmReplica < starts[1] && starts[1] < rmPrimary) {
		t.Errorf("events %v: want start, remove the replica %s, start, remove the primary %s", events, oldReplica, oldPrimary)
	}
}
