package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/hostdocker"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// A disk with a customer-managed or customer-supplied key is encrypted at
// all times (#2206, compute's diskseal.go): its claim holds only
// compute.CryptFile, a dm-crypt image (aes-xts-plain64) on the kind node.
// The node's own kernel serves the decrypted device: UnsealDisk attaches
// the image to a loop device, maps it with dm-crypt (dmsetup, the node
// image's) and mounts its file system under cryptRoot on the node; the
// VM's pod mounts that directory (hostPath), as it would the claim. Every
// block the guest writes reaches the claim encrypted, so the bytes on this
// machine's disk are ciphertext while the VM runs as well as after.
// SealDisk unmounts and removes the mapping once no running VM has the
// disk. The dm-crypt key is derived here from the disk's data key and
// written to dmsetup's standard input through docker exec: it is held by
// the kernel alone, never in a file, an argument or the cluster's API.

// cryptRoot is where the node mounts the open encrypted disks.
const cryptRoot = "/var/lib/cloudburrow-crypt"

var safePath = regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`)

// cryptName is the device-mapper name of a claim: unique across the
// instances sharing this machine's Docker VM (the kernel's names are
// global), at most 127 bytes.
func (b *computeVMs) cryptName(claim string) string {
	h := sha256.Sum256([]byte(b.cfg.Name + "/" + claim))
	return computeCryptPrefix(b.cfg.Name) + hex.EncodeToString(h[:12])
}

// computeCryptPrefix starts the device-mapper name of each encrypted disk
// of the instance (cryptName), 24 hex digits following it, then "-src" or
// "-new" for rekey's own mappings. AlloyDB's names have "adb-" after it
// (alloyDBCryptPrefix), so they never match it with 24 hex digits.
func computeCryptPrefix(instance string) string {
	n := "cloudburrow-" + cryptNameRE.ReplaceAllString(strings.ToLower(instance), "-")
	if len(n) > 60 {
		n = n[:60]
	}
	return n + "-"
}

func (b *computeVMs) cryptMount(claim string) string { return cryptRoot + "/" + b.cryptName(claim) }

// claimDir is a claim's node (its kind container) and directory there,
// binding the claim first when no pod has used it yet (kind's local-path
// class binds a claim at its first consumer).
func (b *computeVMs) claimDir(ctx context.Context, claim string) (node, dir string, err error) {
	for try := 0; ; try++ {
		pv, err := b.kubectl(ctx, "get", "pvc", claim, "-o", "jsonpath={.spec.volumeName}")
		if err != nil {
			return "", "", err
		}
		if pv = strings.TrimSpace(pv); pv != "" {
			path, err := b.kubectl(ctx, "get", "pv", pv, "-o", "jsonpath={.spec.local.path}{.spec.hostPath.path}")
			if err != nil {
				return "", "", err
			}
			node, _ := b.kubectl(ctx, "get", "pv", pv, "-o", "jsonpath={.spec.nodeAffinity.required.nodeSelectorTerms[0].matchExpressions[0].values[0]}")
			node = strings.TrimSpace(node)
			if node == "" {
				node = b.cfg.ClusterName() + "-control-plane"
			}
			path = strings.TrimSpace(path)
			if !safePath.MatchString(path) || strings.Contains(path, "..") || !safePath.MatchString("/"+node) {
				return "", "", fmt.Errorf("the volume of %s is at an unexpected path %q on %q", claim, path, node)
			}
			return node, path, nil
		}
		if try > 0 {
			return "", "", fmt.Errorf("the claim %s is not bound", claim)
		}
		_, done, err := b.helperPod(ctx, claim)
		if err != nil {
			return "", "", err
		}
		done()
	}
}

// nodeSh runs script with sh on the kind node, args as $1..., stdin as
// its standard input.
func nodeSh(ctx context.Context, node string, stdin io.Reader, script string, args ...string) (string, error) {
	cmd := hostdocker.CommandContext(ctx, "docker", append([]string{"exec", "-i", "-e", "DM_DISABLE_UDEV=1", node, "sh", "-c", script, "sh"}, args...)...)
	cmd.Stdin = stdin
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("%w: %s", err, strings.TrimSpace(vmTail(errb.String(), 4)))
	}
	return out.String(), nil
}

// nodeLoopAttachFn defines loop_attach IMG, which puts the image IMG on a
// free loop device of the node and prints the device. A kind node's /dev
// is a copy made when the node started: a loop device the kernel adds
// later (the Docker VM's loop devices are shared by every instance's nodes
// and servers) has no node there, and `losetup -f --show` then fails with
// "device node /dev/loopN (7:N) is lost" (main run 49198198654,
// TestManagedKafkaSchemaRegistrySerde, on /dev/loop8). loop_attach makes the
// missing node, as Filestore's server does (internal/filestoreserver/image/
// entrypoint.sh), and tries again when another node takes the device first.
const nodeLoopAttachFn = `loop_attach() {
  for _ in 1 2 3 4 5 6 7 8 9 10; do
    # losetup -f names the device even when it fails for want of its node.
    d=$(losetup -f 2>&1 | grep -o '/dev/loop[0-9][0-9]*' | head -n 1) || true
    if [ -n "$d" ]; then
      [ -b "$d" ] || mknod "$d" b 7 "${d#/dev/loop}" 2>/dev/null || true
      if losetup "$d" "$1" 2>/dev/null; then
        echo "$d"
        return 0
      fi
    fi
    sleep 1
  done
  losetup -f --show "$1"
}
`

// The node scripts. Each reads the hex dm-crypt key (and a header) from
// standard input with the shell's read: printf is a built-in, so the key
// is in no process's arguments.
const (
	// cryptOpenSh maps $2 (an image) as $1 and mounts it at $3.
	cryptOpenSh = nodeLoopAttachFn + `set -e
