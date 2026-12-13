package compute

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// hostVMs is sealVMs with Suspend and Adopt recorded.
type hostVMs struct {
	*sealVMs
	hmu       sync.Mutex
	suspended map[string]bool
	adopt     bool
	adopted   []string
}

func (f *hostVMs) Suspend(_ context.Context, vm VMSpec) error {
	f.hmu.Lock()
	defer f.hmu.Unlock()
	f.suspended[vm.Name] = true
	return nil
}

func (f *hostVMs) Adopt(_ context.Context, vm VMSpec, _ bool) (bool, error) {
	f.hmu.Lock()
	defer f.hmu.Unlock()
	f.adopted = append(f.adopted, vm.Name)
	return f.adopt, nil
}

// hostEventRig is an instance's state across the CLI's restart: one
// Server, then another from its state file, the backend's disks kept.
type hostEventRig struct {
	t     *testing.T
	state string
	vms   *hostVMs
	kms   *fakeKMS
	s     *Server
}

const hostKey = "projects/p/locations/us-central1/keyRings/r/cryptoKeys/k1"

func newHostEventRig(t *testing.T) *hostEventRig {
	t.Helper()
	r := &hostEventRig{t: t, state: filepath.Join(t.TempDir(), "compute.json"),
		vms: &hostVMs{sealVMs: newSealVMs(), suspended: map[string]bool{}},
		kms: &fakeKMS{primary: map[string]int{hostKey: 1}, disabled: map[string]bool{}}}
	r.s = r.server()
	return r
}

func (r *hostEventRig) server() *Server {
	r.t.Helper()
	s, err := New(Options{State: r.state, VMs: r.vms})
	if err != nil {
		r.t.Fatal(err)
	}
	s.UseKMS(r.kms)
	return s
}

// restart is `cloudburrow stop` and `up`: every open encrypted disk is
// closed (releaseComputeDisks), the guests are gone with the node, and a
// new Server reads the state and reopens the disks.
func (r *hostEventRig) restart() []string {
	r.t.Helper()
	r.s.mu.Lock()
	var open []DiskSpec
	for rel, o := range r.s.res {
		if isInstance(rel, o) {
			open = append(open, r.s.vmSpecLocked(o).Encrypted()...)
		}
	}
	r.s.mu.Unlock()
	for _, d := range open {
		if err := r.vms.SealDisk(context.Background(), d); err != nil {
			r.t.Fatal(err)
		}
	}
	r.vms.mu.Lock()
	r.vms.starts = map[string]VMSpec{}
	r.vms.mu.Unlock()
	r.s = r.server()
	lines := r.s.RecoverInstances(context.Background())
	r.waitAll()
	return lines
}

// waitAll waits for every operation still running.
func (r *hostEventRig) waitAll() {
	r.s.mu.Lock()
	var rels []string
	for rel := range r.s.waiters {
		rels = append(rels, rel)
	}
	r.s.mu.Unlock()
	for _, rel := range rels {
		r.s.waitOpDone(context.Background(), rel)
	}
}

func (r *hostEventRig) status(vm string) string {
	r.t.Helper()
	return str(mustCall(r.t, r.s, "GET", "zones/us-central1-a/instances/"+vm, nil), "status")
}

// lastOp is the instance's latest operation of type opType.
func (r *hostEventRig) lastOp(vm, opType string) obj {
	r.s.mu.Lock()
	defer r.s.mu.Unlock()
	var out obj
	for _, op := range r.s.ops {
		if str(op, "operationType") == opType && strings.HasSuffix(str(op, "targetLink"), "/instances/"+vm) {
			out = op
		}
	}
	return out
}

func (r *hostEventRig) started(vm string) bool {
	r.vms.mu.Lock()
	defer r.vms.mu.Unlock()
	_, ok := r.vms.starts[vm]
	return ok
}

