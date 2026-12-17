package redisadmin

import (
	"testing"
	"time"

	redispb "cloud.google.com/go/redis/apiv1/redispb"
)

// TestStandardMaintenanceWaitsForTheReplica3115 (#3115): a Standard tier
// instance's maintenance fails over to the replica only once it has the
// primary's data as it was when the maintenance began (a write the
// primary acknowledged just before is kept); a replica that never catches
// up within catchUpWait is still promoted, as a failover is documented to
// risk "acknowledged writes".
func TestStandardMaintenanceWaitsForTheReplica3115(t *testing.T) {
	s, h := newHA(t)
	createHA(t, s, "mw", &redispb.Instance{Tier: redispb.Instance_STANDARD_HA, MemorySizeGb: 1})
	name := haParent + "/instances/mw"
	replica := func() *haNode {
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, n := range h.nodes {
			if n.primary != "" {
				return n
			}
		}
		return nil
	}
	promoted := func(n *haNode) bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return n.primary == ""
	}
	run := func() chan struct{} {
		s.created.mu.Lock()
		s.created.busy[name] = maintenanceRestarted
		s.created.mu.Unlock()
		done := make(chan struct{})
		go func() { s.created.maintain(name); close(done) }()
		return done
	}

	// The primary is 500 bytes ahead: a write just acknowledged.
	rep := replica()
	if rep == nil {
		t.Fatal("no replica")
	}
	h.mu.Lock()
	h.primaryOffset = 500
	h.mu.Unlock()
	done := run()
	time.Sleep(400 * time.Millisecond)
	if promoted(rep) {
		t.Fatal("the replica was promoted before it had the primary's last write")
	}
	h.mu.Lock()
	rep.offset = 500 // it catches up
	h.mu.Unlock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the maintenance did not end once the replica caught up")
	}
	if !promoted(rep) {
		t.Error("the caught-up replica was not promoted")
	}

	// A replica that never catches up: promoted after catchUpWait.
	defer func(w time.Duration) { catchUpWait = w }(catchUpWait)
	catchUpWait = 300 * time.Millisecond
	rep = replica()
	h.mu.Lock()
	h.primaryOffset = 2000
	h.mu.Unlock()
	start := time.Now()
	done = run()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the maintenance waited past catchUpWait")
	}
	if !promoted(rep) || time.Since(start) < catchUpWait {
		t.Errorf("a lagging replica: promoted %v after %s; want promoted after catchUpWait %s", promoted(rep), time.Since(start), catchUpWait)
	}
	if inst, _ := s.GetInstance(t.Context(), &redispb.GetInstanceRequest{Name: name}); inst.GetState() != redispb.Instance_READY {
		t.Errorf("after the maintenance: %v", inst.GetState())
	}
}
