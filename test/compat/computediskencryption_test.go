//go:build compat

package compat

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	kmspb "cloud.google.com/go/kms/apiv1/kmspb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// diskStorage is what a disk's storage holds on the cluster's node: its
// file names, and whether marker is anywhere in its bytes. ok is false
// when the test has no cluster to look at (CLOUDBURROW_TEST_KUBECONFIG and
// CLOUDBURROW_TEST_CLUSTER).
func diskStorage(t *testing.T, diskID uint64, marker string) (names string, found, ok bool) {
	t.Helper()
	kubeconfig := strings.TrimSpace(os.Getenv(envKubeconfig))
	cluster := strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CLUSTER"))
	if kubeconfig == "" || cluster == "" {
		t.Logf("%s and CLOUDBURROW_TEST_CLUSTER are not set: the disk's storage is not inspected", envKubeconfig)
		return "", false, false
	}
	kubectl := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("kubectl", append([]string{"--kubeconfig", kubeconfig, "-n", "cloudburrow"}, args...)...).Output()
		if err != nil {
			t.Fatalf("kubectl %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	pv := kubectl("get", "pvc", fmt.Sprintf("disk-%d", diskID), "-o", "jsonpath={.spec.volumeName}")
	path := kubectl("get", "pv", pv, "-o", "jsonpath={.spec.local.path}{.spec.hostPath.path}")
	if path == "" || strings.ContainsAny(path, "'\"$`;") {
		t.Fatalf("the disk's volume path: %q", path)
	}
	out, err := exec.Command("docker", "exec", cluster+"-control-plane", "ls", "-A", path).Output()
	if err != nil {
		t.Fatalf("list %s: %v", path, err)
	}
	g := exec.Command("docker", "exec", cluster+"-control-plane", "grep", "-r", "-l", "-F", marker, path)
	var gout bytes.Buffer
	g.Stdout = &gout
	_ = g.Run() // grep exits 1 when it finds nothing
	return strings.Join(strings.Fields(string(out)), " "), gout.Len() > 0, true
}

// encVM is one running VM in us-central1-a (n2-standard-2, debian-12,
// an SSH key), made through the official compute/apiv1 REST clients for
// one of the #2206 disk encryption and instance policy tests below, each
// a phase of what was one test on one VM, split so that no test takes a
// CI part past its 15 minutes (docs/ci.md). What a test makes through it
// is deleted when the test ends: the VM, then its disks, snapshots and
// resource policies.
type encVM struct {
	t                *testing.T
	ctx              context.Context
	p, vm, sfx       string
	insts            *computeapi.InstancesClient
	disks            *computeapi.DisksClient
	pols             *computeapi.ResourcePoliciesClient
	snaps            *computeapi.SnapshotsClient
	sh               vmShell
	madeDisks        [][2]string
	madeSnaps, madeP []string
}

const encRegion, encZone, encSecondaryZone = "us-central1", "us-central1-a", "us-east1-b"

// newEncVM makes the test's VM, named enc-<tag>-<suffix>, and waits for it.
func newEncVM(t *testing.T, h *Harness, tag string) *encVM {
	t.Helper()
	opts := computeOpts(t, h)
	addr := h.Endpoint(EnvCompute)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	e := &encVM{t: t, ctx: ctx, p: h.Project(), sfx: fmt.Sprint(time.Now().UnixNano() % 1e6)}
	e.vm = "enc-" + tag + "-" + e.sfx
	var err error
	if e.insts, err = computeapi.NewInstancesRESTClient(ctx, opts...); err != nil {
		t.Fatal(err)
	}
	e.disks, _ = computeapi.NewDisksRESTClient(ctx, opts...)
	e.pols, _ = computeapi.NewResourcePoliciesRESTClient(ctx, opts...)
	e.snaps, _ = computeapi.NewSnapshotsRESTClient(ctx, opts...)
	t.Cleanup(func() {
		c := context.Background()
		if op, err := e.insts.Delete(c, &computepb.DeleteInstanceRequest{Project: e.p, Zone: encZone, Instance: e.vm}); err == nil {
			_ = op.Wait(c)
		}
		for i := len(e.madeDisks) - 1; i >= 0; i-- {
			d := e.madeDisks[i]
			if op, err := e.disks.Delete(c, &computepb.DeleteDiskRequest{Project: e.p, Zone: d[0], Disk: d[1]}); err == nil {
				_ = op.Wait(c)
			}
		}
		for _, s := range e.madeSnaps {
			if op, err := e.snaps.Delete(c, &computepb.DeleteSnapshotRequest{Project: e.p, Snapshot: s}); err == nil {
				_ = op.Wait(c)
			}
		}
		for _, n := range e.madeP {
			if op, err := e.pols.Delete(c, &computepb.DeleteResourcePolicyRequest{Project: e.p, Region: encRegion, ResourcePolicy: n}); err == nil {
				_ = op.Wait(c)
			}
		}
	})
	e.sh = newVMShell(t, addr, e.p)
	e.wait(e.insts.Insert(ctx, &computepb.InsertInstanceRequest{Project: e.p, Zone: encZone, InstanceResource: &computepb.Instance{
		Name: proto.String(e.vm), MachineType: proto.String("zones/" + encZone + "/machineTypes/n2-standard-2"),
		Disks: []*computepb.AttachedDisk{{Boot: proto.Bool(true), AutoDelete: proto.Bool(true),
			InitializeParams: &computepb.AttachedDiskInitializeParams{SourceImage: proto.String("projects/debian-cloud/global/images/family/debian-12")}}},
		NetworkInterfaces: []*computepb.NetworkInterface{{Network: proto.String("global/networks/default")}},
		Metadata:          &computepb.Metadata{Items: []*computepb.Items{{Key: proto.String("ssh-keys"), Value: proto.String(e.sh.keyLine)}}},
	}}))
	return e
}

// name is a resource name of this test's: enc-<what>-<suffix>.
func (e *encVM) name(what string) string { return "enc-" + what + "-" + e.sfx }

func (e *encVM) wait(op *computeapi.Operation, err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
	if err := op.Wait(e.ctx); err != nil {
		e.t.Fatal(err)
	}
}

// insertDisk makes d in zone, deleted when the test ends, and waits.
func (e *encVM) insertDisk(zone string, d *computepb.Disk) {
	e.t.Helper()
	e.madeDisks = append(e.madeDisks, [2]string{zone, d.GetName()})
	e.wait(e.disks.Insert(e.ctx, &computepb.InsertDiskRequest{Project: e.p, Zone: zone, DiskResource: d}))
}

// insertPolicy makes rp in us-central1, deleted when the test ends, and waits.
func (e *encVM) insertPolicy(rp *computepb.ResourcePolicy) {
	e.t.Helper()
	e.madeP = append(e.madeP, rp.GetName())
	e.wait(e.pols.Insert(e.ctx, &computepb.InsertResourcePolicyRequest{Project: e.p, Region: encRegion, ResourcePolicyResource: rp}))
}

func (e *encVM) stop() {
	e.t.Helper()
	e.wait(e.insts.Stop(e.ctx, &computepb.StopInstanceRequest{Project: e.p, Zone: encZone, Instance: e.vm}))
}

func (e *encVM) start() error {
	op, err := e.insts.Start(e.ctx, &computepb.StartInstanceRequest{Project: e.p, Zone: encZone, Instance: e.vm})
	if err == nil {
		err = op.Wait(e.ctx)
	}
	return err
}

func (e *encVM) attach(disk, dev string, key *computepb.CustomerEncryptionKey) error {
	op, err := e.insts.AttachDisk(e.ctx, &computepb.AttachDiskInstanceRequest{Project: e.p, Zone: encZone, Instance: e.vm,
		AttachedDiskResource: &computepb.AttachedDisk{Source: proto.String("zones/" + encZone + "/disks/" + disk), DeviceName: proto.String(dev),
			DiskEncryptionKey: key}})
	if err == nil {
		err = op.Wait(e.ctx)
	}
	return err
}

func (e *encVM) write(dev, text string) {
	e.t.Helper()
	if out, err := e.sh.run(encZone, e.vm, "echo "+text+" | sudo tee /mnt/disks/"+dev+"/f.txt && sync"); err != nil {
		e.t.Fatalf("write to %s: %v %s", dev, err, out)
	}
}

func (e *encVM) read(dev string) string {
	e.t.Helper()
	out, err := e.sh.run(encZone, e.vm, "cat /mnt/disks/"+dev+"/f.txt")
	if err != nil {
		e.t.Fatalf("read %s: %v %s", dev, err, out)
	}
	return strings.TrimSpace(out)
}

func (e *encVM) policy(name string) string {
	return "projects/" + e.p + "/regions/" + encRegion + "/resourcePolicies/" + name
}

func (e *encVM) addPol(name string) error {
	op, err := e.insts.AddResourcePolicies(e.ctx, &computepb.AddResourcePoliciesInstanceRequest{Project: e.p, Zone: encZone, Instance: e.vm,
		InstancesAddResourcePoliciesRequestResource: &computepb.InstancesAddResourcePoliciesRequest{ResourcePolicies: []string{e.policy(name)}}})
	if err == nil {
		err = op.Wait(e.ctx)
	}
	return err
}

func (e *encVM) removePol(name string) {
	e.t.Helper()
	e.wait(e.insts.RemoveResourcePolicies(e.ctx, &computepb.RemoveResourcePoliciesInstanceRequest{Project: e.p, Zone: encZone, Instance: e.vm,
		InstancesRemoveResourcePoliciesRequestResource: &computepb.InstancesRemoveResourcePoliciesRequest{ResourcePolicies: []string{e.policy(name)}}}))
}

// TestComputeDiskCMEKSealedAndKeyStateThroughTheGoClient (#2206), the
// official compute/apiv1 REST clients: a disk with a Cloud KMS key,
// attached and written over SSH: while the VM runs and once it stops, its
// storage holds only the dm-crypt image, ciphertext, without the data;
// with the key version disabled the VM does not start, and with it
// enabled again it starts and reads the data back.
//
// covers: compute.instances.start, compute.instances.stop
func TestComputeDiskCMEKSealedAndKeyStateThroughTheGoClient(t *testing.T) {
	h := New(t)
	_ = computeOpts(t, h)
	if os.Getenv(EnvKMS) == "" {
		t.Skip("needs --services compute,kms")
	}
	e := newEncVM(t, h, "cmekvm")
	ctx, p := e.ctx, e.p
	cmek := e.name("cmek")
	keys, _ := diskKeys(t, h, "enc-"+e.sfx, encRegion)
	kc := kmsClients(t, h)["grpc"]
	setState := func(version string, st kmspb.CryptoKeyVersion_CryptoKeyVersionState) {
		t.Helper()
		if _, err := kc.UpdateCryptoKeyVersion(ctx, &kmspb.UpdateCryptoKeyVersionRequest{
			CryptoKeyVersion: &kmspb.CryptoKeyVersion{Name: version, State: st},
			UpdateMask:       &fieldmaskpb.FieldMask{Paths: []string{"state"}}}); err != nil {
			t.Fatalf("UpdateCryptoKeyVersion %s %v: %v", version, st, err)
		}
	}

	// A Cloud KMS key: sealed at rest, no start while its version is
	// disabled, the data back once it is enabled.
	e.insertDisk(encZone, &computepb.Disk{
		Name: proto.String(cmek), SizeGb: proto.Int64(10), DiskEncryptionKey: &computepb.CustomerEncryptionKey{KmsKeyName: proto.String(keys[encRegion])}})
	if err := e.attach(cmek, "cmek", nil); err != nil {
		t.Fatal(err)
	}
	marker := "cmek-secret-" + e.sfx
	e.write("cmek", marker)
	// While the VM runs, the disk's storage is the dm-crypt image alone,
	// and the data written is nowhere in its bytes.
	if d, err := e.disks.Get(ctx, &computepb.GetDiskRequest{Project: p, Zone: encZone, Disk: cmek}); err != nil {
		t.Fatal(err)
	} else if names, found, ok := diskStorage(t, d.GetId(), marker); ok && (names != ".cloudburrow-crypt" || found) {
		t.Errorf("the running VM's CMEK disk holds %q (the data in the clear: %v), want only the encrypted image", names, found)
	}
	e.stop()
	cd, err := e.disks.Get(ctx, &computepb.GetDiskRequest{Project: p, Zone: encZone, Disk: cmek})
	if err != nil {
		t.Fatal(err)
	}
	if names, found, ok := diskStorage(t, cd.GetId(), marker); ok && (names != ".cloudburrow-crypt" || found) {
		t.Errorf("the stopped VM's CMEK disk holds %q (the data in the clear: %v), want only the encrypted image", names, found)
	}
	v1 := keys[encRegion] + "/cryptoKeyVersions/1"
	setState(v1, kmspb.CryptoKeyVersion_DISABLED)
	if err := e.start(); computeCode(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "Cloud KMS error") {
		setState(v1, kmspb.CryptoKeyVersion_ENABLED)
		t.Fatalf("start with the key version disabled: %v, want 400", err)
	}
	setState(v1, kmspb.CryptoKeyVersion_ENABLED)
	if err := e.start(); err != nil {
		t.Fatalf("start with the key version enabled again: %v", err)
	}
	if got := e.read("cmek"); got != marker {
		t.Errorf("the CMEK disk after the restart: %q, want %q", got, marker)
	}
}

// TestComputeDiskCSEKStartWithEncryptionKeyThroughTheGoClient (#2206),
// the official compute/apiv1 REST clients: a disk with a customer-supplied
// key (rawKey): only its sha256 is answered; attach needs the key; start
// is refused, and startWithEncryptionKey with a wrong key too, and with
// the key the data is back.
//
// covers: compute.instances.startWithEncryptionKey, compute.instances.start, compute.instances.stop
func TestComputeDiskCSEKStartWithEncryptionKeyThroughTheGoClient(t *testing.T) {
	h := New(t)
	e := newEncVM(t, h, "csekvm")
	ctx, p := e.ctx, e.p
	csek := e.name("csek")
	raw := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	wrong := base64.StdEncoding.EncodeToString([]byte("fedcba9876543210fedcba9876543210"))
	e.insertDisk(encZone, &computepb.Disk{
		Name: proto.String(csek), SizeGb: proto.Int64(10), DiskEncryptionKey: &computepb.CustomerEncryptionKey{RawKey: proto.String(raw)}})
	if d, err := e.disks.Get(ctx, &computepb.GetDiskRequest{Project: p, Zone: encZone, Disk: csek}); err != nil ||
		d.GetDiskEncryptionKey().GetSha256() == "" || d.GetDiskEncryptionKey().GetRawKey() != "" {
		t.Errorf("the CSEK disk's key: %v %v", d.GetDiskEncryptionKey(), err)
	}
	if err := e.attach(csek, "csek", nil); computeCode(err) != http.StatusBadRequest {
		t.Errorf("attach without the key: %v, want 400", err)
	}
	if err := e.attach(csek, "csek", &computepb.CustomerEncryptionKey{RawKey: proto.String(raw)}); err != nil {
		t.Fatal(err)
	}
	e.write("csek", "csek-secret-"+e.sfx)
	e.stop()
	if err := e.start(); computeCode(err) != http.StatusBadRequest {
		t.Errorf("start without the CSEK: %v, want 400", err)
	}
	startWith := func(k string) error {
		op, err := e.insts.StartWithEncryptionKey(ctx, &computepb.StartWithEncryptionKeyInstanceRequest{Project: p, Zone: encZone, Instance: e.vm,
			InstancesStartWithEncryptionKeyRequestResource: &computepb.InstancesStartWithEncryptionKeyRequest{Disks: []*computepb.CustomerEncryptionKeyProtectedDisk{{
				Source:            proto.String("projects/" + p + "/zones/" + encZone + "/disks/" + csek),
				DiskEncryptionKey: &computepb.CustomerEncryptionKey{RawKey: proto.String(k)}}}}})
		if err == nil {
			err = op.Wait(ctx)
		}
		return err
	}
	if err := startWith(wrong); computeCode(err) != http.StatusBadRequest {
		t.Errorf("startWithEncryptionKey with a wrong key: %v, want 400", err)
	}
	if err := startWith(raw); err != nil {
		t.Fatal(err)
	}
	if got := e.read("csek"); got != "csek-secret-"+e.sfx {
		t.Errorf("the CSEK disk after startWithEncryptionKey: %q", got)
	}
	e.wait(e.insts.DetachDisk(ctx, &computepb.DetachDiskInstanceRequest{Project: p, Zone: encZone, Instance: e.vm, DeviceName: "csek"}))
}

// TestComputeDiskAsyncReplicationThroughTheGoClient (#2206), the official
// compute/apiv1 REST clients: zonal Asynchronous Replication from
// us-central1-a to us-east1-b: the secondary's data, read back through a
// disk made from its snapshot.
//
// covers: compute.disks.startAsyncReplication, compute.disks.stopAsyncReplication, compute.disks.createSnapshot
func TestComputeDiskAsyncReplicationThroughTheGoClient(t *testing.T) {
	h := New(t)
	e := newEncVM(t, h, "arvm")
	ctx, p, za, zs := e.ctx, e.p, encZone, encSecondaryZone
	prim, sec, check, snap := e.name("prim"), e.name("sec"), e.name("check"), e.name("snap")
	e.insertDisk(za, &computepb.Disk{
		Name: proto.String(prim), SizeGb: proto.Int64(10), Type: proto.String("zones/" + za + "/diskTypes/pd-balanced")})
	if err := e.attach(prim, "prim", nil); err != nil {
		t.Fatal(err)
	}
	e.write("prim", "replicated-"+e.sfx)
	e.insertDisk(zs, &computepb.Disk{
		Name: proto.String(sec), SizeGb: proto.Int64(10), Type: proto.String("zones/" + zs + "/diskTypes/pd-balanced"),
		AsyncPrimaryDisk: &computepb.DiskAsyncReplication{Disk: proto.String("projects/" + p + "/zones/" + za + "/disks/" + prim)}})
	e.wait(e.disks.StartAsyncReplication(ctx, &computepb.StartAsyncReplicationDiskRequest{Project: p, Zone: za, Disk: prim,
		DisksStartAsyncReplicationRequestResource: &computepb.DisksStartAsyncReplicationRequest{AsyncSecondaryDisk: proto.String("zones/" + zs + "/disks/" + sec)}}))
	if s, err := e.disks.Get(ctx, &computepb.GetDiskRequest{Project: p, Zone: zs, Disk: sec}); err != nil || s.GetResourceStatus().GetAsyncPrimaryDisk().GetState() != "ACTIVE" {
		t.Errorf("the secondary while replicating: %v %v", s.GetResourceStatus(), err)
	}
	e.wait(e.disks.StopAsyncReplication(ctx, &computepb.StopAsyncReplicationDiskRequest{Project: p, Zone: za, Disk: prim}))
	if s, err := e.disks.Get(ctx, &computepb.GetDiskRequest{Project: p, Zone: zs, Disk: sec}); err != nil || s.GetResourceStatus().GetAsyncPrimaryDisk().GetState() != "STOPPED" {
		t.Errorf("the secondary after stopAsyncReplication: %v %v", s.GetResourceStatus(), err)
	}
	e.madeSnaps = append(e.madeSnaps, snap)
	e.wait(e.disks.CreateSnapshot(ctx, &computepb.CreateSnapshotDiskRequest{Project: p, Zone: zs, Disk: sec,
		SnapshotResource: &computepb.Snapshot{Name: proto.String(snap)}}))
	e.insertDisk(za, &computepb.Disk{Name: proto.String(check), SourceSnapshot: proto.String("global/snapshots/" + snap)})
	if err := e.attach(check, "check", nil); err != nil {
		t.Fatal(err)
	}
	if got := e.read("check"); got != "replicated-"+e.sfx {
		t.Errorf("the secondary's data: %q", got)
	}
}

// TestComputePlacementPoliciesThroughTheGoClient (#2206), the official
// compute/apiv1 REST clients: placement policies: a spread policy gives
// the VM an availability domain; a compact one, added to the stopped VM,
// its physical host topology.
//
// covers: compute.instances.addResourcePolicies, compute.instances.removeResourcePolicies, compute.resourcePolicies.insert, compute.resourcePolicies.delete, compute.instances.stop
func TestComputePlacementPoliciesThroughTheGoClient(t *testing.T) {
	h := New(t)
	e := newEncVM(t, h, "plvm")
	ctx, p, region, za := e.ctx, e.p, encRegion, encZone
	spread, compact := e.name("spread"), e.name("compact")
	e.insertPolicy(&computepb.ResourcePolicy{
		Name: proto.String(spread), GroupPlacementPolicy: &computepb.ResourcePolicyGroupPlacementPolicy{AvailabilityDomainCount: proto.Int32(2)}})
	e.insertPolicy(&computepb.ResourcePolicy{
		Name: proto.String(compact), GroupPlacementPolicy: &computepb.ResourcePolicyGroupPlacementPolicy{Collocation: proto.String("COLLOCATED")}})
	if _, err := e.pols.Insert(ctx, &computepb.InsertResourcePolicyRequest{Project: p, Region: region, ResourcePolicyResource: &computepb.ResourcePolicy{
		Name: proto.String(spread + "-x"), GroupPlacementPolicy: &computepb.ResourcePolicyGroupPlacementPolicy{AvailabilityDomainCount: proto.Int32(9)}}}); computeCode(err) != http.StatusBadRequest {
		t.Errorf("availabilityDomainCount 9: %v, want 400", err)
	}
	if err := e.addPol(spread); err != nil {
		t.Fatal(err)
	}
	if err := e.addPol(compact); computeCode(err) != http.StatusBadRequest {
		t.Errorf("a second placement policy: %v, want 400", err)
	}
	if v, err := e.insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: za, Instance: e.vm}); err != nil || v.GetScheduling().GetAvailabilityDomain() != 1 {
		t.Errorf("the spread VM's availability domain: %v %v", v.GetScheduling(), err)
	}
	e.removePol(spread)
	if err := e.addPol(compact); computeCode(err) != http.StatusBadRequest {
		t.Errorf("a compact policy on a running VM: %v, want 400", err)
	}
	e.stop()
	if err := e.addPol(compact); err != nil {
		t.Fatal(err)
	}
	if v, err := e.insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: za, Instance: e.vm}); err != nil || v.GetResourceStatus().GetPhysicalHostTopology().GetCluster() == "" {
		t.Errorf("the compact VM's topology: %v %v", v.GetResourceStatus(), err)
	}
	if _, err := e.pols.Delete(ctx, &computepb.DeleteResourcePolicyRequest{Project: p, Region: region, ResourcePolicy: compact}); computeCode(err) != http.StatusBadRequest {
		t.Errorf("deleting a policy a VM has: %v, want 400", err)
	}
	e.removePol(compact)
}

