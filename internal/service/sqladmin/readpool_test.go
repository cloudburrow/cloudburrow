package sqladmin

import (
	"context"
	"fmt"
	"net"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"

	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
)

// poolProv runs each server as a fake engine keyed by its server's name,
// so a read pool's nodes are told apart; each engine is a replication
// source and reports the connections set for its server.
type poolProv struct {
	mu      sync.Mutex
	started map[string]Spec
	removed []string
	conns   map[string]int64
	port    int
	addrs   map[string]string
	// gate, when set, holds every Start until it is closed.
	gate chan struct{}
}

func newPoolProv() *poolProv {
	return &poolProv{started: map[string]Spec{}, conns: map[string]int64{}, addrs: map[string]string{}, port: 20000}
}

type poolFake struct {
	*fake
	p             *poolProv
	name, version string
	server        string
	// pooling is whether the server runs managed connection pooling,
	// whose pooler is then at its address's port plus 1000 (#2345).
	pooling bool
}

// PoolerAddr is the pooler's address when the server pools connections.
func (e poolFake) PoolerAddr() string {
	if !e.pooling {
		return ""
	}
	host, port, err := net.SplitHostPort(e.Addr())
	if err != nil {
		return ""
	}
	n, _ := strconv.Atoi(port)
	return net.JoinHostPort(host, strconv.Itoa(n+1000))
}

func (e poolFake) Instance() string        { return e.name }
func (e poolFake) DatabaseVersion() string { return e.version }
func (e poolFake) Addr() string {
	e.p.mu.Lock()
	defer e.p.mu.Unlock()
	return e.p.addrs[e.server]
}
func (e poolFake) PrepareReplicationSource(context.Context, string) error { return nil }
func (e poolFake) Promote(context.Context) error                          { return nil }
func (e poolFake) PauseReplication(context.Context, bool) error           { return nil }
func (e poolFake) QueryStats(context.Context) ([]QueryStat, error)        { return nil, nil }
func (e poolFake) SystemStats(context.Context) (SystemStats, error) {
	e.p.mu.Lock()
	defer e.p.mu.Unlock()
	// The reading's own connection, as the servers count it.
	return SystemStats{Connections: e.p.conns[e.server] + 1}, nil
}

func (p *poolProv) Engine(s Spec) Engine {
	return poolFake{fake: newFake(), p: p, name: s.Name, version: s.DatabaseVersion, server: s.ServerName(), pooling: s.PGPooling()}
}
func (p *poolProv) Start(_ context.Context, s Spec) error {
	p.mu.Lock()
	gate := p.gate
	p.mu.Unlock()
	if gate != nil {
		<-gate
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.started[s.ServerName()] = s
	if p.addrs[s.ServerName()] == "" {
		p.port++
		p.addrs[s.ServerName()] = fmt.Sprintf("127.0.0.1:%d", p.port)
	}
	return nil
}
func (p *poolProv) Restart(context.Context, Spec) error { return nil }
func (p *poolProv) Stop(context.Context, Spec) error    { return nil }
func (p *poolProv) Remove(_ context.Context, name string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.removed = append(p.removed, name)
	delete(p.started, name)
	delete(p.addrs, name)
	return nil
}
func (p *poolProv) Prune(context.Context, []string) error { return nil }
func (p *poolProv) Failover(context.Context, Spec, Spec) error {
	return nil
}

func (p *poolProv) servers() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for k := range p.started {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func poolTestServer(t *testing.T) (*Server, *poolProv, *sqladmin.Service) {
	t.Helper()
	prov := newPoolProv()
	srv := NewServer("", newFake())
	if err := srv.EnableConnector("127.0.0.1:0", t.TempDir()); err != nil {
		t.Fatal(err)
	}
	srv.EnableInstanceWrites(prov, "")
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	svc, err := sqladmin.NewService(context.Background(), option.WithEndpoint(ts.URL+"/"), apiauthtest.REST())
	if err != nil {
		t.Fatal(err)
	}
	return srv, prov, svc
}

func mustOp(t *testing.T, svc *sqladmin.Service, op *sqladmin.Operation, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if got := wait(t, svc, "proj", op); got.Error != nil {
		t.Fatalf("operation %s: %+v", got.OperationType, got.Error.Errors[0])
	}
}

func wantErr(t *testing.T, what string, err error, code string, words ...string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), code) {
		t.Errorf("%s: %v, want %s", what, err, code)
		return
	}
	for _, w := range words {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("%s: %v, want it to say %q", what, err, w)
		}
	}
}

