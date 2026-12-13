package redisadmin

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	memorystorepb "cloud.google.com/go/memorystore/apiv1/memorystorepb"
	clusterpb "cloud.google.com/go/redis/cluster/apiv1/clusterpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/lro"
)

// limitData is what limitConn answers about a node's data: INFO memory's
// used_memory, and one key of bigKey bytes.
type limitData struct {
	mu     sync.Mutex
	used   int64
	bigKey int64
	cmds   []string
}

// answer is d's reply to args, or ok false for a command it leaves to
// the node.
func (d *limitData) answer(args []any) (any, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cmds = append(d.cmds, strings.TrimSpace(fmt.Sprintln(args...)))
	cmd := strings.ToUpper(fmt.Sprint(args[0]))
	switch {
	case cmd == "INFO" && len(args) == 2 && strings.EqualFold(fmt.Sprint(args[1]), "memory"):
		return fmt.Sprintf("# Memory\r\nused_memory:%d\r\nmaxmemory:0\r\n", d.used), true
	case cmd == "INFO" && len(args) == 2 && strings.EqualFold(fmt.Sprint(args[1]), "keyspace"):
		return "# Keyspace\r\ndb0:keys=1,expires=0,avg_ttl=0\r\n", true
	case cmd == "SCAN":
		return []any{"0", []any{"big"}}, true
	case cmd == "MEMORY":
		return d.bigKey, true
	}
	return nil, false
}