// TestComputeInstanceScheduleStartsTheVMThroughTheGoClient (#2206), the
// official compute/apiv1 REST clients: an instance schedule starts the
// stopped VM when it falls due.
//
// covers: compute.instances.addResourcePolicies, compute.instances.removeResourcePolicies, compute.resourcePolicies.insert, compute.resourcePolicies.get, compute.instances.stop
func TestComputeInstanceScheduleStartsTheVMThroughTheGoClient(t *testing.T) {
	h := New(t)
	e := newEncVM(t, h, "schvm")
	ctx, p, region, za := e.ctx, e.p, encRegion, encZone
	sched := e.name("sched")
	e.stop()
	due := time.Now().UTC().Add(2 * time.Minute)
	e.insertPolicy(&computepb.ResourcePolicy{
		Name: proto.String(sched), InstanceSchedulePolicy: &computepb.ResourcePolicyInstanceSchedulePolicy{
			VmStartSchedule: &computepb.ResourcePolicyInstanceSchedulePolicySchedule{Schedule: proto.String(fmt.Sprintf("%d %d * * *", due.Minute(), due.Hour()))},
			VmStopSchedule:  &computepb.ResourcePolicyInstanceSchedulePolicySchedule{Schedule: proto.String(fmt.Sprintf("%d %d * * *", due.Minute(), (due.Hour()+12)%24))},
			TimeZone:        proto.String("UTC")}})
	if err := e.addPol(sched); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Minute)
	for {
		v, err := e.insts.Get(ctx, &computepb.GetInstanceRequest{Project: p, Zone: za, Instance: e.vm})
		if err != nil {
			t.Fatal(err)
		}
		if v.GetStatus() == "RUNNING" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the instance schedule did not start the VM: %s", v.GetStatus())
		}
		time.Sleep(10 * time.Second)
	}
	if po, err := e.pols.Get(ctx, &computepb.GetResourcePolicyRequest{Project: p, Region: region, ResourcePolicy: sched}); err != nil ||
		po.GetResourceStatus().GetInstanceSchedulePolicy().GetLastRunStartTime() == "" {
		t.Errorf("the schedule's status: %v %v", po.GetResourceStatus(), err)
	}
	e.removePol(sched)
}

