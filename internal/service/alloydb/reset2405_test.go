package alloydb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestResetProjectDuringAnAutoscale (#2405): a reset while the autoscaler
// is adding a read pool's nodes waits for (cancels) the resize, so no node
// starts after it and none is left running; the resize was not an
// operation, so the reset did not wait for it.
func TestResetProjectDuringAnAutoscale(t *testing.T) {
	f := newFixture(t, Options{})
	f.cluster(t, false)
	f.primary(t)
	h := NewRESTHandler(f.s)
	r := httptest.NewRequest("POST", "/v1/"+cluster+"/instances?instanceId=pool", strings.NewReader(`{"instanceType":"READ_POOL",
		"machineConfig":{"cpuCount":2},"readPoolConfig":{"nodeCount":1,"autoScalingConfig":{"policy":{"enabled":true,
		"maxNodeCount":"3","coolDownPeriodSec":"0","connectionsCount":{"targetCount":"10"}}}}}`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	// The create's operation ends before the autoscaler runs.
	for i := 0; ; i++ {
		f.s.mu.Lock()
		busy := false
		for _, op := range f.s.ops {
			busy = busy || !op.GetDone()
		}
		f.s.mu.Unlock()
		if !busy {
			break
		}
		if i > 500 {
			t.Fatal("the pool's create did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}

	held := &heldEngine{fakeEngine: f.eng, hold: make(chan struct{})}
	f.s.opts.Engine = held
	f.s.SetAutoscaleSignals(func(string) (float64, int64, bool) { return 0.1, 25, true })
	f.s.autoscaleTick(time.Now())

	if err := f.s.ResetProject(withTimeout(t), "p1"); err != nil {
		t.Fatalf("ResetProject: %v", err)
	}
	close(held.hold)
	time.Sleep(300 * time.Millisecond)
	f.eng.mu.Lock()
	defer f.eng.mu.Unlock()
	if len(f.eng.running) != 0 {
		t.Errorf("servers running after the reset: %v", f.eng.running)
	}
}

func withTimeout(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}
