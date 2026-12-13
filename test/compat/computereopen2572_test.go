//go:build compat

package compat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/kms/apiv1/kmspb"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// Compute Engine's encrypted disks across the instance's stop and up
// (#2572). TestComputeReopenRestartSetup2572 runs alone just before CI's
// `stop`, and TestComputeReopenAcrossRestart2572 after each `up`, as the
// other restart probes (scripts/compat-shards.sh's computevms shard). The
// restart is a host event for the VMs that were running
// (internal/service/compute/hostevent.go, with Google's documentation):
//
//   - vm-a (automatic restart, the default) with a Cloud KMS disk and a
//     customer-supplied one is RUNNING again, restarted
//     (compute.instances.automaticRestart), and its guest reads what it
//     wrote to both before the stop;
//   - vm-b (scheduling.automaticRestart false) with a customer-supplied
//     disk is TERMINATED (compute.instances.hostError): no copy of its key
//     was kept, so start is refused and startWithEncryptionKey starts it;
//   - vm-c (automatic restart) whose Cloud KMS disk's key version was
//     scheduled for destruction before the stop is TERMINATED: start is
//     refused while the version is DESTROY_SCHEDULED and, restored, while
//     it is DISABLED, and the VM starts once it is ENABLED.
const (
	envComputeReopenProbe  = "CLOUDBURROW_TEST_COMPUTE_REOPEN_PROBE"
	envComputeReopenExpect = "CLOUDBURROW_TEST_COMPUTE_REOPEN_EXPECT"
)

// computeReopenProbe is what the setup leaves for the probe, in the file
// envComputeReopenProbe names. The SSH key and the customer-supplied key
// are the test's own, made by the setup.
type computeReopenProbe struct {
	Project string `json:"project"`
	Suffix  string `json:"suffix"`
	SSHSeed []byte `json:"sshSeed"`
	RawKey  string `json:"rawKey"`
	KeyC    string `json:"keyC"`
	Marker  string `json:"marker"`
}

func (p computeReopenProbe) name(what string) string { return "reopen-" + what + "-" + p.Suffix }

