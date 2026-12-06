//go:build compat

package compat

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
)

// alloyDBCryptVolumes are the device-mapper names of the encrypted AlloyDB
// volumes whose images are on node.
func alloyDBCryptVolumes(ctx context.Context, t *testing.T, node string) map[string]bool {
	t.Helper()
	out, err := dockerSh(ctx, node, `ls -A /var/lib/cloudburrow-alloydb 2>/dev/null || true`)
	if err != nil {
		t.Fatalf("the node's encrypted volumes: %v %s", err, out)
	}
	vols := map[string]bool{}
	for _, n := range strings.Fields(out) {
		vols[n] = true
	}
	return vols
}

var alloyDBCryptNameRE = regexp.MustCompile(`^[a-z0-9-]+-adb-[0-9a-f]{24}$`)

// alloyDBCryptHeld reports what of vol's still holds the Docker VM: its
// mapping, and the loop devices whose backing file is its image, as the
// kernel names them (every node sees all of them).
func alloyDBCryptHeld(ctx context.Context, t *testing.T, node, vol string) string {
	t.Helper()
	if !alloyDBCryptNameRE.MatchString(vol) {
		t.Fatalf("volume name %q", vol)
	}
	out, err := dockerSh(ctx, node, `v=`+vol+`
dmsetup info "$v" >/dev/null 2>&1 && echo "mapping $v"
for f in /sys/block/loop*/loop/backing_file; do
  [ -e "$f" ] || continue
  case $(cat "$f") in *"/$v/"*) echo "loop ${f#/sys/block/}";; esac
done
true`)
	if err != nil {
		t.Fatalf("the Docker VM's mappings and loop devices: %v %s", err, out)
	}
	return strings.TrimSpace(out)
}

// TestAlloyDBCMEKReleasesLoops2519 (#2519): an encrypted AlloyDB server's
// volume holds a dm-crypt mapping on one of the Docker VM's loop devices
// while it runs; deleting its instance, or its cluster with force,
// releases both, as the kernel's own lists show, and deletes its image.
func TestAlloyDBCMEKReleasesLoops2519(t *testing.T) {
	h := New(t)
	c := alloyDBClients(t, h)["grpc"]
	shardEndpoint(h, envCMEKKMS, EnvKMS)
	k := kmsClients(t, h)["grpc"]
	node := fsNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	t.Cleanup(cancel)
	project := h.Project()
	loc := "projects/" + project + "/locations/us-central1"
	suffix := time.Now().UnixNano() % 1e6
	key := aiCMEKKey(t, h, k, "us-central1", fmt.Sprintf("adb-l-%d", suffix), alloyDBAgent(project))
	id := fmt.Sprintf("loops-%d", suffix)
	name := loc + "/clusters/" + id
	// A cluster on a network needs its private services access connection
	// (#2455, alloydb/docs/configure-connectivity): made before the
	// cluster's cleanup, so it is removed after the cluster.
	alloyDBPeered(t, h, project)
	t.Cleanup(func() {
		if op, err := c.DeleteCluster(context.Background(), &alloydbpb.DeleteClusterRequest{Name: name, Force: true}); err == nil {
			_ = op.Wait(alloyDBWait(t))
		}
	})
	op, err := c.CreateCluster(ctx, &alloydbpb.CreateClusterRequest{Parent: loc, ClusterId: id, Cluster: &alloydbpb.Cluster{
		NetworkConfig:    &alloydbpb.Cluster_NetworkConfig{Network: "projects/" + project + "/global/networks/default"},
		InitialUser:      &alloydbpb.UserPassword{User: "postgres", Password: "burrow-pw"},
		EncryptionConfig: &alloydbpb.EncryptionConfig{KmsKeyName: key}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waitLRO(ctx, op); err != nil {
		t.Fatal(err)
	}
	// primary starts the cluster's primary and returns its new volume,
	// open: mapped, on a loop device.
	primary := func() (string, string) {
		t.Helper()
		before := alloyDBCryptVolumes(ctx, t, node)
		iop, err := c.CreateInstance(ctx, &alloydbpb.CreateInstanceRequest{Parent: name, InstanceId: "primary", Instance: &alloydbpb.Instance{
			InstanceType: alloydbpb.Instance_PRIMARY, MachineConfig: &alloydbpb.Instance_MachineConfig{CpuCount: 2}}})
		if err != nil {
			t.Fatal(err)
		}
		in, err := waitLRO(ctx, iop)
		if err != nil {
			t.Fatal(err)
		}
		var vol string
		for n := range alloyDBCryptVolumes(ctx, t, node) {
			if !before[n] {
				vol = n
			}
		}
		if vol == "" {
			t.Fatal("the encrypted primary has no new volume on the node")
		}
		held := alloyDBCryptHeld(ctx, t, node, vol)
		if !strings.Contains(held, "mapping "+vol) || !strings.Contains(held, "loop loop") {
			t.Fatalf("the open volume %s holds %q, want its mapping and a loop device", vol, held)
		}
		return in.GetName(), vol
	}
	released := func(how, vol string) {
		t.Helper()
		if held := alloyDBCryptHeld(ctx, t, node, vol); held != "" {
			t.Errorf("after %s, the volume %s still holds %q", how, vol, held)
		}
		if alloyDBCryptVolumes(ctx, t, node)[vol] {
			t.Errorf("after %s, the image of %s stays", how, vol)
		}
	}

	in, vol := primary()
	dop, err := c.DeleteInstance(ctx, &alloydbpb.DeleteInstanceRequest{Name: in})
	if err != nil {
		t.Fatal(err)
	}
	if err := dop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	released("DeleteInstance", vol)

	_, vol = primary()
	cop, err := c.DeleteCluster(ctx, &alloydbpb.DeleteClusterRequest{Name: name, Force: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := cop.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	released("DeleteCluster with force", vol)
}