name=$1; img=$2; mnt=$3
IFS= read -r key
if ! dmsetup info "$name" >/dev/null 2>&1; then
  size=$(stat -c %s "$img")
  sectors=$(( (size - 4096) / 512 ))
  loop=$(loop_attach "$img")
  if ! printf '0 %s crypt aes-xts-plain64 %s 0 %s 8\n' "$sectors" "$key" "$loop" | dmsetup create "$name" --noudevsync; then
    losetup -d "$loop"; exit 1
  fi
  # Detached while the mapping holds it: the kernel frees it with the mapping.
  losetup -d "$loop"
fi
dmsetup mknodes "$name" >/dev/null 2>&1 || true
mkdir -p "$mnt"
mountpoint -q "$mnt" || mount /dev/mapper/"$name" "$mnt"
`
	// cryptFormatSh makes $2 a new image of $4 bytes, its header the second
	// line of standard input, with an empty ext4 file system, mapped as $1
	// and mounted at $3.
	cryptFormatSh = nodeLoopAttachFn + `set -e
name=$1; img=$2; mnt=$3; size=$4
IFS= read -r key; IFS= read -r header
rm -f "$img"
printf '%s\n' "$header" > "$img"
truncate -s $((4096 + size)) "$img"
loop=$(loop_attach "$img")
if ! printf '0 %s crypt aes-xts-plain64 %s 0 %s 8\n' "$((size / 512))" "$key" "$loop" | dmsetup create "$name" --noudevsync; then
  losetup -d "$loop"; exit 1
fi
losetup -d "$loop"
dmsetup mknodes "$name" >/dev/null 2>&1 || true
mkfs.ext4 -q -F -m 0 -E lazy_itable_init=1,lazy_journal_init=1,nodiscard /dev/mapper/"$name"
mkdir -p "$mnt"
mount /dev/mapper/"$name" "$mnt"
rm -rf "$mnt/lost+found"
`
	// cryptCloseSh unmounts $2 and removes the mapping $1.
	cryptCloseSh = `name=$1; mnt=$2
i=0
while mountpoint -q "$mnt"; do
  umount "$mnt" 2>/dev/null && break
  i=$((i+1)); [ $i -lt 60 ] || { echo "$mnt is busy" >&2; exit 1; }; sleep 1