func (d *limitData) sent(prefix string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []string
	for _, c := range d.cmds {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

// limitConn is a ClusterNode answering from d, "OK" to the rest, or the
// node's own when next is set.
type limitConn struct {
	d    *limitData
	next ClusterNode
}

func (c limitConn) Do(ctx context.Context, args ...any) (any, error) {
	if v, ok := c.d.answer(args); ok {
		return v, nil
	}
	if c.next != nil {
		return c.next.Do(ctx, args...)
	}
	return "OK", nil
}

func (c limitConn) Pipe(ctx context.Context, cmds [][]any) ([]any, error) {
	out := make([]any, len(cmds))
	for i, cm := range cmds {
		var err error
		if out[i], err = c.Do(ctx, cm...); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (limitConn) Close() error { return nil }

// specNodes records each node's Spec; heldNodes is a ClusterRuntime whose
// starts record the Spec and then wait for ctx.
type heldNodes struct {
	mu    sync.Mutex
	specs map[string]Spec
}

func (f *heldNodes) StartClusterNode(ctx context.Context, spec Spec) (string, string, int, error) {
	f.mu.Lock()
	f.specs[spec.Server] = spec
	f.mu.Unlock()
	<-ctx.Done()
	return "", "", 0, ctx.Err()
}

func (f *heldNodes) Remove(context.Context, string) error { return nil }

func (f *heldNodes) spec(t *testing.T, server string) Spec {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		f.mu.Lock()
		s, ok := f.specs[server]
		f.mu.Unlock()
		if ok {
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("node %s was not started", server)
		}
	}
}

// wantNode checks a node's Spec: its maxmemory and settings.
func wantNode(t *testing.T, what string, s Spec, maxGB float64, settings map[string]string) {
	t.Helper()
	if want := int64(maxGB * (1 << 30)); s.MaxMemory != want {
		t.Errorf("%s: maxmemory %d, want %d (%v GB)", what, s.MaxMemory, want, maxGB)
	}
	for k, v := range settings {
		if s.Configs[k] != v {
			t.Errorf("%s: %s = %q, want %q", what, k, s.Configs[k], v)
		}
	}
	if _, ok := s.Configs["maxmemory"]; ok {
		t.Errorf("%s: maxmemory is in the settings as well as Spec.MaxMemory: %v", what, s.Configs)
	}
}

// TestNodeTypeDefaults2751 (#2751): a node of each node type runs, unless
// the configs say otherwise, the node specification's defaults: maxmemory
// is the default writable keyspace (not the total node capacity), and
// maxclients and maxmemory-clients the node type's default client
// connections and maximum memory for clients.
func TestNodeTypeDefaults2751(t *testing.T) {
	for _, tc := range []struct {
		r        *clusterRecord
		maxGB    float64
		settings map[string]string
	}{
		{&clusterRecord{NodeType: "REDIS_SHARED_CORE_NANO"}, 1.12, map[string]string{"maxclients": "5000", "maxmemory-clients": "12%"}},
		{&clusterRecord{NodeType: "REDIS_STANDARD_SMALL"}, 5.2, map[string]string{"maxclients": "16000", "maxmemory-clients": "7%"}},
		{&clusterRecord{NodeType: "REDIS_HIGHMEM_MEDIUM"}, 10.4, map[string]string{"maxclients": "32000", "maxmemory-clients": "7%"}},
		{&clusterRecord{NodeType: "REDIS_HIGHMEM_XLARGE"}, 46.4, map[string]string{"maxclients": "64000", "maxmemory-clients": "4%"}},
		{&clusterRecord{NodeType: "REDIS_HIGHMEM_2XLARGE", RedisConfigs: map[string]string{"maxclients": "20000", "maxmemory": "100gb"}}, 100,
			map[string]string{"maxclients": "20000", "maxmemory-clients": "4%"}},
		{&clusterRecord{Valkey: &valkeyFields{NodeType: "CUSTOM_PICO", Mode: "CLUSTER_DISABLED"}}, 1.08, map[string]string{"maxclients": "16000", "maxmemory-clients": "12%"}},
		{&clusterRecord{Valkey: &valkeyFields{NodeType: "STANDARD_LARGE"}}, 20.8, map[string]string{"maxclients": "32000", "maxmemory-clients": "7%"}},
		{&clusterRecord{Valkey: &valkeyFields{NodeType: "HIGHMEM_XLARGE"}, RedisConfigs: map[string]string{"maxmemory-clients": "10%"}}, 46.4,
			map[string]string{"maxclients": "64000", "maxmemory-clients": "10%"}},
	} {
		what := tc.r.NodeType
		if tc.r.Valkey != nil {
			what = tc.r.Valkey.NodeType
		}
		wantNode(t, what, tc.r.spec("n"), tc.maxGB, tc.settings)
	}
}

// TestRedisClusterNodeTypeRefusals2751 (#2751): Memorystore for Redis
// Cluster refuses what Memorystore for Valkey does (#2750): redis_configs
// the node type does not support (a maxclients above its maximum client
// connections, a maxmemory above its capacity, a maxmemory-clients that
// is not a percentage), at create, on a redis_configs update and on a
// node type change; a smaller node type that cannot hold the data,
// naming a recommended node type; and a scale-down while a key is 128 MB
// or more. A change that fits starts nodes with the new node type's
// defaults for the settings the user has not set, and keeps those set.
func TestRedisClusterNodeTypeRefusals2751(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	api := NewServer(Instance{Project: "p"}, nil)
	rt := &heldNodes{specs: map[string]Spec{}}
	d := &limitData{}
	api.clusters = &clusters{api: api, byName: map[string]*clusterRecord{}, busy: map[string]string{}, now: time.Now, bg: ctx,
		rt: rt, dial: func(string, string, string) ClusterNode { return limitConn{d: d} }}
	api.created = &instances{byID: map[string]*record{}, ops: lro.NewStore(nil)}
	const parent = "projects/p/locations/us-central1"
	const name = parent + "/clusters/c"
	api.clusters.byName[name] = &clusterRecord{Name: name, ShardCount: 1, NodeType: "REDIS_HIGHMEM_XLARGE", NextNode: 1,
		Nodes: []*clusterNode{{Server: clusterServerName(name, 0), Shard: 0, Primary: true, addr: "old:1"}}, state: clusterpb.Cluster_ACTIVE, pendingReplicas: -1}
	cs := NewClusterServer(api)

	if _, err := cs.CreateCluster(ctx, &clusterpb.CreateClusterRequest{Parent: parent, ClusterId: "toomany", Cluster: &clusterpb.Cluster{
		ShardCount: proto.Int32(1), NodeType: clusterpb.NodeType_REDIS_STANDARD_SMALL, RedisConfigs: map[string]string{"maxclients": "40000"},
		PscConfigs: []*clusterpb.PscConfig{{Network: "projects/p/global/networks/default"}}}}); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "32000") {
		t.Errorf("a create with maxclients 40000 on REDIS_STANDARD_SMALL: %v, want INVALID_ARGUMENT naming its 32000", err)
	}
	update := func(nt clusterpb.NodeType, cfg map[string]string) error {
		var paths []string
		if nt != clusterpb.NodeType_NODE_TYPE_UNSPECIFIED {
			paths = append(paths, "node_type")
		}
		if cfg != nil {
			paths = append(paths, "redis_configs")
		}
		_, err := cs.UpdateCluster(ctx, &clusterpb.UpdateClusterRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: paths},
			Cluster: &clusterpb.Cluster{Name: name, NodeType: nt, RedisConfigs: cfg}})
		return err
	}
	small := clusterpb.NodeType_REDIS_STANDARD_SMALL
	for _, tc := range []struct {
		nt     clusterpb.NodeType
		cfg    map[string]string
		used   int64
		bigKey int64
		code   codes.Code
		want   string
	}{
		{0, map[string]string{"maxclients": "70000"}, 0, 0, codes.InvalidArgument, "maxclients=70000"},
		{0, map[string]string{"maxmemory-clients": "50mb"}, 0, 0, codes.InvalidArgument, "maxmemory-clients"},
		{0, map[string]string{"maxmemory": "60gb"}, 0, 0, codes.InvalidArgument, "maxmemory"},
		{small, map[string]string{"maxclients": "40000"}, 0, 0, codes.InvalidArgument, "maxclients=40000"},
		{small, map[string]string{"maxmemory": "10gb"}, 0, 0, codes.InvalidArgument, "maxmemory=\"10gb\""},
		{small, nil, 6 << 30, 0, codes.FailedPrecondition, "recommended node type is REDIS_HIGHMEM_MEDIUM"},
		// The recommendation is by the default writable keyspace.
		{small, map[string]string{"maxmemory": "4gb"}, 6 << 30, 0, codes.FailedPrecondition, "recommended node type is REDIS_HIGHMEM_MEDIUM"},
		{small, nil, 1 << 20, 200 << 20, codes.FailedPrecondition, "less than 128 MB"},
	} {
		d.mu.Lock()
		d.used, d.bigKey = tc.used, tc.bigKey
		d.mu.Unlock()
		if err := update(tc.nt, tc.cfg); status.Code(err) != tc.code || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("node_type %v with %v (used %d, a key of %d): %v, want %v naming %q", tc.nt, tc.cfg, tc.used, tc.bigKey, err, tc.code, tc.want)
		}
	}
	if got := d.sent("CONFIG SET"); len(got) > 0 {
		t.Errorf("a refused update set %v", got)
	}
	api.clusters.mu.Lock()
	if r := api.clusters.byName[name]; r.NodeType != "REDIS_HIGHMEM_XLARGE" || len(r.RedisConfigs) > 0 {
		t.Errorf("after the refusals: %s %v", r.NodeType, r.RedisConfigs)
	}
	api.clusters.mu.Unlock()

	// A scale-down that fits: maxmemory and maxclients move to the
	// REDIS_STANDARD_SMALL defaults, the maxmemory-clients set stays.
	d.mu.Lock()
	d.used, d.bigKey = 1<<30, 1<<20
	d.mu.Unlock()
	if err := update(small, map[string]string{"maxmemory-clients": "10%"}); err != nil {
		t.Fatalf("a scale-down that fits: %v", err)
	}
	wantNode(t, "the new REDIS_STANDARD_SMALL node", rt.spec(t, clusterServerName(name, 1)), 5.2,
		map[string]string{"maxclients": "16000", "maxmemory-clients": "10%"})
}