// TestComputeReopenRestartSetup2572 leaves vm-a, vm-b and vm-c running,
// each disk written from the guest, and vm-c's key version scheduled for
// destruction.
func TestComputeReopenRestartSetup2572(t *testing.T) {
	path := os.Getenv(envComputeReopenProbe)
	if path == "" {
		t.Skipf("%s is not set: CI runs this alone, just before stop", envComputeReopenProbe)
	}
	h := New(t)
	opts := computeOpts(t, h)
	if os.Getenv(EnvKMS) == "" {
		t.Skip("needs --services compute,kms")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	seed := make([]byte, ed25519.SeedSize)
	raw := make([]byte, 32)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	p := computeReopenProbe{Project: h.Project(), Suffix: fmt.Sprint(time.Now().UnixNano() % 1e6), SSHSeed: seed,
		RawKey: base64.StdEncoding.EncodeToString(raw)}
	p.Marker = "reopen-" + p.Suffix
	keysA, _ := diskKeys(t, h, p.name("ra"), encRegion)
	keysC, _ := diskKeys(t, h, p.name("rc"), encRegion)
	p.KeyC = keysC[encRegion]
	insts, err := computeapi.NewInstancesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	disks, err := computeapi.NewDisksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	wait := func(op *computeapi.Operation, err error) error {
		if err == nil {
			err = op.Wait(ctx)
		}
		return err
	}
	csek := func() *computepb.CustomerEncryptionKey {
		return &computepb.CustomerEncryptionKey{RawKey: proto.String(p.RawKey)}
	}
	cmek := func(k string) *computepb.CustomerEncryptionKey {
		return &computepb.CustomerEncryptionKey{KmsKeyName: proto.String(k)}
	}
	for _, d := range []struct {
		name string
		key  *computepb.CustomerEncryptionKey
	}{{p.name("a-cmek"), cmek(keysA[encRegion])}, {p.name("a-csek"), csek()}, {p.name("b-csek"), csek()}, {p.name("c-cmek"), cmek(p.KeyC)}} {
		if err := wait(disks.Insert(ctx, &computepb.InsertDiskRequest{Project: p.Project, Zone: encZone, DiskResource: &computepb.Disk{
			Name: proto.String(d.name), SizeGb: proto.Int64(10), DiskEncryptionKey: d.key}})); err != nil {
			t.Fatalf("disk %s: %v", d.name, err)
		}
	}
	sh := newVMShellWithKey(t, h.Endpoint(EnvCompute), p.Project, ed25519.NewKeyFromSeed(seed))
	// A Cloud KMS disk is attached without its key (nil), a
	// customer-supplied one with it.
	attached := func(disk, dev string, key *computepb.CustomerEncryptionKey) *computepb.AttachedDisk {
		return &computepb.AttachedDisk{Source: proto.String("zones/" + encZone + "/disks/" + disk), DeviceName: proto.String(dev),
			AutoDelete: proto.Bool(false), DiskEncryptionKey: key}
	}
	vms := map[string][]*computepb.AttachedDisk{
		"a": {attached(p.name("a-cmek"), "cmek", nil), attached(p.name("a-csek"), "csek", csek())},
		"b": {attached(p.name("b-csek"), "csek", csek())},
		"c": {attached(p.name("c-cmek"), "cmek", nil)},
	}
	// The three boot at once.
	var wg sync.WaitGroup
	errs := make(chan error, len(vms))
	for tag, ds := range vms {
		wg.Add(1)
		go func(tag string, ds []*computepb.AttachedDisk) {
			defer wg.Done()
			sched := &computepb.Scheduling{}
			if tag == "b" {
				sched.AutomaticRestart = proto.Bool(false)
			}
			name := p.name("vm-" + tag)
			err := wait(insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: p.Project, Zone: encZone, InstanceResource: &computepb.Instance{
				Name: proto.String(name), MachineType: proto.String("zones/" + encZone + "/machineTypes/n2-standard-2"),
				Disks: append([]*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
					InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}}, ds...),
				NetworkInterfaces: []*computepb.NetworkInterface{{Network: proto.String("global/networks/default")}},
				Scheduling:        sched,
				Metadata:          &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("ssh-keys"), Value: proto.String(sh.keyLine)}}},
			}}))
			if err == nil {
				for _, d := range ds {
					if out, werr := sh.run(encZone, name, "echo "+p.Marker+" | sudo tee /mnt/disks/"+d.GetDeviceName()+"/f.txt && sync"); werr != nil {
						err = fmt.Errorf("write %s: %v %s", d.GetDeviceName(), werr, out)
						break
					}
				}
			}
			if err != nil {
				errs <- fmt.Errorf("vm-%s: %w", tag, err)
			}
		}(tag, ds)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if t.Failed() {
		return
	}
	// vm-c's key version, scheduled for destruction while the VM runs:
	// "the disk is still accessible from the VM until the VM shuts down".
	kc := kmsClients(t, h)["grpc"]
	if _, err := kc.DestroyCryptoKeyVersion(ctx, &kmspb.DestroyCryptoKeyVersionRequest{Name: p.KeyC + "/cryptoKeyVersions/1"}); err != nil {
		t.Fatal(err)
	}
	if out, err := sh.run(encZone, p.name("vm-c"), "cat /mnt/disks/cmek/f.txt"); err != nil || strings.TrimSpace(out) != p.Marker {
		t.Errorf("vm-c with its key version scheduled for destruction reads %q, %v; want %q", out, err, p.Marker)
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestComputeReopenAcrossRestart2572: after stop and up in persistent mode,
// vm-a runs and reads both disks, vm-b and vm-c are TERMINATED, each by
// its host event's operation, and start as Google documents; the console
// shows the statuses and the disks' keys. In ephemeral mode the VMs are
// gone. With CLOUDBURROW_TEST_COMPUTE_REOPEN_EXPECT=crash, a developer's
// check that CI does not run (test/compat/README.md), the run was killed
// with kill -9 while the node kept running: every VM still runs, its
// disks open, with no host event.
//
// covers: compute.instances.get, compute.instances.start, compute.instances.startWithEncryptionKey, compute.zoneOperations.list
func TestComputeReopenAcrossRestart2572(t *testing.T) {
	expect := os.Getenv(envComputeReopenExpect)
	if expect == "" {
		t.Skipf("%s is not set: this runs only after CI restarts the instance", envComputeReopenExpect)
	}
	b, err := os.ReadFile(os.Getenv(envComputeReopenProbe))
	if err != nil {
		t.Fatalf("the probe TestComputeReopenRestartSetup2572 left: %v", err)
	}
	var p computeReopenProbe
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	h := New(t)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	insts, err := computeapi.NewInstancesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	get := func(tag string) (*computepb.Instance, error) {
		return insts.Get(ctx, &computepb.GetInstanceRequest{Project: p.Project, Zone: encZone, Instance: p.name("vm-" + tag)})
	}
	switch expect {
	case "absent":
		for _, tag := range []string{"a", "b", "c"} {
			if _, err := get(tag); computeCode(err) != http.StatusNotFound {
				t.Errorf("ephemeral mode after stop/up: vm-%s = %v; want 404", tag, err)
			}
		}
		return
	case "present", "crash":
	default:
		t.Fatalf("%s must be present, absent or crash, not %q", envComputeReopenExpect, expect)
	}
	if os.Getenv(EnvKMS) == "" {
		t.Skip("needs --services compute,kms")
	}
	disks, err := computeapi.NewDisksRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		c := context.Background()
		for _, tag := range []string{"a", "b", "c"} {
			if op, err := insts.Delete(c, &computepb.DeleteInstanceRequest{Project: p.Project, Zone: encZone, Instance: p.name("vm-" + tag)}); err == nil {
				_ = op.Wait(c)
			}
		}
		for _, d := range []string{"a-cmek", "a-csek", "b-csek", "c-cmek"} {
			if op, err := disks.Delete(c, &computepb.DeleteDiskRequest{Project: p.Project, Zone: encZone, Disk: p.name(d)}); err == nil {
				_ = op.Wait(c)
			}
		}
	})
	zops, err := computeapi.NewZoneOperationsRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	// hostEvent is the VM's latest operation of type opType, waited for
	// until it is DONE (the restarts run in the background after up).
	hostEvent := func(tag, opType string) *computepb.Operation {
		t.Helper()
		for {
			var found *computepb.Operation
			it := zops.List(ctx, &computepb.ListZoneOperationsRequest{Project: p.Project, Zone: encZone})
			for {
				op, err := it.Next()
				if err == iterator.Done {
					break
				}
				if err != nil {
					t.Fatalf("zoneOperations.list: %v", err)
				}
				if op.GetOperationType() == opType && strings.HasSuffix(op.GetTargetLink(), "/instances/"+p.name("vm-"+tag)) {
					found = op
				}
			}
			if found != nil && found.GetStatus() == computepb.Operation_DONE {
				return found
			}
			if ctx.Err() != nil {
				t.Fatalf("vm-%s: no %s operation done (%v)", tag, opType, found)
			}
			time.Sleep(3 * time.Second)
		}
	}
	sh := newVMShellWithKey(t, h.Endpoint(EnvCompute), p.Project, ed25519.NewKeyFromSeed(p.SSHSeed))
	read := func(tag, dev string) error {
		out, err := sh.run(encZone, p.name("vm-"+tag), "cat /mnt/disks/"+dev+"/f.txt")
		if err != nil {
			return fmt.Errorf("vm-%s reads %s: %v %s", tag, dev, err, out)
		}
		if got := strings.TrimSpace(out); got != p.Marker {
			return fmt.Errorf("vm-%s reads %q from %s, want %q, written before the stop", tag, got, dev, p.Marker)
		}
		return nil
	}

	if expect == "crash" {
		// The run was killed (kill -9) while the node and its VMs kept
		// running, then up again: no host event, every guest still runs
		// with its disks open, vm-c's too, whose key version is scheduled
		// for destruction ("the disk is still accessible from the VM until
		// the VM shuts down"). A developer's check (test/compat/README.md);
		// CI's restart probes stop the instance.
		for _, tag := range []string{"a", "b", "c"} {
			if vm, err := get(tag); err != nil || vm.GetStatus() != "RUNNING" {
				t.Errorf("vm-%s after the crash: %v %v; want RUNNING", tag, vm.GetStatus(), err)
			}
			for _, opType := range []string{"compute.instances.automaticRestart", "compute.instances.hostError"} {
				it := zops.List(ctx, &computepb.ListZoneOperationsRequest{Project: p.Project, Zone: encZone})
				for {
					op, err := it.Next()
					if err != nil {
						break
					}
					if op.GetOperationType() == opType && strings.HasSuffix(op.GetTargetLink(), "/instances/"+p.name("vm-"+tag)) {
						t.Errorf("vm-%s had a host event after the crash: %s", tag, opType)
					}
				}
			}
		}
		for _, r := range [][2]string{{"a", "cmek"}, {"a", "csek"}, {"b", "csek"}, {"c", "cmek"}} {
			if err := read(r[0], r[1]); err != nil {
				t.Error(err)
			}
		}
		return
	}

	// vm-a: restarted with both disks open again.
	if op := hostEvent("a", "compute.instances.automaticRestart"); op.GetError() != nil || op.GetUser() != "system" {
		t.Errorf("vm-a's automaticRestart: error %v, user %q; want none, system", op.GetError(), op.GetUser())
	}
	if vm, err := get("a"); err != nil || vm.GetStatus() != "RUNNING" {
		t.Fatalf("vm-a after the restart: %v %v; want RUNNING", vm.GetStatus(), err)
	}
	for _, dev := range []string{"cmek", "csek"} {
		if err := read("a", dev); err != nil {
			t.Error(err)
		}
	}

	// vm-b and vm-c: TERMINATED by a host error, their keys not at hand.
	for _, tag := range []string{"b", "c"} {
		op := hostEvent(tag, "compute.instances.hostError")
		if op.GetUser() != "system" || op.GetStatusMessage() == "" {
			t.Errorf("vm-%s's hostError: user %q, statusMessage %q", tag, op.GetUser(), op.GetStatusMessage())
		}
		if vm, err := get(tag); err != nil || vm.GetStatus() != "TERMINATED" {
			t.Errorf("vm-%s after the restart: %v %v; want TERMINATED", tag, vm.GetStatus(), err)
		}
	}
	start := func(tag string) error {
		op, err := insts.Start(ctx, &computepb.StartInstanceRequest{Project: p.Project, Zone: encZone, Instance: p.name("vm-" + tag)})
		if err == nil {
			err = op.Wait(ctx)
		}
		return err
	}
	if err := start("b"); computeCode(err) != http.StatusBadRequest {
		t.Errorf("start of vm-b without its customer-supplied key: %v, want 400", err)
	}
	kc := kmsClients(t, h)["grpc"]
	v1 := p.KeyC + "/cryptoKeyVersions/1"
	if err := start("c"); computeCode(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "Cloud KMS error") {
		t.Errorf("start of vm-c with its key version DESTROY_SCHEDULED: %v, want 400", err)
	}
	if _, err := kc.RestoreCryptoKeyVersion(ctx, &kmspb.RestoreCryptoKeyVersionRequest{Name: v1}); err != nil {
		t.Fatal(err)
	}
	if err := start("c"); computeCode(err) != http.StatusBadRequest {
		t.Errorf("start of vm-c with its key version DISABLED: %v, want 400", err)
	}
	if _, err := kc.UpdateCryptoKeyVersion(ctx, &kmspb.UpdateCryptoKeyVersionRequest{
		CryptoKeyVersion: &kmspb.CryptoKeyVersion{Name: v1, State: kmspb.CryptoKeyVersion_ENABLED},
		UpdateMask:       &fieldmaskpb.FieldMask{Paths: []string{"state"}}}); err != nil {
		t.Fatal(err)
	}
	// The two start at once.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		op, err := insts.StartWithEncryptionKey(ctx, &computepb.StartWithEncryptionKeyInstanceRequest{Project: p.Project, Zone: encZone, Instance: p.name("vm-b"),
			InstancesStartWithEncryptionKeyRequestResource: &computepb.InstancesStartWithEncryptionKeyRequest{Disks: []*computepb.CustomerEncryptionKeyProtectedDisk{{
				Source:            proto.String("projects/" + p.Project + "/zones/" + encZone + "/disks/" + p.name("b-csek")),
				DiskEncryptionKey: &computepb.CustomerEncryptionKey{RawKey: proto.String(p.RawKey)}}}}})
		if err == nil {
			err = op.Wait(ctx)
		}
		if err == nil {
			err = read("b", "csek")
		}
		errs[0] = err
	}()
	go func() {
		defer wg.Done()
		err := start("c")
		if err == nil {
			err = read("c", "cmek")
		}
		errs[1] = err
	}()
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("vm-%s started again: %v", []string{"b", "c"}[i], err)
		}
	}

	// The console: each VM's status, and the disks' keys.
	if os.Getenv(EnvConsole) == "" {
		t.Logf("%s is not set: the console is not read", EnvConsole)
		return
	}
	addr := consoleAddr(t, h)
	detail := func(provider string, path ...string) string {
		t.Helper()
		q := url.Values{"project": {p.Project}, "name": path}
		code, body := consoleDo(t, addr, http.MethodGet, "/api/detail/"+provider+"?"+q.Encode(), "")
		if code != http.StatusOK {
			t.Fatalf("the console's %s %v = %d: %s", provider, path, code, body)
		}
		return body
	}
	for _, tag := range []string{"a", "b", "c"} {
		if body := detail("compute-instances", encZone, p.name("vm-"+tag)); !strings.Contains(body, `"RUNNING"`) {
			t.Errorf("the console's vm-%s does not show RUNNING: %.400s", tag, body)
		}
	}
	for d, want := range map[string]string{"a-cmek": "Customer-managed (", "a-csek": "Customer-supplied (SHA-256 ", "c-cmek": "Customer-managed ("} {
		if body := detail("compute-disks", encZone, p.name(d)); !strings.Contains(body, want) || !strings.Contains(body, p.name("vm-"+d[:1])) {
			t.Errorf("the console's disk %s does not show %q in use by its VM: %.400s", d, want, body)
		}
	}
}