done
i=0
while dmsetup info "$name" >/dev/null 2>&1; do
  dmsetup remove --noudevsync "$name" 2>/dev/null && break
  i=$((i+1)); [ $i -lt 60 ] || { echo "$name is busy" >&2; exit 1; }; sleep 1
done
rmdir "$mnt" 2>/dev/null
exit 0
`
	// cryptGrowSh grows the image $2 to $3 bytes, and the open mapping $1
	// and its file system with it.
	cryptGrowSh = `set -e
name=$1; img=$2; size=$3
[ $(stat -c %s "$img") -lt $((4096 + size)) ] || exit 0
truncate -s $((4096 + size)) "$img"
if dmsetup info "$name" >/dev/null 2>&1; then
  set -- $(dmsetup table --showkeys "$name")
  loop=$(losetup -j "$img" -O NAME -n | head -n 1)
  [ -n "$loop" ] && losetup -c "$loop"
  printf '0 %s %s %s %s %s %s %s\n' "$((size / 512))" "$3" "$4" "$5" "$6" "$7" "$8" | dmsetup reload "$name" --noudevsync
  dmsetup resume "$name" --noudevsync
  resize2fs /dev/mapper/"$name" >/dev/null 2>&1
fi
`
)

// header is the first line of a claim's image, "" when it has none.
func (b *computeVMs) cryptHeaderAt(ctx context.Context, node, dir string) (string, bool, error) {
	return cryptHeaderOn(ctx, node, dir+"/"+compute.CryptFile)
}

// cryptHeaderOn is the first line of the image img on node, and whether
// there is one.
func cryptHeaderOn(ctx context.Context, node, img string) (string, bool, error) {
	out, err := nodeSh(ctx, node, nil, `if [ -e "$1" ]; then head -c 200 "$1" | head -n 1; echo; echo yes; else echo no; fi`, img)
	if err != nil {
		return "", false, err
	}
	l := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(l) == 0 || l[len(l)-1] != "yes" {
		return "", false, nil
	}
	return l[0], true, nil
}

func keyInput(keys ...string) io.Reader { return strings.NewReader(strings.Join(keys, "\n") + "\n") }

// openCrypt maps and mounts the image in dir with dataKey at mnt (as
// name), after checking the key against its header.
func (b *computeVMs) openCrypt(ctx context.Context, node, dir, name, mnt string, dataKey []byte) error {
	h, ok, err := b.cryptHeaderAt(ctx, node, dir)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("the encrypted disk has no %s", compute.CryptFile)
	}
	if err := compute.CheckCryptHeader(h, dataKey); err != nil {
		return err
	}
	k, err := compute.CryptKey(dataKey)
	if err != nil {
		return err
	}
	if _, err := nodeSh(ctx, node, keyInput(k), cryptOpenSh, name, dir+"/"+compute.CryptFile, mnt); err != nil {
		return fmt.Errorf("open the encrypted disk: %w", err)
	}
	return nil
}

func closeCrypt(ctx context.Context, node, name, mnt string) error {
	if _, err := nodeSh(ctx, node, nil, cryptCloseSh, name, mnt); err != nil {
		return fmt.Errorf("close the encrypted disk: %w", err)
	}
	return nil
}

// computeCryptSh runs an encrypted-disk script on the node; a variable for
// the unit tests.
var computeCryptSh = nodeSh

// closeCrypt closes the instance's encrypted-disk mappings names (each
// mounted at cryptRoot/<name>, if at all) on node. One still busy after
// cryptCloseSh's minute is released all the same (computeCryptReleaseSh):
// its mount detached lazily and its mapping removed by the kernel once
// nothing has it open, and its loop device with it, so none outlives the
// disk or its VM (#2536). Only a release that fails is an error.
func (b *computeVMs) closeCrypt(ctx context.Context, node string, names ...string) error {
	var busy []string
	for _, n := range names {
		if err := closeCrypt(ctx, node, n, cryptRoot+"/"+n); err != nil {
			busy = append(busy, n)
		}
	}
	if len(busy) == 0 {
		return nil
	}
	args := append([]string{cryptRoot, computeCryptPrefix(b.cfg.Name), compute.CryptFile, "close"}, busy...)
	if _, err := computeCryptSh(ctx, node, nil, computeCryptReleaseSh, args...); err != nil {
		return fmt.Errorf("release the encrypted disk: %w", err)
	}
	b.logf("released the busy encrypted disk mappings lazily: %s", strings.Join(busy, ", "))
	return nil
}

// sweepCrypt releases, on the instance's node, the mapping and loop device
// of every encrypted disk of the instance but those of the disks in keep
// (claims) whose loop device is still on an image the node has (#2536): a
// node stopped or deleted with disks open (the mappings and loop devices
// are the Docker VM kernel's, not the node's), or a run that ended before
// it closed them, leaves them, and cryptOpenSh would mount a stale
// mapping of a disk's name in place of the disk. Up runs it before
// Compute Engine serves. It returns the device-mapper names released.
func (b *computeVMs) sweepCrypt(ctx context.Context, keep []string) ([]string, error) {
	node := b.cfg.ClusterName() + "-control-plane"
	if !nodeRunning(ctx, node) {
		return nil, nil
	}
	args := []string{cryptRoot, computeCryptPrefix(b.cfg.Name), compute.CryptFile, "sweep"}
	b.mu.Lock()
	for claim := range b.cryptNodes {
		keep = append(keep, claim)
	}
	b.mu.Unlock()
	for _, k := range keep {
		args = append(args, b.cryptName(k))
	}
	out, err := computeCryptSh(ctx, node, nil, computeCryptReleaseSh, args...)
	return strings.Fields(out), err
}

// releaseComputeDisks releases every open encrypted Compute Engine disk of
// the instance on its node, before `cloudburrow stop` or `delete` stops or
// deletes the node (#2536): each is unmounted (lazily while a VM's pod has
// it) and its mapping removed once nothing has it open, which frees its
// loop device. The disks' images stay in their claims; starting a VM opens
// them again. A node that is not running has none open.
func releaseComputeDisks(ctx context.Context, cfg config.Config) error {
	node := cfg.ClusterName() + "-control-plane"
	if !nodeRunning(ctx, node) {
		return nil
	}
	_, err := computeCryptSh(ctx, node, nil, computeCryptReleaseSh, cryptRoot, computeCryptPrefix(cfg.Name), compute.CryptFile, "release")
	return err
}

// computeCryptReleaseSh releases encrypted Compute Engine disks on the
// node (#2536). $1 is the mounts' directory, $2 the instance's
// device-mapper prefix (computeCryptPrefix), $3 the image's file name, $4
// the mode:
//   - release: every mapping of the instance;
//   - sweep NAME...: every mapping of the instance but those named whose
//     loop device's backing file is still there (not a former node's,
//     which the kernel names "... (deleted)" or from below the node's gone
//     /var volume);
//   - close NAME...: those mappings (cryptCloseSh having tried for a
//     minute).
//
// Only mappings named for the instance (the prefix, 24 hex digits, then
// "-src" or "-new" or nothing; never AlloyDB's "<prefix>adb-...") are
// touched, and in release and sweep only those whose loop device's
// backing file is a disk image (the file name, or rekey's .new); a loop
// device is detached only while its backing file still is one. A mount
// busy is detached lazily, and a mapping still open is removed by the
// kernel once its last user closes it (dmsetup's deferred removal: a
// VM's pod's mount goes with the pod). The loop device, set to clear
// itself when its mapping goes (cryptOpenSh), is detached as well, so
// none outlives its disk. It prints the names it releases.
// CLOUDBURROW_SYSFS stands in for /sys in the unit tests.
const computeCryptReleaseSh = `root=$1; prefix=$2; file=$3; mode=$4; shift 4
keep=" $* "; rc=0; sys=${CLOUDBURROW_SYSFS:-/sys}
ours() {
  rest=${1#"$prefix"}
  [ "$rest" != "$1" ] || return 1
  case $rest in *-src|*-new) rest=${rest%????};; esac
  [ ${#rest} -eq 24 ] || return 1
  case $rest in *[!0-9a-f]*) return 1;; esac
}
backing() { cat "$sys"/block/"$1"/loop/backing_file 2>/dev/null; }
own_image() {
  bf=$(backing "$1") || return 1
  bf=${bf% (deleted)}
  case ${bf##*/} in "$file"|"$file".new) return 0;; esac
  return 1
}
live_image() {
  bf=$(backing "$1") || return 1
  case $bf in *" (deleted)") return 1;; esac
  [ -e "$bf" ]
}
loop_of() {
  dev=$(dmsetup table "$1" 2>/dev/null | awk '$3 == "crypt" { print $7; exit }')
  [ -n "$dev" ] || return 1
  l=$(readlink "$sys"/dev/block/"$dev" 2>/dev/null) || return 1
  l=${l##*/}
  case $l in loop[0-9]*) ;; *) return 1;; esac
  own_image "$l" || return 1
  echo "$l"
}
release() {
  mnt=$root/$1
  if mountpoint -q "$mnt" 2>/dev/null; then
    umount "$mnt" 2>/dev/null || umount -l "$mnt" || return 1
  fi
  rmdir "$mnt" 2>/dev/null
  if dmsetup info "$1" >/dev/null 2>&1; then
    dmsetup remove --noudevsync "$1" 2>/dev/null || dmsetup remove --noudevsync --deferred "$1" || return 1
  fi
  if [ -n "$2" ] && own_image "$2"; then losetup -d /dev/"$2" 2>/dev/null; fi
  return 0
}
case $mode in
release|sweep)
  for name in $(dmsetup ls --target crypt 2>/dev/null | awk '{ print $1 }'); do
    ours "$name" || continue
    loop=$(loop_of "$name") || continue
    if [ "$mode" = sweep ]; then
      case $keep in *" $name "*) live_image "$loop" && continue;; esac
    fi
    echo "$name"
    release "$name" "$loop" || rc=1
  done;;