// TestValkeyNodeTypeRefusals2751 (#2751): Memorystore for Valkey refuses
// a maxmemory above the node type's capacity and a scale-down while a key
// is 128 MB or more, recommends a node type by its default writable
// keyspace, and starts the new nodes of a node type change with the new
// node type's defaults.
func TestValkeyNodeTypeRefusals2751(t *testing.T) {
	oldEvery := healthEvery
	healthEvery = time.Hour
	t.Cleanup(func() { healthEvery = oldEvery })
	s, _ := newHA(t)
	f := &nodeTypeNodes{vkNodes: &vkNodes{t: t, nodes: map[string]*vkNode{}, byAddr: map[string]*vkNode{}}, maxMem: map[string]int64{}}
	specs := &specLog{nodeTypeNodes: f, specs: map[string]Spec{}}
	d := &limitData{}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.EnableValkey(ctx, specs, func(addr, _, _ string) ClusterNode { return limitConn{d: d, next: vkConn{f.vkNodes, addr}} }, nil)
	ms := NewMemorystoreServer(s)
	c := s.valkey
	psc := []*memorystorepb.PscAutoConnection{{ProjectId: "test-project", Network: "projects/test-project/global/networks/default"}}
	create := func(id string, cfg map[string]string) error {
		_, err := ms.CreateInstance(ctx, &memorystorepb.CreateInstanceRequest{Parent: haParent, InstanceId: id, Instance: &memorystorepb.Instance{
			Mode: memorystorepb.Instance_CLUSTER_DISABLED, ReplicaCount: proto.Int32(1), NodeType: memorystorepb.Instance_CUSTOM_MINI,
			EngineConfigs: cfg, PscAutoConnections: psc}})
		return err
	}
	if err := create("vk-mm", map[string]string{"maxmemory": "4gb"}); status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "maxmemory") {
		t.Errorf("a create with maxmemory 4gb on CUSTOM_MINI (3.75 GB): %v, want INVALID_ARGUMENT", err)
	}
	if err := create("vk-pct", map[string]string{"maxmemory-clients": "101%"}); status.Code(err) != codes.InvalidArgument {
		t.Errorf("a create with maxmemory-clients 101%%: %v, want INVALID_ARGUMENT", err)
	}
	name := haParent + "/instances/vk-lim"
	if err := create("vk-lim", nil); err != nil {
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
	waitActive := func() {
		t.Helper()
		for i := 0; get().GetState() != memorystorepb.Instance_ACTIVE; i++ {
			if i == 2000 {
				t.Fatal("the instance is not ACTIVE")
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitActive()
	c.mu.Lock()
	var first []string
	for _, n := range c.byName[name].Nodes {
		first = append(first, n.Server)
	}
	c.mu.Unlock()
	for _, srv := range first {
		wantNode(t, "a CUSTOM_MINI node", specs.get(srv), 3, map[string]string{"maxclients": "16000", "maxmemory-clients": "12%"})
	}
	update := func(nt memorystorepb.Instance_NodeType) (string, error) {
		op, err := ms.UpdateInstance(ctx, &memorystorepb.UpdateInstanceRequest{UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"node_type"}},
			Instance: &memorystorepb.Instance{Name: name, NodeType: nt}})
		return op.GetName(), err
	}
	d.mu.Lock()
	d.used = 1536 << 20 // 1.5 GB: more than CUSTOM_PICO's 1.08 GB, less than CUSTOM_MICRO's 2 GB
	d.mu.Unlock()
	if _, err := update(memorystorepb.Instance_CUSTOM_PICO); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "recommended node type is CUSTOM_MICRO") {
		t.Errorf("CUSTOM_PICO holding 1.5 GB: %v, want FAILED_PRECONDITION recommending CUSTOM_MICRO", err)
	}
	d.mu.Lock()
	d.used, d.bigKey = 1<<20, 130<<20
	d.mu.Unlock()
	if _, err := update(memorystorepb.Instance_CUSTOM_PICO); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "128 MB") {
		t.Errorf("CUSTOM_PICO with a key of 130 MB: %v, want FAILED_PRECONDITION", err)
	}
	if got := get().GetNodeType(); got != memorystorepb.Instance_CUSTOM_MINI {
		t.Fatalf("after the refusals: %v", got)
	}

	// A scale-up: the new nodes have HIGHMEM_MEDIUM's defaults.
	op, err := update(memorystorepb.Instance_HIGHMEM_MEDIUM)
	if err != nil {
		t.Fatalf("a scale-up: %v", err)
	}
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
	c.mu.Lock()
	var now []string
	for _, n := range c.byName[name].Nodes {
		now = append(now, n.Server)
	}
	c.mu.Unlock()
	for _, srv := range now {
		wantNode(t, "a HIGHMEM_MEDIUM node", specs.get(srv), 10.4, map[string]string{"maxclients": "32000", "maxmemory-clients": "7%"})
	}
}

// specLog is nodeTypeNodes recording each node's Spec.
type specLog struct {
	*nodeTypeNodes
	mu    sync.Mutex
	specs map[string]Spec
}

func (f *specLog) StartClusterNode(ctx context.Context, spec Spec) (string, string, int, error) {
	f.mu.Lock()
	f.specs[spec.Server] = spec
	f.mu.Unlock()
	return f.nodeTypeNodes.StartClusterNode(ctx, spec)
}

func (f *specLog) get(server string) Spec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.specs[server]
}
