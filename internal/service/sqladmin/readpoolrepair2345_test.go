package sqladmin

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// repairProv is a poolProv whose servers can be made down or their
// replication broken, which Start mends, and which records the order of
// its starts, removals and restarts.
type repairProv struct {
	*poolProv
	hmu      sync.Mutex
	down     map[string]bool
	broken   map[string]bool
	events   []string
	restarts []string
}

func (p *repairProv) record(ev string) {
	p.hmu.Lock()
	defer p.hmu.Unlock()
	p.events = append(p.events, ev)
}

func (p *repairProv) Engine(s Spec) Engine {
	return repairFake{poolFake: p.poolProv.Engine(s).(poolFake), rp: p}
}

func (p *repairProv) Start(ctx context.Context, s Spec) error {
	p.hmu.Lock()
	delete(p.down, s.ServerName())
	delete(p.broken, s.ServerName())
	p.hmu.Unlock()
	p.record("start " + s.ServerName())
	return p.poolProv.Start(ctx, s)
}

func (p *repairProv) Remove(ctx context.Context, name string) error {
	p.record("remove " + name)
	return p.poolProv.Remove(ctx, name)
}

func (p *repairProv) Restart(_ context.Context, s Spec) error {
	p.hmu.Lock()
	defer p.hmu.Unlock()
	p.restarts = append(p.restarts, s.ServerName())
	return nil
}

type repairFake struct {
	poolFake
	rp *repairProv
}

func (e repairFake) InstalledVersion(ctx context.Context) (string, error) {
	e.rp.hmu.Lock()
	down := e.rp.down[e.server]
	e.rp.hmu.Unlock()
	if down {
		return "", errors.New("connection refused")
	}
	return e.poolFake.InstalledVersion(ctx)
}

func (e repairFake) ReplicationBroken(context.Context) (bool, error) {
	e.rp.hmu.Lock()
	defer e.rp.hmu.Unlock()
	return e.rp.broken[e.server], nil
}

func repairTestServer(t *testing.T) (*Server, *repairProv, *sqladmin.Service) {
	t.Helper()
	srv, base, svc := poolTestServer(t)
	rp := &repairProv{poolProv: base, down: map[string]bool{}, broken: map[string]bool{}}
	srv.emu.Lock()
	srv.writes.prov = rp
	srv.emu.Unlock()
	return srv, rp, svc
}

func opTypes(t *testing.T, svc *sqladmin.Service, instance string) []string {
	t.Helper()
	ops, err := svc.Operations.List("proj").Instance(instance).Do()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, op := range ops.Items {
		out = append(out, op.OperationType)
	}
	return out
}