// TestReopenEncryptedCMEK2572: after a restart a running VM's Cloud KMS
// disk is open again and its guest restarted, as the system event
// compute.instances.automaticRestart; with the key version disabled at
// the restart the VM is TERMINATED (compute.instances.hostError), its
// disk sealed, and it starts once the version is enabled again.
func TestReopenEncryptedCMEK2572(t *testing.T) {
	r := newHostEventRig(t)
	z := "zones/us-central1-a/"
	mustCall(t, r.s, "POST", z+"disks", obj{"name": "data", "sizeGb": "10", "diskEncryptionKey": obj{"kmsKeyName": hostKey}})
	key := r.vms.diskKey(t, r.s, z+"disks/data")
	newVM(t, r.s, "us-central1-a", "vm", "n2-standard-2")
	mustCall(t, r.s, "POST", z+"instances/vm/attachDisk", obj{"source": z + "disks/data", "deviceName": "data"})
	r.vms.put(key, "written before stop")

	lines := r.restart()
	if st := r.status("vm"); st != stRunning {
		t.Fatalf("after the restart: %s, want RUNNING (%q)", st, lines)
	}
	if p, sealed := r.vms.state(key); sealed || p != "written before stop" {
		t.Errorf("after the restart the disk is sealed %v, holds %q", sealed, p)
	}
	if !r.started("vm") {
		t.Error("the guest was not started again")
	}
	op := r.lastOp("vm", "compute.instances.automaticRestart")
	if op == nil || str(op, "user") != "system" || op["error"] != nil || str(op, "status") != "DONE" {
		t.Errorf("the automaticRestart operation: %v", op)
	}
	if len(r.vms.adopted) != 1 {
		t.Errorf("Adopt asked for %q, want the one instance", r.vms.adopted)
	}

	// The key version disabled before the restart: TERMINATED, sealed.
	r.kms.disabled[hostKey+"/cryptoKeyVersions/1"] = true
	lines = r.restart()
	if st := r.status("vm"); st != stTerminated {
		t.Fatalf("with the key version disabled: %s, want TERMINATED (%q)", st, lines)
	}
	if _, sealed := r.vms.state(key); !sealed {
		t.Error("the disk of the terminated VM is not sealed")
	}
	if r.started("vm") {
		t.Error("the guest started without its disk's key")
	}
	op = r.lastOp("vm", "compute.instances.hostError")
	if op == nil || str(op, "user") != "system" || !strings.Contains(str(op, "statusMessage"), "DISABLED") {
		t.Errorf("the hostError operation: %v", op)
	}
	if got := strings.Join(lines, "\n"); !strings.Contains(got, "TERMINATED") || !strings.Contains(got, "DISABLED") {
		t.Errorf("up.log lines: %q", lines)
	}
	wantStatus(t, r.s, 400, "DISABLED", "POST", z+"instances/vm/start", nil)
	delete(r.kms.disabled, hostKey+"/cryptoKeyVersions/1")
	mustCall(t, r.s, "POST", z+"instances/vm/start", nil)
	if p, sealed := r.vms.state(key); sealed || p != "written before stop" {
		t.Errorf("started again: sealed %v, %q", sealed, p)
	}
}

