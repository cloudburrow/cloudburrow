//go:build compat

package compat

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strings"
	"testing"

	computeapi "cloud.google.com/go/compute/apiv1"
	"cloud.google.com/go/compute/apiv1/computepb"
	"google.golang.org/protobuf/proto"
)

var computeClaimDirRE = regexp.MustCompile(`^pvc-[A-Za-z0-9_.-]+$`)

// computeClaimDir is the base name of the claim's directory on the node
// (local-path's pvc-<uid>_<namespace>_<claim>), which names the image of
// an encrypted disk or snapshot stored in it, as the kernel's loop devices
// name their backing files (#2536). The test skips without the cluster.
func computeClaimDir(t *testing.T, claim string) string {
	t.Helper()
	kubeconfig := strings.TrimSpace(os.Getenv(envKubeconfig))
	if kubeconfig == "" || strings.TrimSpace(os.Getenv("CLOUDBURROW_TEST_CLUSTER")) == "" {
		t.Skipf("%s and CLOUDBURROW_TEST_CLUSTER are required to look at the Docker VM's loop devices", envKubeconfig)
	}
	kubectl := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("kubectl", append([]string{"--kubeconfig", kubeconfig, "-n", "cloudburrow"}, args...)...).Output()
		if err != nil {
			t.Fatalf("kubectl %v: %v", args, err)
		}
		return strings.TrimSpace(string(out))
	}
	pv := kubectl("get", "pvc", claim, "-o", "jsonpath={.spec.volumeName}")
	if pv == "" {
		t.Fatalf("the claim %s is not bound", claim)
	}
	dir := path.Base(kubectl("get", "pv", pv, "-o", "jsonpath={.spec.local.path}{.spec.hostPath.path}"))
	if !computeClaimDirRE.MatchString(dir) {
		t.Fatalf("the claim %s's directory %q", claim, dir)
	}
	return dir
}

// computeCryptHeld reports what of the storage in the claim directory dir
// still holds the Docker VM, as its kernel lists them (every node sees all
// of them): the dm-crypt mappings named for the instance whose loop device
// is on an image in dir, and the loop devices whose backing file is in it.
func computeCryptHeld(ctx context.Context, t *testing.T, node, dir string) string {
	t.Helper()
	prefix := strings.TrimSuffix(node, "-control-plane") + "-"
	out, err := dockerSh(ctx, node, `p=`+prefix+`; d=`+dir+`
for n in $(dmsetup ls --target crypt 2>/dev/null | awk '{ print $1 }'); do
  case $n in "$p"*) ;; *) continue;; esac
  dev=$(dmsetup table "$n" 2>/dev/null | awk '$3 == "crypt" { print $7; exit }')
  l=$(readlink /sys/dev/block/"$dev" 2>/dev/null) || continue
  case $(cat /sys/block/"${l##*/}"/loop/backing_file 2>/dev/null) in *"/$d/"*) echo "mapping $n";; esac
done
for f in /sys/block/loop*/loop/backing_file; do
  [ -e "$f" ] || continue
  case $(cat "$f") in *"/$d/"*) echo "loop ${f#/sys/block/}";; esac
done
true`)
	if err != nil {
		t.Fatalf("the Docker VM's mappings and loop devices: %v %s", err, out)
	}
	return strings.TrimSpace(out)
}