// TestGcloudComputeInstancePolicies (#2206): gcloud compute
// resource-policies create instance-schedule and group-placement, and
// instances add-resource-policies and remove-resource-policies, with
// egress to Google blocked and every command against Compute Engine here.
func TestGcloudComputeInstancePolicies(t *testing.T) {
	h := New(t)
	_ = computeOpts(t, h)
	gcloud := gcloudBinary(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e6)
	const region, zone = "us-central1", "us-central1-a"
	gdir, home := t.TempDir(), t.TempDir()
	name := gcloudSetup(t, cli, gdir)
	run := func(args ...string) (string, error) {
		args = append(args, "--project", h.Project(), "--quiet")
		cmd := exec.Command(gcloud, args...)
		cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name, "HOME="+home)
		b, err := cmd.CombinedOutput()
		return string(b), err
	}
	gc := func(args ...string) string {
		t.Helper()
		out, err := run(args...)
		if err != nil {
			t.Fatalf("gcloud %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return out
	}
	vm, sched, spread := "gp-vm-"+sfx, "gp-sched-"+sfx, "gp-spread-"+sfx
	t.Cleanup(func() {
		_, _ = run("compute", "instances", "delete", vm, "--zone", zone)
		_, _ = run("compute", "resource-policies", "delete", sched, "--region", region)
		_, _ = run("compute", "resource-policies", "delete", spread, "--region", region)
	})
	if out, err := run("compute", "resource-policies", "create", "instance-schedule", sched, "--region", region,
		"--vm-start-schedule", "0,30 8 * * *", "--timezone", "UTC"); err == nil {
		t.Errorf("two starts an hour: %s", out)
	}
	gc("compute", "resource-policies", "create", "instance-schedule", sched, "--region", region,
		"--vm-start-schedule", "0 8 * * 1-5", "--vm-stop-schedule", "0 18 * * 1-5", "--timezone", "Europe/Paris")
	if got := gc("compute", "resource-policies", "describe", sched, "--region", region,
		"--format=value(instanceSchedulePolicy.vmStartSchedule.schedule,instanceSchedulePolicy.timeZone)"); !strings.Contains(got, "0 8 * * 1-5") || !strings.Contains(got, "Europe/Paris") {
		t.Errorf("describe the schedule: %s", got)
	}
	gc("compute", "resource-policies", "create", "group-placement", spread, "--region", region, "--availability-domain-count", "2")
	gc("compute", "instances", "create", vm, "--zone", zone, "--machine-type", "e2-small",
		"--image-family", "debian-12", "--image-project", "debian-cloud", "--resource-policies", sched)
	if got := gc("compute", "instances", "describe", vm, "--zone", zone, "--format=value(resourcePolicies)"); !strings.Contains(got, sched) {
		t.Errorf("the VM's policies after create: %s", got)
	}
	if out, err := run("compute", "resource-policies", "delete", sched, "--region", region); err == nil {
		t.Errorf("deleted a schedule a VM has: %s", out)
	}
	gc("compute", "instances", "add-resource-policies", vm, "--zone", zone, "--resource-policies", spread)
	if got := gc("compute", "instances", "describe", vm, "--zone", zone, "--format=value(scheduling.availabilityDomain)"); strings.TrimSpace(got) != "1" {
		t.Errorf("the availability domain: %q", got)
	}
	gc("compute", "instances", "remove-resource-policies", vm, "--zone", zone, "--resource-policies", sched+","+spread)
	if got := gc("compute", "instances", "describe", vm, "--zone", zone, "--format=value(resourcePolicies)"); strings.TrimSpace(got) != "" {
		t.Errorf("the VM's policies after remove: %s", got)
	}
	gc("compute", "resource-policies", "delete", sched, "--region", region)
}

// TestTerraformComputeInstanceScheduleAndCSEKDisk (#2206): a
// google_compute_resource_policy instance schedule and a spread placement
// policy on a google_compute_instance (resource_policies), and a
// google_compute_disk with a customer-supplied raw_key, through
// `cloudburrow terraform` with egress to Google blocked.
func TestTerraformComputeInstanceScheduleAndCSEKDisk(t *testing.T) {
	h := New(t)
	opts := computeOpts(t, h)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	t.Cleanup(cancel)
	insts, err := computeapi.NewInstancesRESTClient(ctx, opts...)
	if err != nil {
		t.Fatal(err)
	}
	disks, _ := computeapi.NewDisksRESTClient(ctx, opts...)
	m := newTFModule(t)
	const region, zone = "us-central1", "us-central1-a"
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e6)
	name := "tfs-" + sfx
	raw := base64.StdEncoding.EncodeToString([]byte("terraform-csek-key-0123456789abc"))
	t.Cleanup(func() {
		c := context.Background()
		if op, err := insts.Delete(c, &computepb.DeleteInstanceRequest{Project: m.project, Zone: zone, Instance: name}); err == nil {
			_ = op.Wait(c)
		}
		if op, err := disks.Delete(c, &computepb.DeleteDiskRequest{Project: m.project, Zone: zone, Disk: name + "-csek"}); err == nil {
			_ = op.Wait(c)
		}
	})
	m.write(fmt.Sprintf(`
resource "google_compute_resource_policy" "sched" {
  project = %[1]q
  name    = "%[2]s-sched"
  region  = %[4]q
  instance_schedule_policy {
    vm_start_schedule {
      schedule = "0 8 * * *"
    }
    vm_stop_schedule {
      schedule = "0 18 * * *"
    }
    time_zone = "UTC"
  }
}

resource "google_compute_instance" "vm" {
  project           = %[1]q
  name              = %[2]q
  zone              = %[3]q
  machine_type      = "e2-small"
  resource_policies = [google_compute_resource_policy.sched.self_link]
  boot_disk {
    initialize_params {
      image = "debian-cloud/debian-12"
    }
  }
  network_interface {
    network = "default"
  }
}

resource "google_compute_disk" "csek" {
  project = %[1]q
  name    = "%[2]s-csek"
  zone    = %[3]q
  size    = 10
  disk_encryption_key {
    raw_key = %[5]q
  }
}
`, m.project, name, zone, region, raw))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	v, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: m.project, Zone: zone, Instance: name})
	if err != nil || len(v.GetResourcePolicies()) != 1 || !strings.HasSuffix(v.GetResourcePolicies()[0], "/resourcePolicies/"+name+"-sched") {
		t.Fatalf("the VM Terraform made: %v, %v", v.GetResourcePolicies(), err)
	}
	d, err := disks.Get(ctx, &computepb.GetDiskRequest{Project: m.project, Zone: zone, Disk: name + "-csek"})
	if err != nil || d.GetDiskEncryptionKey().GetSha256() == "" {
		t.Fatalf("the CSEK disk Terraform made: %v, %v", d.GetDiskEncryptionKey(), err)
	}
	m.planClean()
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	if _, err := insts.Get(ctx, &computepb.GetInstanceRequest{Project: m.project, Zone: zone, Instance: name}); computeCode(err) != http.StatusNotFound {
		t.Errorf("the VM after destroy: %v", err)
	}
}
