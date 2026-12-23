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
	"time"

	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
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
	kafkaDiskOpenSh = nodeLoopAttachFn + `set -e
img=$1; mnt=$2; size=$3
mkdir -p "${img%/*}" "$mnt"
if ! mountpoint -q "$mnt"; then
  if [ ! -e "$img" ]; then
    truncate -s "$size" "$img"
    mkfs.ext4 -q -F -m 0 -E lazy_itable_init=1,lazy_journal_init=1,nodiscard "$img"
  fi
  [ "$(stat -c %s "$img")" -ge "$size" ] || truncate -s "$size" "$img"
  loop=$(loop_attach "$img")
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
	// kafkaDiskRemoveSh unmounts $2 and deletes the image $1 (#2497). A
	// mount still busy after a minute (a broker's pod not yet gone) is
	// detached lazily: the file system, and the loop device (its
	// autoclear set when it was mounted), go when the last process using
	// it does. A loop device still on the image is detached, so none
	// outlives the disk: the Docker VM has only a few.
	kafkaDiskRemoveSh = kafkaDiskFreeFn + `free_disk "$1" "$2"
`
	// kafkaDiskSweepSh removes every broker disk on the node, image or
	// mount, whose broker is not among $3...: the disks of clusters gone
	// while `up` was not running, or whose deletion was interrupted
	// (#2497). $1 is the images' directory and $2 the mounts'.
	kafkaDiskSweepSh = kafkaDiskFreeFn + `store=$1; root=$2; shift 2
keep=" $* "; rc=0
for p in "$root"/* "$store"/*.img; do
  [ -e "$p" ] || continue
  b=${p##*/}; b=${b%.img}
  case $keep in *" $b "*) continue;; esac
  keep="$keep$b "
  echo "$b"
  free_disk "$store/$b.img" "$root/$b" || rc=1
done
exit $rc
`
	// kafkaDiskReleaseSh detaches every broker disk on the node, its
	// mount (lazily) and its loop device, before the node is deleted
	// (#2497): the loop devices are the Docker VM's, not the node's. Only
	// loop devices on this node's images (losetup -j matches the file
	// itself) are touched, never another instance's.
	kafkaDiskReleaseSh = `store=$1; root=$2