// TestReadPoolRepair (#2345): a read pool is created in a
// CREATE_READ_POOL operation; a node whose server stops answering is
// started again, and one whose replication is broken rebuilt, each in a
// REPAIR_READ_POOL operation after repairAfter readings in a row find it
// so; a node that recovers in between is left alone; nothing is repaired
// while the primary is not serving; and a patch while a repair runs is
// 409.
func TestReadPoolRepair(t *testing.T) {
	srv, prov, svc := repairTestServer(t)
	op, err := svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "prim", DatabaseVersion: "POSTGRES_17",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
	mustOp(t, svc, op, err)
	op, err = svc.Instances.Insert("proj", pool("rp", "prim", 2)).Do()
	if err != nil {
		t.Fatal(err)
	}
	if op.OperationType != "CREATE_READ_POOL" {
		t.Errorf("a pool's create is a %s operation, want CREATE_READ_POOL", op.OperationType)
	}
	mustOp(t, svc, op, nil)
	ctx := context.Background()
	n1, n2 := poolNodeServer("rp", 1), poolNodeServer("rp", 2)

	// Down for fewer readings than repairAfter, then up: no repair.
	prov.hmu.Lock()
	prov.down[n2] = true
	prov.hmu.Unlock()
	for range repairAfter - 1 {
		srv.repairTick(ctx)
	}
	if in, err := srv.instancesGet(t, svc, "rp"); err != nil || in.Nodes[1].State != "REPAIRING" || in.State != "RUNNABLE" {
		t.Errorf("a node that does not answer: %+v %v, want it REPAIRING in a RUNNABLE pool", in, err)
	}
	prov.hmu.Lock()
	delete(prov.down, n2)
	prov.hmu.Unlock()
	srv.repairTick(ctx)
	if got := opTypes(t, svc, "rp"); slices.Contains(got, "REPAIR_READ_POOL") {
		t.Errorf("a node that answered again was repaired: %v", got)
	}

	// Down repairAfter readings in a row: started again, its data kept.
	prov.hmu.Lock()
	prov.down[n2] = true
	prov.events = nil
	prov.hmu.Unlock()
	for range repairAfter {
		srv.repairTick(ctx)
	}
	prov.hmu.Lock()
	events := slices.Clone(prov.events)
	prov.hmu.Unlock()
	if !slices.Equal(events, []string{"start " + n2}) {
		t.Errorf("repairing a node that is down: %v, want it started again", events)
	}
	if got := opTypes(t, svc, "rp"); !slices.Contains(got, "REPAIR_READ_POOL") || !slices.Contains(got, "CREATE_READ_POOL") {
		t.Errorf("the pool's operations: %v, want CREATE_READ_POOL and REPAIR_READ_POOL", got)
	}
	if in, err := srv.instancesGet(t, svc, "rp"); err != nil || in.Nodes[1].State != "RUNNABLE" {
		t.Errorf("after the repair: %+v %v", in, err)
	}

	// Replication broken: rebuilt.
	prov.hmu.Lock()
	prov.broken[n1] = true
	prov.events = nil
	prov.hmu.Unlock()
	for range repairAfter {
		srv.repairTick(ctx)
	}
	prov.hmu.Lock()
	events = slices.Clone(prov.events)
	prov.hmu.Unlock()
	if !slices.Equal(events, []string{"remove " + n1, "start " + n1}) {
		t.Errorf("repairing a node whose replication is broken: %v, want it rebuilt", events)
	}

	// Nothing is repaired while the primary is not serving.
	srv.emu.Lock()
	srv.writes.byName["prim"].state = "MAINTENANCE"
	srv.emu.Unlock()
	prov.hmu.Lock()
	prov.down[n1] = true
	prov.events = nil
	prov.hmu.Unlock()
	for range repairAfter + 1 {
		srv.repairTick(ctx)
	}
	prov.hmu.Lock()
	events = slices.Clone(prov.events)
	prov.hmu.Unlock()
	if len(events) != 0 {
		t.Errorf("a pool whose primary is in maintenance was repaired: %v", events)
	}
	srv.emu.Lock()
	srv.writes.byName["prim"].state = "RUNNABLE"
	srv.writes.byName["rp"].repairing = true
	srv.emu.Unlock()
	_, err = svc.Instances.Patch("proj", "rp", &sqladmin.DatabaseInstance{NodeCount: 3}).Do()
	wantErr(t, "a scale while a repair runs", err, "409", "another operation was already in progress")
	srv.emu.Lock()
	srv.writes.byName["rp"].repairing = false
	srv.emu.Unlock()
}

// instancesGet gets instance name.
func (s *Server) instancesGet(t *testing.T, svc *sqladmin.Service, name string) (*sqladmin.DatabaseInstance, error) {
	t.Helper()
	return svc.Instances.Get("proj", name).Do()
}

