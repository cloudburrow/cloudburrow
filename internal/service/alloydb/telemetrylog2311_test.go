package alloydb

import (
	"testing"
	"time"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/protobuf/proto"
)

// telemetryIdle waits for st's collector tick (which, the fake engine's
// server not answering, ends at once) to finish.
func telemetryIdle(t *testing.T, st *telemetryState) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; {
		st.mu.Lock()
		busy := st.busy
		st.mu.Unlock()
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the collector's tick did not end")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// An instance that stops serving for a while (UpdateInstance restarts its
// server: MAINTENANCE, then READY) keeps how far its server's log was
// read, so the collector reads on from there: the lines its server wrote
// between the last read and its restart reach postgres.log (main CI
// 47759122003: auto_explain's plan of a query run just before
// UpdateInstance was lost, read as a new server's whose file was not
// written since its restart). A deleted instance's position is dropped.
func TestTelemetryKeepsTheLogPositionAcrossARestart2311(t *testing.T) {
	s, err := NewServer("", "", Options{Engine: &fakeEngine{running: map[string]ServerSpec{}}})
	if err != nil {
		t.Fatal(err)
	}
	name := "projects/p/locations/us-central1/clusters/c/instances/i"
	setState := func(state alloydbpb.Instance_State) {
		s.mu.Lock()
		s.instances[name] = &alloydbpb.Instance{Name: name, InstanceType: alloydbpb.Instance_PRIMARY, State: state}
		s.mu.Unlock()
	}
	setState(alloydbpb.Instance_READY)
	s.telemetryTick()
	st := s.telemetryOf(name)
	if st == nil {
		t.Fatal("no telemetry state for a READY instance")
	}
	telemetryIdle(t, st)
	// The collector's reads so far: two minutes' files.
	st.mu.Lock()
	st.primed = true
	st.files = map[string]*logFile{"postgresql-58.csv": {offset: 4096, head: []byte("2026-12-07 06:58")},
		"postgresql-59.csv": {offset: 512, head: []byte("2026-12-07 06:59")}}
	st.mu.Unlock()

	setState(alloydbpb.Instance_MAINTENANCE)
	s.telemetryTick()
	if s.telemetryOf(name) != nil {
		t.Fatal("a telemetry state for an instance in MAINTENANCE")
	}
	setState(alloydbpb.Instance_READY)
	s.telemetryTick()
	next := s.telemetryOf(name)
	if next == nil || next == st {
		t.Fatalf("no new telemetry state once READY again: %v", next)
	}
	telemetryIdle(t, next)
	next.mu.Lock()
	primed, files := next.primed, next.files
	next.mu.Unlock()
	if !primed || len(files) != 2 || files["postgresql-58.csv"] == nil || files["postgresql-58.csv"].offset != 4096 ||
		files["postgresql-59.csv"] == nil || files["postgresql-59.csv"].offset != 512 || string(files["postgresql-59.csv"].head) != "2026-12-07 06:59" {
		t.Fatalf("after the restart: primed %v, files %v, want the offsets read before it", primed, files)
	}
	// A copy: the old state's files are not the new one's.
	if files["postgresql-58.csv"] == st.files["postgresql-58.csv"] {
		t.Error("the new state shares the old state's logFile")
	}

	// Advanced query insights turned on resets the dashboard, not the
	// log's position.
	s.mu.Lock()
	s.instances[name].ObservabilityConfig = &alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(true)}
	s.mu.Unlock()
	s.telemetryTick()
	adv := s.telemetryOf(name)
	if adv == nil || adv == next {
		t.Fatalf("no new telemetry state for advanced query insights: %v", adv)
	}
	telemetryIdle(t, adv)
	adv.mu.Lock()
	if !adv.primed || adv.files["postgresql-58.csv"] == nil || adv.files["postgresql-58.csv"].offset != 4096 {
		t.Errorf("after advanced query insights: primed %v, files %v, want the offsets read before", adv.primed, adv.files)
	}
	adv.mu.Unlock()

	// Stopped, then deleted: the position goes with the instance.
	setState(alloydbpb.Instance_STOPPED)
	s.telemetryTick()
	s.telMu.Lock()
	_, kept := s.telLogs[name]
	s.telMu.Unlock()
	if !kept {
		t.Error("a stopped instance's log position was not kept")
	}
	s.mu.Lock()
	delete(s.instances, name)
	s.mu.Unlock()
	s.telemetryTick()
	s.telMu.Lock()
	_, kept = s.telLogs[name]
	s.telMu.Unlock()
	if kept {
		t.Error("a deleted instance's log position was kept")
	}
}