for m in "$root"/*; do
  mountpoint -q "$m" 2>/dev/null && umount -l "$m"
done
for img in "$store"/*.img; do
  [ -e "$img" ] || continue
  for l in $(losetup -j "$img" -O NAME -n 2>/dev/null); do losetup -d "$l" 2>/dev/null || true; done
done
exit 0
`
	// kafkaDiskFreeFn defines free_disk IMG MNT: kafkaDiskRemoveSh's
	// unmount, loop detach and delete.
	kafkaDiskFreeFn = `free_disk() {
  i=0
  while mountpoint -q "$2"; do
    umount "$2" 2>/dev/null && break
    i=$((i+1))
    if [ $i -ge 60 ]; then umount -l "$2" && break; echo "$2 is busy" >&2; return 1; fi
    sleep 1
  done
  rmdir "$2" 2>/dev/null
  if [ -e "$1" ]; then
    for l in $(losetup -j "$1" -O NAME -n 2>/dev/null); do losetup -d "$l" 2>/dev/null || true; done
  fi
  rm -f "$1"
}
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
	p.diskMu.Lock()
	defer p.diskMu.Unlock()
	if _, err := diskSh(ctx, p.diskNode(), nil, kafkaDiskOpenSh, img, mnt, strconv.FormatInt(diskBytes(spec), 10)); err != nil {
		return "", fmt.Errorf("broker %d's disk of %d GiB: %w", n, spec.EffectiveDiskGiB, err)
	}
	return mnt + "/data", nil
}

// GrowDisks grows every broker's disk to spec's size, in place, and
// restarts a broker whose disk filled (managedkafka.DiskGrower): Kafka
// stops a broker whose only log directory fails, and Kubernetes starts it
// again and again on its full disk, each time after a longer back-off
// (CrashLoopBackOff, up to five minutes). A broker not ready, or whose
// container stopped in the last ten minutes (ready between two of those
// restarts), is restarted at once on the larger disk (#2497). Each node script has diskScriptTimeout, so a stuck one fails
// the operation rather than holding it.
func (p *managedKafkaProvisioner) GrowDisks(ctx context.Context, spec managedkafka.Spec) error {
	if !spec.SizedDisk || !p.waitCluster(ctx) {
		return ctx.Err()
	}
	for n := 0; n < spec.Count(); n++ {
		img, mnt := diskPaths(spec.BrokerName(n))
		sctx, cancel := context.WithTimeout(ctx, diskScriptTimeout)
		_, err := diskSh(sctx, p.diskNode(), nil, kafkaDiskGrowSh, img, mnt, strconv.FormatInt(diskBytes(spec), 10))
		cancel()
		if err != nil {
			return fmt.Errorf("grow broker %d's disk to %d GiB: %w", n, spec.EffectiveDiskGiB, err)
		}
		name := spec.BrokerName(n)
		out, err := p.installer.Kubectl(ctx, "-n", p.cfg.Cluster.Namespace, "get", "pods", "-l", "app="+name,
			"-o", `jsonpath={range .items[*]}{.status.containerStatuses[0].ready} {.status.containerStatuses[0].lastState.terminated.finishedAt}{"\n"}{end}`)
		if err == nil && brokerHealthy(out, time.Now()) {
			continue
		}
		if _, err := p.installer.Kubectl(ctx, "-n", p.cfg.Cluster.Namespace, "rollout", "restart", "deployment/"+name); err != nil {
			return fmt.Errorf("restart broker %d: %w", n, err)
		}
	}
	return nil
}

// diskScriptTimeout bounds each GrowDisks node script.
const diskScriptTimeout = 2 * time.Minute

// brokerHealthy reports whether a broker's pods, as "READY [FINISHED]"
// lines (FINISHED the RFC 3339 time its container last stopped), are one
// ready pod whose container has not stopped in the ten minutes to now.
func brokerHealthy(pods string, now time.Time) bool {
	lines := strings.Split(strings.TrimSpace(pods), "\n")
	if len(lines) != 1 {
		return false
	}
	f := strings.Fields(lines[0])
	if len(f) == 0 || f[0] != "true" {
		return false
	}
	if len(f) == 1 {
		return true
	}
	at, err := time.Parse(time.RFC3339, f[1])
	return err == nil && now.Sub(at) > 10*time.Minute
}

// diskSh runs a disk script on the node; a variable for the unit tests.
var diskSh = nodeSh

// removeDisk unmounts broker's disk and deletes its image.
func (p *managedKafkaProvisioner) removeDisk(ctx context.Context, broker string) error {
	img, mnt := diskPaths(broker)
	_, err := diskSh(ctx, p.diskNode(), nil, kafkaDiskRemoveSh, img, mnt)
	return err
}

// sweepDisks removes the disks on the node of every broker not in keep:
// a cluster deleted while its deletion was interrupted, or gone with an
// ephemeral run, leaves its disks mounted, each on one of the Docker VM's
// few loop devices (#2497). keep is read under diskMu, so a disk opened
// meanwhile is named in it. It returns the brokers whose disks it removed.
func (p *managedKafkaProvisioner) sweepDisks(ctx context.Context, keep func() []string) ([]string, error) {
	p.diskMu.Lock()
	defer p.diskMu.Unlock()
	var brokers []string
	for _, k := range keep() {
		if strings.HasPrefix(k, managedkafka.ServerPrefix) && safePath.MatchString("/"+k) {
			brokers = append(brokers, k)
		}
	}
	out, err := diskSh(ctx, p.diskNode(), nil, kafkaDiskSweepSh,
		append([]string{managedKafkaDiskStore, managedKafkaDiskMount}, brokers...)...)
	return strings.Fields(out), err
}

// releaseKafkaDisks detaches every Managed Kafka broker disk on node, its
// mount and its loop device, before the node is deleted (#2497); a node
// that is not running has none.
func releaseKafkaDisks(ctx context.Context, node string) error {
	if !nodeRunning(ctx, node) {
		return nil
	}
	_, err := diskSh(ctx, node, nil, kafkaDiskReleaseSh, managedKafkaDiskStore, managedKafkaDiskMount)
	return err
}

// nodeRunning reports whether the local container node runs; a variable
// for the unit tests.
var nodeRunning = func(ctx context.Context, node string) bool {
	out, err := hostdocker.CommandContext(ctx, "docker", "inspect", "--format", "{{.State.Running}}", node).Output()
	return err == nil && strings.TrimSpace(string(out)) == "true"
}
