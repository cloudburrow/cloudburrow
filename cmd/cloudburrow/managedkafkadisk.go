package main

// A Managed Service for Apache Kafka broker's disk (#2358 round 5). Google
// gives each broker a disk of the cluster's broker_capacity_config
// disk_size_gib (100 GiB per vCPU by default, configure-disk-size, read
// 2026-12-02), never made smaller; "If your cluster runs out of disk
// space on a broker, you can increase the disk capacity to make the
// cluster operational". Here each broker's log directory is an ext4 file
// system of the cluster's effective disk size: a sparse image on the
// instance's cluster node (it takes only the blocks written), on a loop
// device, mounted on the node, which the broker's pod mounts (hostPath)
// in place of its claim. A full file system stops the broker as a full
// disk does Kafka (its only log directory fails). UpdateCluster's larger
// size grows the image and its file system in place (GrowDisks) and
// restarts a broker that is not running.
//
// The pod mounts a directory made inside the file system, so a broker
// whose file system is not mounted (after the node restarts, before
// Provision mounts it again) does not start rather than write to the
// node's own disk.

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/service/managedkafka"
)

// managedKafkaDiskStore is where the node keeps the brokers' images, and
// managedKafkaDiskMount where it mounts them.
const (
	managedKafkaDiskStore = "/var/lib/cloudburrow-kafka"
	managedKafkaDiskMount = "/var/lib/cloudburrow-kafka-mnt"
)

// The node scripts.
const (
	// kafkaDiskOpenSh mounts the image $1 (made of $3 bytes, with an empty
	// ext4 file system, the first time; grown to $3 if smaller) at $2, and
	// makes the brokers' directory in it.
	kafkaDiskOpenSh = `set -e
img=$1; mnt=$2; size=$3
mkdir -p "${img%/*}" "$mnt"
if ! mountpoint -q "$mnt"; then
  if [ ! -e "$img" ]; then
    truncate -s "$size" "$img"
    mkfs.ext4 -q -F -m 0 -E lazy_itable_init=1,lazy_journal_init=1,nodiscard "$img"
  fi
  [ "$(stat -c %s "$img")" -ge "$size" ] || truncate -s "$size" "$img"
  loop=$(losetup -f --show "$img")
  if ! mount "$loop" "$mnt"; then losetup -d "$loop"; exit 1; fi
  # Detached once unmounted.
  losetup -d "$loop" 2>/dev/null || true
  resize2fs "$loop" >/dev/null 2>&1 || true
  rm -rf "$mnt/lost+found"
fi
mkdir -p "$mnt/data"
chmod 0777 "$mnt/data"
`
	// kafkaDiskGrowSh grows the image $1, mounted at $2, and its file
	// system to $3 bytes.
	kafkaDiskGrowSh = `set -e
img=$1; mnt=$2; size=$3
[ -e "$img" ] || exit 0
[ "$(stat -c %s "$img")" -lt "$size" ] || exit 0
truncate -s "$size" "$img"
loop=$(losetup -j "$img" -O NAME -n | head -n 1)
if [ -n "$loop" ]; then
  losetup -c "$loop"
  resize2fs "$loop" >/dev/null
fi
`
	// kafkaDiskRemoveSh unmounts $2 and deletes the image $1.
	kafkaDiskRemoveSh = `img=$1; mnt=$2
i=0
while mountpoint -q "$mnt"; do
  umount "$mnt" 2>/dev/null && break
  i=$((i+1)); [ $i -lt 60 ] || { echo "$mnt is busy" >&2; exit 1; }; sleep 1
done
rmdir "$mnt" 2>/dev/null
rm -f "$img"
exit 0
`
)

// diskNode is the instance's cluster node, which holds the images.
func (p *managedKafkaProvisioner) diskNode() string { return p.cfg.ClusterName() + "-control-plane" }

// diskPaths are broker's image and mount on the node.
func diskPaths(broker string) (img, mnt string) {
	return managedKafkaDiskStore + "/" + broker + ".img", managedKafkaDiskMount + "/" + broker
}

// diskBytes is spec's broker disk in bytes.
func diskBytes(spec managedkafka.Spec) int64 { return spec.EffectiveDiskGiB << 30 }

// openDisk mounts broker n's disk on the node, made the first time, and
// returns the directory its pod mounts; "" for a cluster made before
// brokers had sized disks, whose brokers keep their claims.
func (p *managedKafkaProvisioner) openDisk(ctx context.Context, spec managedkafka.Spec, n int) (string, error) {
	if !spec.SizedDisk || spec.EffectiveDiskGiB <= 0 {
		return "", nil
	}
	img, mnt := diskPaths(spec.BrokerName(n))
	if !safePath.MatchString(img) || !safePath.MatchString(mnt) {
		return "", fmt.Errorf("broker %d's disk path %q", n, img)
	}
	if _, err := nodeSh(ctx, p.diskNode(), nil, kafkaDiskOpenSh, img, mnt, strconv.FormatInt(diskBytes(spec), 10)); err != nil {
		return "", fmt.Errorf("broker %d's disk of %d GiB: %w", n, spec.EffectiveDiskGiB, err)
	}
	return mnt + "/data", nil
}

// GrowDisks grows every broker's disk to spec's size, in place, and
// restarts a broker that is not running, as one whose disk filled
// (managedkafka.DiskGrower).
func (p *managedKafkaProvisioner) GrowDisks(ctx context.Context, spec managedkafka.Spec) error {
	if !spec.SizedDisk || !p.waitCluster(ctx) {
		return ctx.Err()
	}
	for n := 0; n < spec.Count(); n++ {
		img, mnt := diskPaths(spec.BrokerName(n))
		if _, err := nodeSh(ctx, p.diskNode(), nil, kafkaDiskGrowSh, img, mnt, strconv.FormatInt(diskBytes(spec), 10)); err != nil {
			return fmt.Errorf("grow broker %d's disk to %d GiB: %w", n, spec.EffectiveDiskGiB, err)
		}
		name := spec.BrokerName(n)
		out, err := p.installer.Kubectl(ctx, "-n", p.cfg.Cluster.Namespace, "get", "deployment/"+name, "-o", "jsonpath={.status.readyReplicas}")
		if err == nil && strings.TrimSpace(out) == "1" {
			continue
		}
		if _, err := p.installer.Kubectl(ctx, "-n", p.cfg.Cluster.Namespace, "rollout", "restart", "deployment/"+name); err != nil {
			return fmt.Errorf("restart broker %d: %w", n, err)
		}
	}
	return nil
}

// removeDisk unmounts broker's disk and deletes its image.
func (p *managedKafkaProvisioner) removeDisk(ctx context.Context, broker string) error {
	img, mnt := diskPaths(broker)
	_, err := nodeSh(ctx, p.diskNode(), nil, kafkaDiskRemoveSh, img, mnt)
	return err
}
