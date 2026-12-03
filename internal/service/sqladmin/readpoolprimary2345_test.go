package sqladmin

import (
	"context"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestPrimaryBlockedWhileItsPoolAutoscales (#2345): "All other operations
// on the read pool and the primary instance are blocked until read pool
// autoscaling completes" (read-pool-autoscaling, read 2026-12-02). While
// the autoscaler adds a node, a patch of the primary, a user's insert, a
// database's insert and a restart of it are 409; reads of it and the
// connectors' certificates are not; and once the scale is done the
// primary's patch runs. A manual scale (a patch of nodeCount) does not
// block the primary.
func TestPrimaryBlockedWhileItsPoolAutoscales(t *testing.T) {
	srv, prov, svc := poolTestServer(t)
	op, err := svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "prim", DatabaseVersion: "POSTGRES_17",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2"}}).Do()
	mustOp(t, svc, op, err)
	p := pool("rp", "prim", 1)
	p.Settings.ReadPoolAutoScaleConfig = &sqladmin.ReadPoolAutoScaleConfig{Enabled: true, MinNodeCount: 1, MaxNodeCount: 2,
		ScaleInCooldownSeconds: 60, ScaleOutCooldownSeconds: 60,
		TargetMetrics: []*sqladmin.TargetMetric{{Metric: "AVERAGE_DB_CONNECTIONS", TargetValue: 10}}}
	op, err = svc.Instances.Insert("proj", p).Do()
	mustOp(t, svc, op, err)

	gate := make(chan struct{})
	prov.mu.Lock()
	prov.gate = gate
	for k := range prov.started {
		if k == poolNodeServer("rp", 1) {
			prov.conns[k] = 25
		}
	}
	prov.mu.Unlock()
	done := make(chan struct{})
	go func() { srv.autoscaleTick(context.Background()); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		srv.emu.RLock()
		busy := srv.writes.byName["rp"].autoScaling
		srv.emu.RUnlock()
		if busy {
			break
		}
		if time.Now().After(deadline) {
			close(gate)
			t.Fatal("the autoscaler did not start scaling the pool")
		}
		time.Sleep(10 * time.Millisecond)
	}

	_, err = svc.Instances.Patch("proj", "prim", &sqladmin.DatabaseInstance{
		Settings: &sqladmin.Settings{UserLabels: map[string]string{"k": "v"}}}).Do()
	wantErr(t, "a patch of the primary while its pool autoscales", err, "409", "another operation was already in progress")
	_, err = svc.Users.Insert("proj", "prim", &sqladmin.User{Name: "u1", Password: "Pass-word1"}).Do()
	wantErr(t, "a user's insert on the primary while its pool autoscales", err, "409")
	_, err = svc.Databases.Insert("proj", "prim", &sqladmin.Database{Name: "d1"}).Do()
	wantErr(t, "a database's insert on the primary while its pool autoscales", err, "409")
	_, err = svc.Instances.Restart("proj", "prim").Do()
	wantErr(t, "a restart of the primary while its pool autoscales", err, "409")
	_, err = svc.Instances.Patch("proj", "rp", &sqladmin.DatabaseInstance{NodeCount: 2}).Do()
	wantErr(t, "a patch of the pool while it autoscales", err, "409")
	if in, err := svc.Instances.Get("proj", "prim").Do(); err != nil || in.State != "RUNNABLE" {
		t.Errorf("a read of the primary while its pool autoscales: %+v %v", in, err)
	}
	if _, err := svc.Users.List("proj", "prim").Do(); err != nil {
		t.Errorf("the primary's users while its pool autoscales: %v", err)
	}
	close(gate)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the scale did not finish")
	}
	srv.emu.RLock()
	n, busy := srv.writes.byName["rp"].spec.NodeCount, srv.writes.byName["rp"].autoScaling
	srv.emu.RUnlock()
	if n != 2 || busy {
		t.Fatalf("after the scale: %d nodes, autoscaling %v", n, busy)
	}
	op, err = svc.Instances.Patch("proj", "prim", &sqladmin.DatabaseInstance{
		Settings: &sqladmin.Settings{UserLabels: map[string]string{"k": "v"}}}).Do()
	mustOp(t, svc, op, err)

	// A manual scale is not autoscaling: the primary is not blocked.
	op, err = svc.Instances.Patch("proj", "rp", &sqladmin.DatabaseInstance{NodeCount: 1}).Do()
	mustOp(t, svc, op, err)
	gate = make(chan struct{})
	prov.mu.Lock()
	prov.gate = gate
	prov.mu.Unlock()
	scale, err := svc.Instances.Patch("proj", "rp", &sqladmin.DatabaseInstance{NodeCount: 2}).Do()
	if err != nil {
		close(gate)
		t.Fatal(err)
	}
	op, err = svc.Instances.Patch("proj", "prim", &sqladmin.DatabaseInstance{
		Settings: &sqladmin.Settings{UserLabels: map[string]string{"k": "w"}}}).Do()
	prov.mu.Lock()
	prov.gate = nil
	prov.mu.Unlock()
	close(gate)
	if err != nil {
		t.Errorf("a patch of the primary while its pool is scaled by hand: %v, want it run", err)
	} else {
		mustOp(t, svc, op, nil)
	}
	mustOp(t, svc, scale, nil)
}
