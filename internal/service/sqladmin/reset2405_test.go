package sqladmin

import (
	"context"
	"strings"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestResetProjectDuringAReadPoolReshape (#2405): a read pool's node
// still starting when its project is reset is removed once its start is
// done; the reshape left it running after the reset.
func TestResetProjectDuringAReadPoolReshape(t *testing.T) {
	srv, prov, svc := poolTestServer(t)
	op, err := svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "prim", DatabaseVersion: "POSTGRES_17",
		Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", Edition: "ENTERPRISE_PLUS"}}).Do()
	mustOp(t, svc, op, err)
	op, err = svc.Instances.Insert("proj", pool("rp", "prim", 2)).Do()
	mustOp(t, svc, op, err)

	gate := make(chan struct{})
	prov.mu.Lock()
	prov.gate = gate
	prov.mu.Unlock()
	if _, err := svc.Instances.Patch("proj", "rp", &sqladmin.DatabaseInstance{NodeCount: 4}).Do(); err != nil {
		t.Fatal(err)
	}
	// Node 3's start is held; the reset runs meanwhile.
	time.Sleep(100 * time.Millisecond)
	if err := srv.ResetProject(context.Background(), "proj"); err != nil {
		t.Fatalf("ResetProject: %v", err)
	}
	prov.mu.Lock()
	prov.gate = nil
	prov.mu.Unlock()
	close(gate)

	deadline := time.Now().Add(10 * time.Second)
	for {
		left := prov.servers()
		if len(left) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("servers still running after the reset and the reshape: %s", strings.Join(left, ","))
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The reshape started no node after it was cancelled.
	time.Sleep(200 * time.Millisecond)
	if left := prov.servers(); len(left) != 0 {
		t.Errorf("servers started after the reset: %v", left)
	}
}