close)
  for name; do
    ours "$name" || { echo "$name is not this instance's" >&2; rc=1; continue; }
    loop=$(loop_of "$name") || loop=
    echo "$name"
    release "$name" "$loop" || rc=1
  done;;
*) echo "mode $mode" >&2; exit 2;;
esac
exit $rc
`

// rekey leaves a claim whose files came from a source encrypted with from
// (or in the clear) encrypted with to (or in the clear), its image sizeGb.
func (b *computeVMs) rekey(ctx context.Context, claim string, sizeGb int64, from, to []byte) error {
	if from == nil && to == nil {
		return nil
	}
	node, dir, err := b.claimDir(ctx, claim)
	if err != nil {
		return err
	}
	_, has, err := b.cryptHeaderAt(ctx, node, dir)
	if err != nil {
		return err
	}
	if from != nil && to != nil && bytes.Equal(from, to) && has {
		return nil
	}
	if !has {
		from = nil // the files are in the clear (a blank disk, or a plain source)
	}
	base := b.cryptName(claim)
	src := dir
	if from != nil {
		src = cryptRoot + "/" + base + "-src"
		if err := b.openCrypt(ctx, node, dir, base+"-src", src, from); err != nil {
			return err
		}
		defer func() { _ = b.closeCrypt(context.Background(), node, base+"-src") }()
	}
	dst := dir
	if to != nil {
		if sizeGb <= 0 {
			sizeGb = 10
		}
		k, err := compute.CryptKey(to)
		if err != nil {
			return err
		}
		h, _ := compute.CryptHeader(to)
		dst = cryptRoot + "/" + base + "-new"
		if _, err := nodeSh(ctx, node, keyInput(k, h), cryptFormatSh, base+"-new", dir+"/"+compute.CryptFile+".new", dst,
			strconv.FormatInt(sizeGb<<30, 10)); err != nil {
			_ = b.closeCrypt(context.Background(), node, base+"-new")
			return fmt.Errorf("format the encrypted disk: %w", err)
		}
		defer func() { _ = b.closeCrypt(context.Background(), node, base+"-new") }()
	}
	// Copy the files across, then leave only the result in the claim.
	if _, err := nodeSh(ctx, node, nil, `set -e