// TestReopenEncryptedCSEK2572: a running VM that restarts automatically
// keeps its customer-supplied disk's data key (wrapped, in the state file
// only) and reopens it; with automaticRestart false none is kept, the VM
// is TERMINATED and startWithEncryptionKey starts it; a stopped VM keeps
// none.
func TestReopenEncryptedCSEK2572(t *testing.T) {
	r := newHostEventRig(t)
	z := "zones/us-central1-a/"
	raw := bytes.Repeat([]byte{3}, 32)
	ck := obj{"rawKey": base64.StdEncoding.EncodeToString(raw)}
	mustCall(t, r.s, "POST", z+"disks", obj{"name": "c", "sizeGb": "10", "diskEncryptionKey": ck})
	key := r.vms.diskKey(t, r.s, z+"disks/c")
	newVM(t, r.s, "us-central1-a", "vm", "n2-standard-2")
	mustCall(t, r.s, "POST", z+"instances/vm/attachDisk", obj{"source": z + "disks/c", "deviceName": "c", "diskEncryptionKey": ck})
	r.vms.put(key, "csek data")

	if _, ok := mustCall(t, r.s, "GET", z+"instances/vm", nil)[restartKeysKey]; ok {
		t.Error("the kept keys are in the instance's API answer")
	}
	b, err := os.ReadFile(r.state)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte(restartKeysKey)) || bytes.Contains(b, []byte(base64.StdEncoding.EncodeToString(raw))) {
		t.Error("the state file does not keep the wrapped data key, or keeps the customer's key")
	}
	lines := r.restart()
	if st := r.status("vm"); st != stRunning {
		t.Fatalf("after the restart: %s, want RUNNING (%q)", st, lines)
	}
	if p, sealed := r.vms.state(key); sealed || p != "csek data" {
		t.Errorf("after the restart the CSEK disk is sealed %v, holds %q", sealed, p)
	}

	// automaticRestart false: no key kept.
	mustCall(t, r.s, "POST", z+"instances/vm/setScheduling", obj{"automaticRestart": false, "onHostMaintenance": "MIGRATE"})
	lines = r.restart()
	if st := r.status("vm"); st != stTerminated {
		t.Fatalf("automaticRestart false: %s, want TERMINATED (%q)", st, lines)
	}
	if !strings.Contains(strings.Join(lines, "\n"), "startWithEncryptionKey") {
		t.Errorf("up.log lines: %q", lines)
	}
	if _, sealed := r.vms.state(key); !sealed {
		t.Error("the disk of the terminated VM is not sealed")
	}
	wantStatus(t, r.s, 400, "none was provided", "POST", z+"instances/vm/start", nil)
	mustCall(t, r.s, "POST", z+"instances/vm/startWithEncryptionKey",
		obj{"disks": []any{obj{"source": "projects/p/" + z + "disks/c", "diskEncryptionKey": ck}}})
	if p, _ := r.vms.state(key); p != "csek data" {
		t.Errorf("after startWithEncryptionKey: %q", p)
	}

	// Stopped by its user: no key kept, nothing reopened.
	mustCall(t, r.s, "POST", z+"instances/vm/setScheduling", obj{"automaticRestart": true, "onHostMaintenance": "MIGRATE"})
	mustCall(t, r.s, "POST", z+"instances/vm/stop", nil)
	r.s.mu.Lock()
	_, kept := r.s.res["projects/p/"+z+"instances/vm"][restartKeysKey]
	r.s.mu.Unlock()
	if kept {
		t.Error("a stopped instance keeps its customer-supplied keys")
	}
	r.restart()
	if st := r.status("vm"); st != stTerminated || r.started("vm") {
		t.Errorf("a stopped VM after the restart: %s, started %v", st, r.started("vm"))
	}
}

// TestReopenEncryptedAdoptAndSuspend2572: a guest that still runs with its
// disks open (a run killed while the node kept running) is taken back as
// it is, its key version's state aside; a SUSPENDED VM is restarted and
// suspended again.
func TestReopenEncryptedAdoptAndSuspend2572(t *testing.T) {
	r := newHostEventRig(t)
	z := "zones/us-central1-a/"
	mustCall(t, r.s, "POST", z+"disks", obj{"name": "data", "sizeGb": "10", "diskEncryptionKey": obj{"kmsKeyName": hostKey}})
	newVM(t, r.s, "us-central1-a", "vm", "n2-standard-2")
	mustCall(t, r.s, "POST", z+"instances/vm/attachDisk", obj{"source": z + "disks/data", "deviceName": "data"})

	r.vms.adopt = true
	r.kms.disabled[hostKey+"/cryptoKeyVersions/1"] = true
	r.s = r.server()
	lines := r.s.RecoverInstances(context.Background())
	r.waitAll()
	if st := r.status("vm"); st != stRunning || len(lines) != 1 || !strings.Contains(lines[0], "still runs") {
		t.Errorf("adopted: %s, %q", st, lines)
	}
	if r.lastOp("vm", "compute.instances.automaticRestart") != nil || r.lastOp("vm", "compute.instances.hostError") != nil {
		t.Error("an adopted instance had a host event")
	}
	delete(r.kms.disabled, hostKey+"/cryptoKeyVersions/1")
	r.vms.adopt = false

	mustCall(t, r.s, "POST", z+"instances/vm/suspend", nil)
	if st := r.status("vm"); st != stSuspended {
		t.Fatalf("suspend: %s", st)
	}
	r.vms.suspended = map[string]bool{}
	lines = r.restart()
	if st := r.status("vm"); st != stSuspended || !r.vms.suspended["vm"] || !r.started("vm") {
		t.Errorf("a suspended VM after the restart: %s, suspended again %v, started %v (%q)", st, r.vms.suspended["vm"], r.started("vm"), lines)
	}
}
