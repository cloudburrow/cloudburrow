package gke

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/container/apiv1/containerpb"
)

// TestRepairDelay2499: the instance repairs after GKE's ten minutes until
// RepairDelayPath shortens the delay; a node NotReady that long is then
// repaired, one NotReady less is not, and 0s puts the ten minutes back.
func TestRepairDelay2499(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	s, f := newCtlServer(t, &now)
	h := NewRESTHandler(s)
	call := func(method, body string) (int, map[string]any) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, RepairDelayPath, strings.NewReader(body)))
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	if code, out := call(http.MethodGet, ""); code != http.StatusOK || out["repairAfter"] != "600s" || out["default"] != "600s" {
		t.Fatalf("GET before any setting = %d %v", code, out)
	}
	for _, bad := range []string{`{"delay": "soon"}`, `{"delay": "-1s"}`, `not json`} {
		if code, out := call(http.MethodPost, bad); code != http.StatusBadRequest {
			t.Errorf("POST %s = %d %v, want 400", bad, code, out)
		}
	}
	if code, _ := call(http.MethodDelete, ""); code != http.StatusMethodNotAllowed {
		t.Errorf("DELETE = %d, want 405", code)
	}
	if s.RepairAfter() != DefaultRepairAfter {
		t.Fatalf("a refused setting changed the delay to %s", s.RepairAfter())
	}

	ctx := context.Background()
	const loc = "us-central1-a"
	op, err := s.CreateCluster(ctx, &containerpb.CreateClusterRequest{Parent: "projects/p/locations/" + loc,
		Cluster: &containerpb.Cluster{Name: "c1", InitialNodeCount: 1}})
	mustDone(t, s, loc, op, err)
	node := f.pools["default-pool"][0].Name
	f.cmu.Lock()
	f.notReady[node] = now.Add(-20 * time.Second)
	f.cmu.Unlock()
	if ops := s.Autoscale(ctx); len(ops) != 0 {
		t.Fatalf("a node NotReady for 20s was repaired with GKE's delay: %v", ops)
	}
	if code, out := call(http.MethodPost, `{"delay": "30s"}`); code != http.StatusOK || out["repairAfter"] != "30s" || out["default"] != "600s" {
		t.Fatalf("POST 30s = %d %v", code, out)
	}
	if ops := s.Autoscale(ctx); len(ops) != 0 {
		t.Fatalf("a node NotReady for 20s was repaired with a 30s delay: %v", ops)
	}
	now = now.Add(15 * time.Second)
	ops := s.Autoscale(ctx)
	if len(ops) != 1 || ops[0].OperationType != containerpb.Operation_AUTO_REPAIR_NODES {
		t.Fatalf("a node NotReady for 35s with a 30s delay: repair operations = %v", ops)
	}
	wait(t, s, "p", loc, ops[0])
	if strings.Join(f.repaired, ",") != node {
		t.Errorf("repaired %v, want %s", f.repaired, node)
	}
	if code, out := call(http.MethodPost, `{"delay": "0s"}`); code != http.StatusOK || out["repairAfter"] != "600s" || s.RepairAfter() != DefaultRepairAfter {
		t.Errorf("POST 0s = %d %v, want GKE's ten minutes back", code, out)
	}
}