cd "$1" && tar --numeric-owner --exclude=./`+compute.CryptFile+`* -cpf - . | tar --numeric-owner -xpf - -C "$2"
sync`, src, dst); err != nil {
		return fmt.Errorf("re-encrypt the disk: %w", err)
	}
	if to != nil {
		if err := b.closeCrypt(ctx, node, base+"-new"); err != nil {
			return err
		}
		if from != nil {
			if err := b.closeCrypt(ctx, node, base+"-src"); err != nil {
				return err
			}
		}
		_, err = nodeSh(ctx, node, nil, `set -e
cd "$1" && find . -mindepth 1 -maxdepth 1 ! -name `+compute.CryptFile+`.new -exec rm -rf {} +
mv `+compute.CryptFile+`.new `+compute.CryptFile+` && sync`, dir)
		return err
	}
	if err := b.closeCrypt(ctx, node, base+"-src"); err != nil {
		return err
	}
	_, err = nodeSh(ctx, node, nil, `rm -f "$1" && sync`, dir+"/"+compute.CryptFile)
	return err
}

// SealDisk closes an open encrypted disk: unmounted from the node and
// unmapped, its claim ciphertext as ever.
func (b *computeVMs) SealDisk(ctx context.Context, d compute.DiskSpec) error {
	if (d.DataKey == nil && !d.Crypt) || d.Open {
		return nil
	}
	node := b.cryptNode(d.Key)
	if node == "" {
		n, _, err := b.claimDir(ctx, d.Key)
		if err != nil {
			return err
		}
		node = n
	}
	return b.closeCrypt(ctx, node, b.cryptName(d.Key))
}

// UnsealDisk opens an encrypted disk for a VM: its device mapped and
// mounted on the node at cryptMount, where the VM's pod mounts it. An
// encrypted disk whose key is not at hand (d.Crypt without d.DataKey,
// #2572) is used only while it is still open.
func (b *computeVMs) UnsealDisk(ctx context.Context, d compute.DiskSpec) error {
	if d.DataKey == nil {
		if !d.Crypt {
			return nil
		}
		node, open, err := b.cryptOpenOn(ctx, d.Key)
		if err != nil {
			return err
		}
		if !open {
			return fmt.Errorf("the encrypted disk %s is closed and its key is not at hand", d.Key)
		}
		b.setCryptNode(d.Key, node)
		return nil
	}
	if err := b.installer.Apply(ctx, pvcManifest(b.ns(), d.Key, d.SizeGb, "disk")); err != nil {
		return err
	}
	node, dir, err := b.claimDir(ctx, d.Key)
	if err != nil {
		return err
	}
	if _, has, err := b.cryptHeaderAt(ctx, node, dir); err != nil {
		return err
	} else if !has {
		// Files in the clear (a disk seeded before it had a key):
		// encrypted in place first.
		if err := b.rekey(ctx, d.Key, d.SizeGb, nil, d.DataKey); err != nil {
			return err
		}
	}
	if err := b.openCrypt(ctx, node, dir, b.cryptName(d.Key), b.cryptMount(d.Key), d.DataKey); err != nil {
		return err
	}
	b.setCryptNode(d.Key, node)
	return nil
}

// waitCluster reports whether the instance's cluster answers within
// limit (#2572: up starts Compute Engine while a stopped node starts
// again), once up is done restarting its API server (settled, #3430).
func (b *computeVMs) waitCluster(ctx context.Context, limit time.Duration) bool {
	if !waitSettled(ctx, b.settled) {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		if _, err := b.kubectl(ctx, "get", "namespace", b.ns(), "-o", "name"); err == nil {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Second):
		}
	}
}

func (b *computeVMs) setCryptNode(claim, node string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cryptNodes == nil {
		b.cryptNodes = map[string]string{}
	}
	b.cryptNodes[claim] = node
}

// cryptIsOpenSh is whether the mapping $1 is there and its file system
// mounted at $2: "open" or "closed".
const cryptIsOpenSh = `if dmsetup info "$1" >/dev/null 2>&1 && mountpoint -q "$2"; then echo open; else echo closed; fi`

// cryptOpenOn is the node of an encrypted disk's claim, and whether the
// disk is open there: its mapping in the kernel and mounted at cryptMount
// (#2572: a run that ended while the node and its VMs kept running).
func (b *computeVMs) cryptOpenOn(ctx context.Context, claim string) (string, bool, error) {
	node := b.cryptNode(claim)
	if node == "" {
		n, _, err := b.claimDir(ctx, claim)
		if err != nil {
			return "", false, err
		}
		node = n
	}
	out, err := computeCryptSh(ctx, node, nil, cryptIsOpenSh, b.cryptName(claim), b.cryptMount(claim))
	if err != nil {
		return "", false, err
	}
	return node, strings.TrimSpace(out) == "open", nil
}

func (b *computeVMs) cryptNode(claim string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cryptNodes[claim]
}

// growCrypt grows an encrypted disk's image (and its open device and file
// system) to its new size.
func (b *computeVMs) growCrypt(ctx context.Context, d compute.DiskSpec) error {
	node, dir, err := b.claimDir(ctx, d.Key)
	if err != nil {
		return err
	}
	_, err = nodeSh(ctx, node, nil, cryptGrowSh, b.cryptName(d.Key), dir+"/"+compute.CryptFile, strconv.FormatInt(d.SizeGb<<30, 10))
	return err
}

// cryptVolume is the pod volume of an open encrypted disk: the node's
// mount of its decrypted device.
func (b *computeVMs) cryptVolume(name string, d compute.DiskSpec) map[string]any {
	return map[string]any{"name": name, "hostPath": map[string]any{"path": b.cryptMount(d.Key), "type": "Directory"}}
}

// helperPod starts a pod with the claim mounted at /d (which binds it),
// waits for it and returns its name and a function that deletes it.
func (b *computeVMs) helperPod(ctx context.Context, claim string) (string, func(), error) {
	ref, err := b.ensureImage(ctx, compute.PublicImages[0])
	if err != nil {
		return "", nil, err
	}
	name := "bind-" + claim
	if len(name) > 63 {
		name = name[:63]
	}
	pod := map[string]any{"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": name, "namespace": b.ns(), "labels": map[string]string{k8s.OwnedLabel: k8s.OwnedValue, k8s.ServiceLabel: "compute"}},
		"spec": map[string]any{"restartPolicy": "Never", "automountServiceAccountToken": false, "terminationGracePeriodSeconds": 0,
			"containers": []any{map[string]any{"name": "bind", "image": ref, "imagePullPolicy": "Never",
				"command":      []string{"/bin/sh", "-c", "sleep 3600"},
				"volumeMounts": []any{map[string]any{"name": "d", "mountPath": "/d"}}}},
			"volumes": []any{map[string]any{"name": "d", "persistentVolumeClaim": map[string]any{"claimName": claim}}}}}
	m, _ := json.Marshal(pod)
	_, _ = b.kubectl(ctx, "delete", "pod", name, "--ignore-not-found", "--wait=true")
	if err := b.installer.Apply(ctx, string(m)); err != nil {
		return "", nil, err
	}
	done := func() {
		_, _ = b.kubectl(context.Background(), "delete", "pod", name, "--ignore-not-found", "--wait=true", "--timeout=2m")
	}
	if _, err := b.kubectl(ctx, "wait", "--for=condition=Ready", "pod/"+name, "--timeout=5m"); err != nil {
		done()
		return "", nil, fmt.Errorf("bind %s: %w", claim, err)
	}
	return name, done, nil
}

// waitSettled waits until settled (cluster.Component.Settled) is closed;
// false when ctx ends first. Services that start before the cluster and
// then use it in the background wait for it: the API server of a node that
// starts again answers, and goes away again when `up` restarts it with its
// Secret encryption (#3430). A nil settled is no wait.
func waitSettled(ctx context.Context, settled <-chan struct{}) bool {
	if settled == nil {
		return ctx.Err() == nil
	}
	select {
	case <-settled:
		return true
	case <-ctx.Done():
		return false
	}
}