// TestComputeCryptReleasesLoops2536 (#2536), the official compute/apiv1
// REST clients: a disk with a Cloud KMS key and one with a
// customer-supplied key, attached to a running VM, each hold a dm-crypt
// mapping on one of the Docker VM's loop devices; stopping the VM,
// detaching a disk, deleting the VM and deleting a disk release both, as
// the kernel's own lists show, and a snapshot of an encrypted disk, an
// image of it and a disk made from that snapshot with another key leave
// none behind.
//
// covers: compute.instances.stop, compute.instances.startWithEncryptionKey, compute.instances.detachDisk, compute.instances.delete, compute.disks.delete, compute.disks.createSnapshot, compute.images.insert
func TestComputeCryptReleasesLoops2536(t *testing.T) {
	h := New(t)
	_ = computeOpts(t, h)
	if os.Getenv(EnvKMS) == "" {
		t.Skip("needs --services compute,kms")
	}
	node := fsNode(t)
	e := newEncVM(t, h, "loops")
	ctx, p := e.ctx, e.p
	keys, _ := diskKeys(t, h, "loops-"+e.sfx, encRegion)
	cmek, csek, fromSnap, snap, img := e.name("lcmek"), e.name("lcsek"), e.name("lfrom"), e.name("lsnap"), e.name("limg")
	raw := base64.StdEncoding.EncodeToString([]byte("2536abcdef0123452536abcdef012345"))
	raw2 := base64.StdEncoding.EncodeToString([]byte("abcdef01234525362536abcdef012345"))
	csekKey := &computepb.CustomerEncryptionKey{RawKey: proto.String(raw)}
	e.insertDisk(encZone, &computepb.Disk{Name: proto.String(cmek), SizeGb: proto.Int64(10),
		DiskEncryptionKey: &computepb.CustomerEncryptionKey{KmsKeyName: proto.String(keys[encRegion])}})
	e.insertDisk(encZone, &computepb.Disk{Name: proto.String(csek), SizeGb: proto.Int64(10), DiskEncryptionKey: csekKey})
	dir := func(disk string) string {
		t.Helper()
		d, err := e.disks.Get(ctx, &computepb.GetDiskRequest{Project: p, Zone: encZone, Disk: disk})
		if err != nil {
			t.Fatal(err)
		}
		return computeClaimDir(t, fmt.Sprintf("disk-%d", d.GetId()))
	}
	cmekDir, csekDir := dir(cmek), dir(csek)
	open := func(how, disk, d string) {
		t.Helper()
		if held := computeCryptHeld(ctx, t, node, d); !strings.Contains(held, "mapping ") || !strings.Contains(held, "loop loop") {
			t.Fatalf("after %s, the open disk %s holds %q, want its mapping and a loop device", how, disk, held)
		}
	}
	released := func(how, disk, d string) {
		t.Helper()
		if held := computeCryptHeld(ctx, t, node, d); held != "" {
			t.Errorf("after %s, the disk %s still holds %q", how, disk, held)
		}
	}

	if err := e.attach(cmek, "lcmek", nil); err != nil {
		t.Fatal(err)
	}
	if err := e.attach(csek, "lcsek", csekKey); err != nil {
		t.Fatal(err)
	}
	open("attach", cmek, cmekDir)
	open("attach", csek, csekDir)

	e.stop()
	released("instances.stop", cmek, cmekDir)
	released("instances.stop", csek, csekDir)

	e.wait(e.insts.StartWithEncryptionKey(ctx, &computepb.StartWithEncryptionKeyInstanceRequest{Project: p, Zone: encZone, Instance: e.vm,
		InstancesStartWithEncryptionKeyRequestResource: &computepb.InstancesStartWithEncryptionKeyRequest{Disks: []*computepb.CustomerEncryptionKeyProtectedDisk{{
			Source: proto.String("projects/" + p + "/zones/" + encZone + "/disks/" + csek), DiskEncryptionKey: csekKey}}}}))
	open("startWithEncryptionKey", cmek, cmekDir)
	open("startWithEncryptionKey", csek, csekDir)

	e.wait(e.insts.DetachDisk(ctx, &computepb.DetachDiskInstanceRequest{Project: p, Zone: encZone, Instance: e.vm, DeviceName: "lcsek"}))
	released("instances.detachDisk", csek, csekDir)
	open("detaching another disk", cmek, cmekDir)

	// A snapshot of the open CMEK disk, an image of it, and a disk made
	// from the snapshot with a customer-supplied key: each re-encrypts
	// through mappings of its own (-src, -new), none of which stays.
	e.madeSnaps = append(e.madeSnaps, snap)
	e.wait(e.disks.CreateSnapshot(ctx, &computepb.CreateSnapshotDiskRequest{Project: p, Zone: encZone, Disk: cmek,
		SnapshotResource: &computepb.Snapshot{Name: proto.String(snap)}}))
	s, err := e.snaps.Get(ctx, &computepb.GetSnapshotRequest{Project: p, Snapshot: snap})
	if err != nil {
		t.Fatal(err)
	}
	released("disks.createSnapshot", snap, computeClaimDir(t, fmt.Sprintf("snap-%d", s.GetId())))
	open("disks.createSnapshot", cmek, cmekDir)

	// The disk is attached to the running VM: forceCreate, as Google's
	// images.insert asks for then.
	images, err := computeapi.NewImagesRESTClient(ctx, computeOpts(t, h)...)
	if err != nil {
		t.Fatal(err)
	}
	iop, err := images.Insert(ctx, &computepb.InsertImageRequest{Project: p, ForceCreate: proto.Bool(true), ImageResource: &computepb.Image{Name: proto.String(img),
		SourceDisk: proto.String("projects/" + p + "/zones/" + encZone + "/disks/" + cmek)}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if op, err := images.Delete(context.Background(), &computepb.DeleteImageRequest{Project: p, Image: img}); err == nil {
			_ = op.Wait(context.Background())
		}
	})
	if err := iop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	im, err := images.Get(ctx, &computepb.GetImageRequest{Project: p, Image: img})
	if err != nil {
		t.Fatal(err)
	}
	released("images.insert", img, computeClaimDir(t, fmt.Sprintf("img-%d", im.GetId())))

	e.insertDisk(encZone, &computepb.Disk{Name: proto.String(fromSnap), SourceSnapshot: proto.String("global/snapshots/" + snap),
		DiskEncryptionKey: &computepb.CustomerEncryptionKey{RawKey: proto.String(raw2)}})
	fromDir := dir(fromSnap)
	released("disks.insert from the snapshot", fromSnap, fromDir)

	// Deleting the VM releases the disk it keeps (autoDelete off).
	e.wait(e.insts.Delete(ctx, &computepb.DeleteInstanceRequest{Project: p, Zone: encZone, Instance: e.vm}))
	released("instances.delete", cmek, cmekDir)

	for _, d := range [][2]string{{cmek, cmekDir}, {csek, csekDir}, {fromSnap, fromDir}} {
		e.wait(e.disks.Delete(ctx, &computepb.DeleteDiskRequest{Project: p, Zone: encZone, Disk: d[0]}))
		released("disks.delete", d[0], d[1])
	}
}
