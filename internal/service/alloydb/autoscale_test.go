package alloydb

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
)

// TestAutoscaleRecommend2278: each policy's recommendation, the highest
// winning, within node_count and max_node_count; a schedule's window.
func TestAutoscaleRecommend2278(t *testing.T) {
	target := func(u float64, c int64) *AutoScalingConfig {
		p := &AutoScalingPolicy{Enabled: true, MaxNodeCount: 6}
		if u > 0 {
			p.CPUUtilization = &struct {
				UtilizationTarget float64 `json:"utilizationTarget,omitempty"`
			}{u}
		}
		if c > 0 {
			p.ConnectionsCount = &struct {
				TargetCount i64 `json:"targetCount,omitempty"`
			}{i64(c)}
		}
		return &AutoScalingConfig{Policy: p}
	}
	now := time.Date(2026, 11, 29, 12, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		c      *AutoScalingConfig
		n, min int32
		cpu    float64
		conns  int64
		want   int32
		desc   string
	}{
		{target(0.5, 0), 2, 1, 0.9, 0, 4, "2 nodes at 90% for a 50% target"},
		{target(0.5, 0), 2, 1, 0.1, 0, 1, "idle: node_count"},
		{target(0, 10), 1, 1, 0, 25, 3, "25 connections for 10 a node"},
		{target(0.5, 10), 1, 2, 0.6, 5, 2, "node_count is the floor"},
		{target(0.7, 2), 1, 1, 0.9, 40, 6, "max_node_count is the ceiling"},
	} {
		if got := tc.c.recommend(tc.n, tc.min, now, tc.cpu, tc.conns, true); got != tc.want {
			t.Errorf("%s: %d, want %d", tc.desc, got, tc.want)
		}
	}
	c := target(0.5, 0)
	c.Schedules = []AutoScalingSchedule{{Name: "noon", CronExpression: "0 12 * * *", DurationSec: 3600, MinNodeCount: 5}}
	if got := c.recommend(1, 1, now, 0, 0, true); got != 5 {
		t.Errorf("in the noon window: %d", got)
	}
	if got := c.recommend(1, 1, now.Add(time.Hour), 0, 0, true); got != 1 {
		t.Errorf("after the window: %d", got)
	}
	c.Schedules[0].TimeZone = "America/New_York"
	if got := c.recommend(1, 1, now, 0, 0, true); got != 1 {
		t.Errorf("noon in New York is not noon UTC: %d", got)
	}
	c.Schedules[0].Disabled, c.Schedules[0].TimeZone = true, ""
	if got := c.recommend(1, 1, now, 0, 0, true); got != 1 {
		t.Errorf("a disabled schedule: %d", got)
	}
	for _, bad := range []string{
		`{"policy":{"enabled":true}}`,
		`{"policy":{"enabled":true,"maxNodeCount":"21"}}`,
		`{"policy":{"enabled":true,"maxNodeCount":"1"}}`,
		`{"policy":{"enabled":true,"maxNodeCount":"4","cpuUtilization":{"utilizationTarget":1.5}}}`,
		`{"schedules":[{"name":"a","cronExpression":"not cron","durationSec":"60","minNodeCount":"2"}]}`,
		`{"schedules":[{"name":"a","cronExpression":"* * * * *","durationSec":"60","minNodeCount":"2","timeZone":"Mars/Base"}]}`,
		`{"schedules":[{"cronExpression":"* * * * *","durationSec":"60","minNodeCount":"2"}]}`,
	} {
		var c AutoScalingConfig
		if err := json.Unmarshal([]byte(bad), &c); err != nil {
			t.Fatal(err)
		}
		if c.check(2) == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
}

// TestAutoscaleREST2278: the JSON API takes autoScalingConfig on a read
// pool's create and patch, answers it on every read of the instance, and
// refuses it on a primary; the autoscaler scales the pool out on its
// connections at once, in again after ten minutes below target, and back
// to node_count when turned off, node_count left as set.
func TestAutoscaleREST2278(t *testing.T) {
	f := newFixture(t, Options{})
	f.cluster(t, false)
	f.primary(t)
	h := NewRESTHandler(f.s)
	call := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	waitOp := func(op map[string]any) {
		t.Helper()
		name, _ := op["name"].(string)
		for i := 0; i < 200; i++ {
			if _, o := call("GET", "/v1/"+name, ""); o["done"] == true {
				if o["error"] != nil {
					t.Fatalf("operation: %v", o["error"])
				}
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("operation %s did not finish", name)
	}
	if code, out := call("POST", "/v1/"+cluster+"/instances?instanceId=p2", `{"instanceType":"PRIMARY",
		"readPoolConfig":{"autoScalingConfig":{"policy":{"enabled":true,"maxNodeCount":"3"}}}}`); code != http.StatusBadRequest {
		t.Errorf("a primary's autoscaling: %d %v", code, out)
	}
	code, op := call("POST", "/v1/"+cluster+"/instances?instanceId=pool", `{"instanceType":"READ_POOL","machineConfig":{"cpuCount":2},
		"readPoolConfig":{"nodeCount":1,"autoScalingConfig":{"policy":{"enabled":true,"maxNodeCount":"3","coolDownPeriodSec":"0",
		"connectionsCount":{"targetCount":"10"}}}}}`)
	if code != http.StatusOK {
		t.Fatalf("create: %d %v", code, op)
	}
	waitOp(op)
	name := cluster + "/instances/pool"
	_, in := call("GET", "/v1/"+name, "")
	asc := in["readPoolConfig"].(map[string]any)["autoScalingConfig"].(map[string]any)
	if p := asc["policy"].(map[string]any); p["maxNodeCount"] != "3" || p["enabled"] != true || p["coolDownPeriodSec"] != "0" {
		t.Errorf("autoScalingConfig = %v", asc)
	}
	nodes := func() int {
		g, _ := f.s.GetInstance(context.Background(), &alloydbpb.GetInstanceRequest{Name: name})
		return len(g.GetNodes())
	}
	settle := func() {
		for i := 0; i < 200; i++ {
			g, _ := f.s.GetInstance(context.Background(), &alloydbpb.GetInstanceRequest{Name: name})
			if !g.GetReconciling() {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("still reconciling")
	}
	conns := int64(25)
	f.s.SetAutoscaleSignals(func(string) (float64, int64, bool) { return 0.1, conns, true })
	now := time.Now()
	f.s.autoscaleTick(now)
	settle()
	if n := nodes(); n != 3 {
		t.Fatalf("25 connections for 10 a node: %d nodes, want 3", n)
	}
	if mi := f.s.MetricInstances("p1"); mi[0].Name != name || len(mi[0].Servers) != 3 || !mi[0].Autoscaled || mi[0].Nodes != 3 {
		t.Errorf("metric instance = %+v", mi[0])
	}
	g, _ := f.s.GetInstance(context.Background(), &alloydbpb.GetInstanceRequest{Name: name})
	if g.GetReadPoolConfig().GetNodeCount() != 1 {
		t.Errorf("node_count = %d, want 1 as set", g.GetReadPoolConfig().GetNodeCount())
	}
	conns = 5
	f.s.autoscaleTick(now.Add(time.Minute))
	if n := nodes(); n != 3 {
		t.Errorf("below target for a minute: %d nodes", n)
	}
	f.s.autoscaleTick(now.Add(11 * time.Minute))
	settle()
	if n := nodes(); n != 1 {
		t.Errorf("below target for ten minutes: %d nodes, want 1", n)
	}
	conns = 30
	f.s.autoscaleTick(now.Add(12 * time.Minute))
	settle()
	// Turned off by a patch of the field alone: back to node_count.
	code, op = call("PATCH", "/v1/"+name+"?updateMask=readPoolConfig.autoScalingConfig.policy.enabled",
		`{"readPoolConfig":{"autoScalingConfig":{"policy":{"enabled":false,"maxNodeCount":"3"}}}}`)
	if code != http.StatusOK {
		t.Fatalf("patch: %d %v", code, op)
	}
	waitOp(op)
	settle()
	if n := nodes(); n != 1 {
		t.Errorf("autoscaler off: %d nodes, want 1", n)
	}
	_, in = call("GET", "/v1/"+name, "")
	if p := in["readPoolConfig"].(map[string]any)["autoScalingConfig"].(map[string]any)["policy"].(map[string]any); p["enabled"] != nil {
		t.Errorf("after the patch: %v", p)
	}
}
