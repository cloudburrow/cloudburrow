package gke

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"
)

// The auto-repair delay (#2499). GKE repairs a node that "reports a
// NotReady status on consecutive checks over the given time threshold
// (approximately 10 minutes)" (re-read 2026-12-05:
// https://docs.cloud.google.com/kubernetes-engine/docs/how-to/node-auto-repair),
// and so does every instance by default (DefaultRepairAfter). A test that
// drives a repair would wait those ten minutes, so the delay is an
// instance setting a test may shorten. Google has no such call:
// RepairDelayPath is CloudBurrow's own, on the API's REST port beside the
// clock (clock.go), and it lives in memory: cloudburrow up starts every
// instance at GKE's ten minutes.

// RepairDelayPath is POST {"delay": "30s"}: a node NotReady that long is
// repaired from then on; {"delay": "0s"} puts GKE's ten minutes back. It
// answers {"repairAfter": duration, "default": duration}; GET only reads
// it.
const RepairDelayPath = "/cloudburrow/v1/autoRepair:setDelay"

// SetRepairAfter sets how long a node is NotReady before it is repaired;
// 0 restores Options.RepairAfter (GKE's ten minutes when that is zero).
// It returns the delay now in force.
func (s *Server) SetRepairAfter(d time.Duration) (time.Duration, error) {
	if d < 0 {
		return 0, fmt.Errorf("delay %s is negative", d)
	}
	s.repairOverride.Store(int64(d))
	return s.repairAfter(), nil
}

// RepairAfter is how long a node is NotReady before it is repaired.
func (s *Server) RepairAfter() time.Duration { return s.repairAfter() }

func (s *Server) repairAfter() time.Duration {
	if d := time.Duration(s.repairOverride.Load()); d > 0 {
		return d
	}
	if s.opts.RepairAfter > 0 {
		return s.opts.RepairAfter
	}
	return DefaultRepairAfter
}

func (s *Server) serveRepairDelay(w http.ResponseWriter, r *http.Request) {
	reply := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	fail := func(code int, msg string) {
		reply(code, map[string]any{"error": map[string]any{"code": code, "message": msg}})
	}
	secs := func(d time.Duration) string { return fmt.Sprintf("%gs", d.Seconds()) }
	ok := func() {
		def := DefaultRepairAfter
		if s.opts.RepairAfter > 0 {
			def = s.opts.RepairAfter
		}
		reply(http.StatusOK, map[string]any{"repairAfter": secs(s.repairAfter()), "default": secs(def)})
	}
	switch r.Method {
	case http.MethodGet:
		ok()
		return
	case http.MethodPost:
	default:
		fail(http.StatusMethodNotAllowed, "POST "+RepairDelayPath+" with {\"delay\": \"30s\"}, or GET it")
		return
	}
	var body struct {
		Delay string `json:"delay"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		fail(http.StatusBadRequest, "the body is not JSON: "+err.Error())
		return
	}
	d, err := time.ParseDuration(body.Delay)
	if err != nil {
		fail(http.StatusBadRequest, fmt.Sprintf("delay %q is not a duration such as 30s", body.Delay))
		return
	}
	if _, err := s.SetRepairAfter(d); err != nil {
		fail(http.StatusBadRequest, err.Error())
		return
	}
	ok()
}
