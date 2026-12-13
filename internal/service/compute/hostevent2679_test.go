package compute

import (
	"context"
	"strings"
	"sync"
	"testing"
)

// adoptVMs is hostVMs whose Adopt answers by instance, as computeVMs
// does: true for a guest that still runs (its pod there, or starting again
// with its node), false for one that is gone.
type adoptVMs struct {
	*hostVMs
	amu    sync.Mutex
	alive  map[string]bool
	asked  map[string]bool
	frozen map[string]bool
}

func (f *adoptVMs) Adopt(_ context.Context, vm VMSpec, suspended bool) (bool, error) {
	f.amu.Lock()
	defer f.amu.Unlock()
	f.asked[vm.Name] = true
	if f.alive[vm.Name] && suspended {
		f.frozen[vm.Name] = true
	}
	return f.alive[vm.Name], nil
}

// TestRecoverPlainInstances2679: at up every RUNNING or SUSPENDED
// instance is taken back, whatever its disks, not only those with
// encrypted disks (#2572): one whose guest still runs is adopted (its SSH
// tunnel started again, a suspended one frozen again) with no host event;
// one whose guest is gone restarts (compute.instances.automaticRestart),
// or with scheduling.automaticRestart false is TERMINATED
// (compute.instances.hostError) and starts again with instances.start; a
// stopped one is left alone.
func TestRecoverPlainInstances2679(t *testing.T) {
	r := newHostEventRig(t)
	vms := &adoptVMs{hostVMs: r.vms, alive: map[string]bool{}, asked: map[string]bool{}, frozen: map[string]bool{}}
	z := "zones/us-central1-a/"
	for _, n := range []string{"runs", "frozen", "gone", "manual", "stopped"} {
		newVM(t, r.s, "us-central1-a", n, "e2-small")
	}
	mustCall(t, r.s, "POST", z+"instances/frozen/suspend", nil)
	mustCall(t, r.s, "POST", z+"instances/manual/setScheduling", obj{"automaticRestart": false, "onHostMaintenance": "MIGRATE"})
	mustCall(t, r.s, "POST", z+"instances/stopped/stop", nil)
	r.waitAll()
	vms.alive["runs"], vms.alive["frozen"] = true, true

	r.vms.mu.Lock()
	r.vms.starts = map[string]VMSpec{}
	r.vms.mu.Unlock()
	s, err := New(Options{State: r.state, VMs: vms})
	if err != nil {
		t.Fatal(err)
	}
	r.s = s
	lines := s.RecoverInstances(context.Background())
	r.waitAll()
	got := strings.Join(lines, "\n")

	if !vms.asked["runs"] || !vms.asked["frozen"] || !vms.asked["gone"] || !vms.asked["manual"] || vms.asked["stopped"] {
		t.Errorf("Adopt asked for %v, want every running or suspended instance", vms.asked)
	}
	if st := r.status("runs"); st != stRunning || r.started("runs") {
		t.Errorf("a plain VM whose guest still runs: %s, started again %v", st, r.started("runs"))
	}
	if !strings.Contains(got, "/instances/runs still runs: its SSH tunnel is up again") {
		t.Errorf("up.log lines: %q", lines)
	}
	if st := r.status("frozen"); st != stSuspended || !vms.frozen["frozen"] || r.started("frozen") {
		t.Errorf("a suspended plain VM: %s, frozen %v, started %v", st, vms.frozen["frozen"], r.started("frozen"))
	}
	for _, vm := range []string{"runs", "frozen"} {
		if r.lastOp(vm, "compute.instances.automaticRestart") != nil || r.lastOp(vm, "compute.instances.hostError") != nil {
			t.Errorf("%s, taken back, had a host event", vm)
		}
	}

	// Its guest gone: restarted as a host event, as on Google.
	op := r.lastOp("gone", "compute.instances.automaticRestart")
	if op == nil || str(op, "user") != "system" || op["error"] != nil || str(op, "status") != "DONE" {
		t.Errorf("the automaticRestart operation of a plain VM whose guest is gone: %v", op)
	}
	if st := r.status("gone"); st != stRunning || !r.started("gone") {
		t.Errorf("a plain VM whose guest is gone: %s, started %v", st, r.started("gone"))
	}

	// automaticRestart false: "you must manually restart your instance".
	op = r.lastOp("manual", "compute.instances.hostError")
	if op == nil || str(op, "user") != "system" || !strings.Contains(str(op, "statusMessage"), "automaticRestart is false") {
		t.Errorf("the hostError operation: %v", op)
	}
	if st := r.status("manual"); st != stTerminated || r.started("manual") {
		t.Errorf("automaticRestart false, its guest gone: %s, started %v", st, r.started("manual"))
	}
	mustCall(t, r.s, "POST", z+"instances/manual/start", nil)
	if st := r.status("manual"); st != stRunning || !r.started("manual") {
		t.Errorf("started by its user: %s", st)
	}

	if st := r.status("stopped"); st != stTerminated || r.started("stopped") {
		t.Errorf("a stopped VM after up: %s, started %v", st, r.started("stopped"))
	}
}