func pool(name, master string, n int64) *sqladmin.DatabaseInstance {
	return &sqladmin.DatabaseInstance{Name: name, MasterInstanceName: master, InstanceType: "READ_POOL_INSTANCE", NodeCount: n,
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}
}

// TestReadPoolsThroughTheGoClient (#1524): a read pool is created with
// instanceType READ_POOL_INSTANCE and nodeCount, each node a server of
// its own joined to the pool's read endpoint, answered with its nodes;
// the read endpoint hands connections to the nodes in turn; nodeCount
// scales it; a read replica is made a pool and back; and what Google
// refuses on read pools is refused.
func TestReadPoolsThroughTheGoClient(t *testing.T) {
	srv, prov, svc := poolTestServer(t)
	op, err := svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "prim", DatabaseVersion: "POSTGRES_17",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
	mustOp(t, svc, op, err)
	op, err = svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "ent", DatabaseVersion: "POSTGRES_15",
		Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}}).Do()
	mustOp(t, svc, op, err)

	// Refusals before any pool.
	for _, tc := range []struct {
		what  string
		in    *sqladmin.DatabaseInstance
		code  string
		words []string
	}{
		{"no nodeCount", &sqladmin.DatabaseInstance{Name: "rp", MasterInstanceName: "prim", InstanceType: "READ_POOL_INSTANCE"}, "400", []string{"nodeCount"}},
		{"21 nodes", pool("rp", "prim", 21), "400", []string{"between 1 and 20"}},
		{"no primary", &sqladmin.DatabaseInstance{Name: "rp", InstanceType: "READ_POOL_INSTANCE", NodeCount: 2, DatabaseVersion: "POSTGRES_17",
			Settings: &sqladmin.Settings{Tier: "t"}}, "400", []string{"masterInstanceName"}},
		{"nodeCount on a replica", &sqladmin.DatabaseInstance{Name: "rp", MasterInstanceName: "prim", NodeCount: 2}, "400", []string{"only available for read pools"}},
		{"an Enterprise primary", pool("rp", "ent", 2), "400", []string{"Enterprise Plus"}},
		{"the primary up runs", pool("rp", "pg", 2), "400", []string{"Enterprise Plus"}},
		{"REGIONAL", &sqladmin.DatabaseInstance{Name: "rp", MasterInstanceName: "prim", InstanceType: "READ_POOL_INSTANCE", NodeCount: 2,
			Settings: &sqladmin.Settings{Tier: "t", AvailabilityType: "REGIONAL"}}, "400", []string{"availabilityType"}},
		{"autoscaling without bounds", &sqladmin.DatabaseInstance{Name: "rp", MasterInstanceName: "prim", InstanceType: "READ_POOL_INSTANCE", NodeCount: 2,
			Settings: &sqladmin.Settings{Tier: "t", ReadPoolAutoScaleConfig: &sqladmin.ReadPoolAutoScaleConfig{Enabled: true,
				TargetMetrics: []*sqladmin.TargetMetric{{Metric: "AVERAGE_CPU_UTILIZATION", TargetValue: 0.5}}}}}, "400", []string{"minNodeCount"}},
		{"a CPU target of 0.95", &sqladmin.DatabaseInstance{Name: "rp", MasterInstanceName: "prim", InstanceType: "READ_POOL_INSTANCE", NodeCount: 2,
			Settings: &sqladmin.Settings{Tier: "t", ReadPoolAutoScaleConfig: &sqladmin.ReadPoolAutoScaleConfig{Enabled: true, MinNodeCount: 1, MaxNodeCount: 3,
				TargetMetrics: []*sqladmin.TargetMetric{{Metric: "AVERAGE_CPU_UTILIZATION", TargetValue: 0.95}}}}}, "400", []string{"0.1 and 0.9"}},
		{"nodeCount outside the autoscaling range", &sqladmin.DatabaseInstance{Name: "rp", MasterInstanceName: "prim", InstanceType: "READ_POOL_INSTANCE", NodeCount: 5,
			Settings: &sqladmin.Settings{Tier: "t", ReadPoolAutoScaleConfig: &sqladmin.ReadPoolAutoScaleConfig{Enabled: true, MinNodeCount: 1, MaxNodeCount: 3,
				TargetMetrics: []*sqladmin.TargetMetric{{Metric: "AVERAGE_DB_CONNECTIONS", TargetValue: 50}}}}}, "400", []string{"within"}},
		{"a 30-second cooldown", &sqladmin.DatabaseInstance{Name: "rp", MasterInstanceName: "prim", InstanceType: "READ_POOL_INSTANCE", NodeCount: 2,
			Settings: &sqladmin.Settings{Tier: "t", ReadPoolAutoScaleConfig: &sqladmin.ReadPoolAutoScaleConfig{ScaleInCooldownSeconds: 30}}}, "400", []string{"at least 60"}},
		{"autoscaling on a primary", &sqladmin.DatabaseInstance{Name: "rp", DatabaseVersion: "POSTGRES_17",
			Settings: &sqladmin.Settings{Tier: "t", ReadPoolAutoScaleConfig: &sqladmin.ReadPoolAutoScaleConfig{Enabled: false}}}, "400", []string{"only available for read pools"}},
	} {
		_, err := svc.Instances.Insert("proj", tc.in).Do()
		wantErr(t, tc.what, err, tc.code, tc.words...)
	}

	gate := make(chan struct{})
	prov.mu.Lock()
	prov.gate = gate
	prov.mu.Unlock()
	op, err = svc.Instances.Insert("proj", pool("rp", "prim", 2)).Do()
	if err != nil {
		t.Fatal(err)
	}
	// A second pool's create waits for the first's (about-read-pools).
	_, err = svc.Instances.Insert("proj", pool("rp2", "prim", 1)).Do()
	wantErr(t, "a concurrent create", err, "409", "another operation was already in progress")
	if in, err := svc.Instances.Get("proj", "rp").Do(); err != nil || in.State != "PENDING_CREATE" || len(in.Nodes) != 2 ||
		in.Nodes[0].State != "PENDING_CREATE" {
		t.Errorf("a pool being created: %+v %v", in, err)
	}
	prov.mu.Lock()
	prov.gate = nil
	prov.mu.Unlock()
	close(gate)
	mustOp(t, svc, op, nil)
	in, err := svc.Instances.Get("proj", "rp").Do()
	if err != nil {
		t.Fatal(err)
	}
	if in.InstanceType != "READ_POOL_INSTANCE" || in.NodeCount != 2 || len(in.Nodes) != 2 || in.State != "RUNNABLE" ||
		in.MasterInstanceName != "proj:prim" || in.Settings.AvailabilityType != "" {
		t.Fatalf("pool: %+v", in)
	}
	for i, n := range in.Nodes {
		if want := fmt.Sprintf("rp-node-%02d", i+1); n.Name != want || n.State != "RUNNABLE" || n.GceZone == "" ||
			len(n.IpAddresses) != 1 || n.IpAddresses[0].Type != "PRIMARY" || !strings.HasPrefix(n.DnsName, want+".") {
			t.Errorf("node %d: %+v", i+1, n)
		}
	}
	if in.Nodes[0].GceZone == in.Nodes[1].GceZone {
		t.Errorf("both nodes in %s: Google alternates the zones", in.Nodes[0].GceZone)
	}
	if got := prov.servers(); strings.Join(got, ",") != "ent,prim,rp-node-01,rp-node-02" {
		t.Errorf("servers: %v", got)
	}
	if sp := prov.started["rp-node-02"]; sp.PoolServer != "rp" || sp.MasterInstanceName != "prim" || sp.Name != "rp" {
		t.Errorf("node 2's spec: %+v", sp)
	}
	// The read endpoint hands connections to the nodes in turn.
	e := srv.engine("rp")
	seen := map[string]bool{}
	for range 4 {
		seen[e.Addr()] = true
	}
	if len(seen) != 2 {
		t.Errorf("the read endpoint's addresses: %v", seen)
	}
	if p, _ := svc.Instances.Get("proj", "prim").Do(); p == nil || len(p.ReplicaNames) != 1 || p.ReplicaNames[0] != "rp" {
		t.Errorf("the primary's replicaNames: %+v", p)
	}
	var nodes []string
	for _, m := range srv.MetricInstances("proj") {
		if strings.HasPrefix(m.Name, "rp") {
			nodes = append(nodes, m.Name+"="+m.Server)
		}
	}
	sort.Strings(nodes)
	if strings.Join(nodes, ",") != "rp-node-01=rp-node-01,rp-node-02=rp-node-02" {
		t.Errorf("metric instances: %v", nodes)
	}

	// What a read pool does not support.
	_, err = svc.Instances.PromoteReplica("proj", "rp").Do()
	wantErr(t, "promoteReplica", err, "400", "not supported for read pools")
	_, err = svc.Instances.Restart("proj", "rp").Do()
	wantErr(t, "restart", err, "400", "not supported for read pools")
	_, err = svc.Instances.StopReplica("proj", "rp").Do()
	wantErr(t, "stopReplica", err, "400", "not supported for read pools")
	_, err = svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "rr", MasterInstanceName: "rp"}).Do()
	wantErr(t, "a replica of a pool", err, "400", "read pool")
	_, err = svc.Instances.Patch("proj", "rp", &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{ActivationPolicy: "NEVER"}}).Do()
	wantErr(t, "stopping a pool", err, "400")
	_, err = svc.Instances.Patch("proj", "rp", &sqladmin.DatabaseInstance{DatabaseVersion: "POSTGRES_18"}).Do()
	wantErr(t, "upgrading a pool", err, "400", "major database version")
	_, err = svc.Instances.Patch("proj", "prim", &sqladmin.DatabaseInstance{DatabaseVersion: "POSTGRES_18", IncludeReplicasForMajorVersionUpgrade: true}).Do()
	wantErr(t, "upgrading a pool's primary", err, "", "read pool")
	_, err = svc.Instances.Patch("proj", "rp", &sqladmin.DatabaseInstance{NodeCount: 21}).Do()
	wantErr(t, "21 nodes", err, "400", "between 1 and 20")
	_, err = svc.Instances.Patch("proj", "prim", &sqladmin.DatabaseInstance{NodeCount: 2}).Do()
	wantErr(t, "nodeCount on a primary", err, "400", "only available for read pools")

	// Scale out, then in: the added node's server starts, the removed
	// nodes' go, the last first.
	op, err = svc.Instances.Patch("proj", "rp", &sqladmin.DatabaseInstance{NodeCount: 3}).Do()
	mustOp(t, svc, op, err)
	if in, _ = svc.Instances.Get("proj", "rp").Do(); in.NodeCount != 3 || len(in.Nodes) != 3 || in.Nodes[2].Name != "rp-node-03" {
		t.Errorf("after scaling out: %+v", in)
	}
	op, err = svc.Instances.Patch("proj", "rp", &sqladmin.DatabaseInstance{NodeCount: 1, Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-4"}}).Do()
	mustOp(t, svc, op, err)
	if in, _ = svc.Instances.Get("proj", "rp").Do(); in.NodeCount != 1 || len(in.Nodes) != 1 || in.Settings.Tier != "db-perf-optimized-N-4" {
		t.Errorf("after scaling in: %+v", in)
	}
	if got := prov.servers(); strings.Join(got, ",") != "ent,prim,rp-node-01" {
		t.Errorf("servers after scaling in: %v", got)
	}

	// A read replica made a read pool and back (create-read-pool).
	op, err = svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "rr", MasterInstanceName: "prim",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2"}}).Do()
	mustOp(t, svc, op, err)
	// One replication user per primary: a later replica keeps the
	// password the pool's nodes sign in with, so a node started after it
	// (or one that reconnects) still signs in.
	prov.mu.Lock()
	rrPass, nodePass := prov.started["rr"].ReplicationPassword, prov.started["rp-node-01"].ReplicationPassword
	prov.mu.Unlock()
	if rrPass == "" || rrPass != nodePass {
		t.Errorf("the replica's replication password differs from the pool node's")
	}
	_, err = svc.Instances.Patch("proj", "rr", &sqladmin.DatabaseInstance{InstanceType: "READ_POOL_INSTANCE"}).Do()
	wantErr(t, "a conversion without nodeCount", err, "400", "nodeCount")
	op, err = svc.Instances.Patch("proj", "rr", &sqladmin.DatabaseInstance{InstanceType: "READ_POOL_INSTANCE", NodeCount: 2}).Do()
	mustOp(t, svc, op, err)
	if in, _ = svc.Instances.Get("proj", "rr").Do(); in.InstanceType != "READ_POOL_INSTANCE" || in.NodeCount != 2 || len(in.Nodes) != 2 {
		t.Errorf("the converted replica: %+v", in)
	}
	if got := prov.servers(); strings.Join(got, ",") != "ent,prim,rp-node-01,rr-node-01,rr-node-02" {
		t.Errorf("servers after the conversion: %v", got)
	}
	_, err = svc.Instances.Patch("proj", "rr", &sqladmin.DatabaseInstance{InstanceType: "READ_REPLICA_INSTANCE"}).Do()
	wantErr(t, "back to a replica without ZONAL", err, "400", "ZONAL")
	op, err = svc.Instances.Patch("proj", "rr", &sqladmin.DatabaseInstance{InstanceType: "READ_REPLICA_INSTANCE",
		Settings: &sqladmin.Settings{AvailabilityType: "ZONAL"}}).Do()
	mustOp(t, svc, op, err)
	if in, _ = svc.Instances.Get("proj", "rr").Do(); in.InstanceType != "READ_REPLICA_INSTANCE" || in.NodeCount != 0 || len(in.Nodes) != 0 {
		t.Errorf("the pool made a replica: %+v", in)
	}
	if got := prov.servers(); strings.Join(got, ",") != "ent,prim,rp-node-01,rr" {
		t.Errorf("servers after the conversion back: %v", got)
	}

	// Deleting the pool removes its nodes and its read endpoint.
	op, err = svc.Instances.Delete("proj", "rp").Do()
	mustOp(t, svc, op, err)
	if got := prov.servers(); strings.Join(got, ",") != "ent,prim,rr" {
		t.Errorf("servers after the delete: %v", got)
	}
	prov.mu.Lock()
	removed := strings.Join(prov.removed, ",")
	prov.mu.Unlock()
	if !strings.HasSuffix(removed, "rp-node-01,rp") {
		t.Errorf("removed: %s", removed)
	}
}

// TestReadPoolAutoscaling (#1524, read-pool-autoscaling): with
// AVERAGE_DB_CONNECTIONS, a pool scales out by as many nodes as its mean
// connections ask for, within its maximum, and in by one node at a time,
// no sooner than the scale-in cooldown on the server's clock; with
// disableScaleIn it does not scale in; with AVERAGE_CPU_UTILIZATION its
// nodes' CPU time is read.
func TestReadPoolAutoscaling(t *testing.T) {
	srv, prov, svc := poolTestServer(t)
	op, err := svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "prim", DatabaseVersion: "POSTGRES_17",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2"}}).Do()
	mustOp(t, svc, op, err)
	p := pool("rp", "prim", 1)
	p.Settings.ReadPoolAutoScaleConfig = &sqladmin.ReadPoolAutoScaleConfig{Enabled: true, MinNodeCount: 1, MaxNodeCount: 3,
		ScaleInCooldownSeconds: 60, ScaleOutCooldownSeconds: 60,
		TargetMetrics: []*sqladmin.TargetMetric{{Metric: "AVERAGE_DB_CONNECTIONS", TargetValue: 10}}}
	op, err = svc.Instances.Insert("proj", p).Do()
	mustOp(t, svc, op, err)
	in, _ := svc.Instances.Get("proj", "rp").Do()
	if c := in.Settings.ReadPoolAutoScaleConfig; c == nil || !c.Enabled || c.MaxNodeCount != 3 || len(c.TargetMetrics) != 1 {
		t.Fatalf("readPoolAutoScaleConfig: %+v", in.Settings)
	}
	nodes := func() int64 {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			srv.emu.RLock()
			c := srv.writes.byName["rp"]
			n, busy := c.spec.NodeCount, c.scaling
			srv.emu.RUnlock()
			if !busy || time.Now().After(deadline) {
				return int64(n)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	setConns := func(n int64) {
		prov.mu.Lock()
		for k := range prov.started {
			if strings.HasPrefix(k, "rp-node-") {
				prov.conns[k] = n
			}
		}
		prov.mu.Unlock()
	}
	// Each change writes a system event audit log entry (#2345).
	var amu sync.Mutex
	var audits []AuditEvent
	srv.SetAuditSink(func(e AuditEvent) { amu.Lock(); audits = append(audits, e); amu.Unlock() })
	// 25 connections on one node, a target of 10: 3 nodes.
	setConns(25)
	srv.autoscaleTick(context.Background())
	if n := nodes(); n != 3 {
		t.Fatalf("after 25 connections on 1 node: %d nodes, want 3", n)
	}
	amu.Lock()
	if len(audits) != 1 || audits[0].Method != "cloudsql.instances.readPoolAutoScale" || audits[0].Instance != "rp" ||
		audits[0].Project != "proj" || audits[0].OldNodeCount != 1 || audits[0].NewNodeCount != 3 {
		t.Errorf("the scale-out's audit entries: %+v", audits)
	}
	amu.Unlock()
	ops, _ := svc.Operations.List("proj").Instance("rp").Do()
	if len(ops.Items) == 0 || ops.Items[0].OperationType != "UPDATE" {
		t.Errorf("the autoscaling operation: %+v", ops.Items)
	}
	// 40 connections each on 3 nodes still asks for more than the maximum.
	setConns(40)
	srv.autoscaleTick(context.Background())
	if n := nodes(); n != 3 {
		t.Errorf("above the maximum: %d nodes", n)
	}
	// No load: one node at a time, each a cooldown after the last.
	setConns(0)
	srv.autoscaleTick(context.Background())
	if n := nodes(); n != 2 {
		t.Fatalf("after the load went: %d nodes, want 2", n)
	}
	srv.autoscaleTick(context.Background())
	if n := nodes(); n != 2 {
		t.Errorf("within the scale-in cooldown: %d nodes, want 2", n)
	}
	if _, err := srv.Advance(61 * time.Second); err != nil {
		t.Fatal(err)
	}
	srv.autoscaleTick(context.Background())
	if n := nodes(); n != 1 {
		t.Errorf("after the cooldown: %d nodes, want 1", n)
	}
	// disableScaleIn keeps the nodes it scaled out to.
	op, err = svc.Instances.Patch("proj", "rp", &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{
		ReadPoolAutoScaleConfig: &sqladmin.ReadPoolAutoScaleConfig{Enabled: true, MinNodeCount: 1, MaxNodeCount: 2, DisableScaleIn: true,
			ScaleOutCooldownSeconds: 60,
			TargetMetrics:           []*sqladmin.TargetMetric{{Metric: "AVERAGE_CPU_UTILIZATION", TargetValue: 0.5}}}}}).Do()
	mustOp(t, svc, op, err)
	// CPU: each node's CPU time, read twice, a second apart at 2 cores.
	var cpuMu sync.Mutex
	cpu := map[string]float64{}
	srv.SetReadPoolCPU(func(_ context.Context, server string) (float64, bool) {
		cpuMu.Lock()
		defer cpuMu.Unlock()
		return cpu[server], true
	})
	srv.autoscaleTick(context.Background()) // the first reading
	if n := nodes(); n != 1 {
		t.Fatalf("after the first CPU reading: %d nodes", n)
	}
	time.Sleep(200 * time.Millisecond)
	cpuMu.Lock()
	cpu["rp-node-01"] = 0.36 // 0.36 s in 0.2 s at 2 cores: 0.9
	cpuMu.Unlock()
	srv.autoscaleTick(context.Background())
	if n := nodes(); n != 2 {
		t.Fatalf("at 90%% CPU with a target of 50%%: %d nodes, want 2", n)
	}
	if _, err := srv.Advance(10 * time.Minute); err != nil {
		t.Fatal(err)
	}
	srv.autoscaleTick(context.Background())
	if n := nodes(); n != 2 {
		t.Errorf("with disableScaleIn: %d nodes, want 2", n)
	}
	// Turning it off stops it.
	op, err = svc.Instances.Patch("proj", "rp", &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{
		ReadPoolAutoScaleConfig: &sqladmin.ReadPoolAutoScaleConfig{Enabled: false, ForceSendFields: []string{"Enabled"}}}}).Do()
	mustOp(t, svc, op, err)
	setConns(500)
	srv.autoscaleTick(context.Background())
	if n := nodes(); n != 2 {
		t.Errorf("with autoscaling off: %d nodes", n)
	}
}

func TestAutoscaleTarget(t *testing.T) {
	cfg := &autoScaleConfig{MinNodeCount: 2, MaxNodeCount: 10, TargetMetrics: []struct {
		Metric      string  `json:"metric"`
		TargetValue float64 `json:"targetValue"`
	}{{metricCPU, 0.5}, {metricConns, 100}}}
	for _, tc := range []struct {
		n             int
		cpu, conns    float64
		cpuOK, connOK bool
		want          int
		ok            bool
	}{
		{4, 0.5, 100, true, true, 4, true},
		{4, 0.75, 50, true, true, 6, true},   // CPU asks the more
		{4, 0.25, 300, true, true, 10, true}, // connections, capped at the maximum
		{4, 0.1, 10, true, true, 2, true},    // the minimum
		{4, 0, 0, false, false, 4, false},
		{3, 0.6, 0, true, false, 4, true},
	} {
		got, ok := autoscaleTarget(cfg, tc.n, tc.cpu, tc.cpuOK, tc.conns, tc.connOK)
		if got != tc.want || ok != tc.ok {
			t.Errorf("%+v: %d %v", tc, got, ok)
		}
	}
}

func TestPoolNodeServerNames(t *testing.T) {
	if got := poolNodeServer("rp", 3); got != "rp-node-03" {
		t.Errorf("short: %s", got)
	}
	long := strings.Repeat("a", maxInstanceName)
	if got := poolNodeServer(long, 12); len(got) > maxInstanceName || !strings.HasSuffix(got, "-node-12") {
		t.Errorf("long: %s", got)
	}
}