// TestMaintenanceOfReplicasAndPoolsFirst (#2345): a primary's maintenance
// event maintains its read replicas and read pools first, each in a
// MAINTENANCE operation of its own that ends before the primary's starts,
// every node of a pool restarted; a deny period on the primary skips them
// all.
func TestMaintenanceOfReplicasAndPoolsFirst(t *testing.T) {
	srv, prov, svc := repairTestServer(t)
	op, err := svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "prim", DatabaseVersion: "POSTGRES_17",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
	mustOp(t, svc, op, err)
	op, err = svc.Instances.Insert("proj", pool("rp", "prim", 2)).Do()
	mustOp(t, svc, op, err)
	op, err = svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "rr", MasterInstanceName: "prim",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
	mustOp(t, svc, op, err)

	now := time.Now().UTC()
	srv.emu.Lock()
	sp := srv.writes.byName["prim"].spec
	sp.Maintenance = &Maintenance{Start: now.Add(-time.Second), Deadline: now.Add(time.Hour)}
	srv.writes.byName["prim"].spec = sp
	srv.emu.Unlock()
	srv.runMaintenance("prim", now)

	prov.hmu.Lock()
	restarts := slices.Clone(prov.restarts)
	prov.hmu.Unlock()
	if len(restarts) != 4 || restarts[3] != "prim" || !slices.Contains(restarts[:3], "rr") ||
		!slices.Contains(restarts[:3], poolNodeServer("rp", 1)) || !slices.Contains(restarts[:3], poolNodeServer("rp", 2)) {
		t.Errorf("restarts in the primary's maintenance: %v, want the replica's and both nodes' before the primary's", restarts)
	}
	maint := func(name string) *sqladmin.Operation {
		ops, err := svc.Operations.List("proj").Instance(name).Do()
		if err != nil {
			t.Fatal(err)
		}
		for _, op := range ops.Items {
			if op.OperationType == "MAINTENANCE" {
				return wait(t, svc, "proj", op)
			}
		}
		t.Fatalf("%s has no MAINTENANCE operation", name)
		return nil
	}
	p := maint("prim")
	for _, r := range []string{"rp", "rr"} {
		// Compare as times: RFC 3339 strings drop trailing zeros of the
		// fraction, so ".25167Z" sorts after ".251678Z" as text.
		op := maint(r)
		end, err := time.Parse(time.RFC3339Nano, op.EndTime)
		if err != nil {
			t.Fatalf("%s's maintenance EndTime %q: %v", r, op.EndTime, err)
		}
		start, err := time.Parse(time.RFC3339Nano, p.StartTime)
		if err != nil {
			t.Fatalf("the primary's maintenance StartTime %q: %v", p.StartTime, err)
		}
		if end.After(start) {
			t.Errorf("%s's maintenance ended at %s, after the primary's began at %s", r, op.EndTime, p.StartTime)
		}
	}

	// A deny period on the primary covers its replicas and pools too.
	prov.hmu.Lock()
	prov.restarts = nil
	prov.hmu.Unlock()
	srv.emu.Lock()
	sp = srv.writes.byName["prim"].spec
	sp.Maintenance = &Maintenance{Start: now.Add(-time.Second), Deadline: now.Add(time.Hour)}
	sp.Settings = cloneSettings(sp.Settings)
	sp.Settings["denyMaintenancePeriods"] = []any{map[string]any{"startDate": now.AddDate(0, 0, -1).Format("2006-01-02"),
		"endDate": now.AddDate(0, 0, 1).Format("2006-01-02"), "time": "00:00:00"}}
	srv.writes.byName["prim"].spec = sp
	srv.emu.Unlock()
	srv.runMaintenance("prim", now)
	prov.hmu.Lock()
	restarts = slices.Clone(prov.restarts)
	prov.hmu.Unlock()
	if len(restarts) != 0 {
		t.Errorf("restarts in a deny period: %v, want none", restarts)
	}
}

func cloneSettings(m map[string]any) map[string]any {
	out := make(map[string]any, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}

// TestSQLServerReadPoolEULAFirst (#2345): a SQL Server read pool whose
// request names its version is refused 412 for want of the user's
// acceptance of Microsoft's licence before its primary is looked up, so
// with no SQL Server primary at all; with it, the missing primary is 404.
func TestSQLServerReadPoolEULAFirst(t *testing.T) {
	_, svc, _, _ := msBackupServer(t)
	in := msPool("rp", "nosuch", 2)
	in.DatabaseVersion = "SQLSERVER_2022_ENTERPRISE"
	if _, err := msPoolInsert(t, svc, in, false); code(err) != 412 || !strings.Contains(err.Error(), "never accepts it on your behalf") {
		t.Errorf("a SQL Server pool without the licence: %v, want 412", err)
	}
	if _, err := msPoolInsert(t, svc, in, true); code(err) != 404 {
		t.Errorf("a SQL Server pool of no primary: %v, want 404", err)
	}
}
