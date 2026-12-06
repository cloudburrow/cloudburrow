package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// An AlloyDB server of a cluster with a customer-managed key (#2313) keeps
// its data encrypted at all times, as a Compute Engine disk with a key does
// (computeseal.go): its volume is compute.CryptFile, a dm-crypt image
// (aes-xts-plain64) on the kind node under alloyDBCryptStore, which the
// node's kernel opens while the server runs and mounts under cryptRoot,
// where the server's pod mounts it (hostPath) in place of a claim. Every
// block PostgreSQL writes, its WAL archive and continuous backup bases
// included, reaches this machine's disk encrypted. The dm-crypt key is
// derived from ServerSpec.DataKey (the cluster's data key, which Cloud KMS
// unwraps) and goes to dmsetup's standard input only. Stop and Remove
// close the device, so while the key is disabled the server's files are
// ciphertext alone.

// alloyDBCryptStore is the node directory of the encrypted servers' images.
const alloyDBCryptStore = "/var/lib/cloudburrow-alloydb"

// An encrypted server's volume is a sparse image, which takes on disk only
// the blocks written. It starts at alloyDBVolumeInitial (10 GiB, or the
// instance's --alloydb-volume-initial-mib) and grows on its own, online, as
// AlloyDB's storage does: every alloyDBGrowEvery its file system is read,
// and once less than alloyDBGrowFree of it, or alloyDBGrowFreeMin, is free
// (room for what PostgreSQL writes before the next look) it is doubled (the image
// extended, the loop device and the dm-crypt mapping reloaded, the ext4
// file system resized while mounted), up to alloyDBVolumeMax: Google's
// default storage quota, 16 TiB a cluster (docs re-read 2026-11-30:
// <https://docs.cloud.google.com/alloydb/quotas>; 128 TiB is the most it
// can be raised to, which this instance does not serve), less 1 MiB, as an
// ext4 file on the node holds at most 16 TiB. UNVERIFIED (docs re-read
// 2026-11-30: <https://docs.cloud.google.com/alloydb/quotas>) as to the
// steps: Google says storage "auto scales", not how.
const (
	alloyDBVolumeInitial = 10 << 30
	alloyDBVolumeMax     = 16<<40 - 1<<20
	alloyDBGrowFree      = 0.2
	alloyDBGrowFreeMin   = 256 << 20
)

// alloyDBGrowEvery is how often an open volume's use is read.
var alloyDBGrowEvery = 3 * time.Second

func (e *alloyDBEngine) volumeInitial() int64 {
	if m := e.cfg.AlloyDB.VolumeInitialMiB; m > 0 {
		return int64(m) << 20
	}
	return alloyDBVolumeInitial
}

// alloyDBGrowTo is the size a volume of size bytes, used bytes of it,
// grows to, or 0 while it has room.
func alloyDBGrowTo(size, used int64) int64 {
	if size <= 0 || size >= alloyDBVolumeMax || size-used >= max(int64(alloyDBGrowFree*float64(size)), alloyDBGrowFreeMin) {
		return 0
	}
	return min(size*2, alloyDBVolumeMax)
}

// volumeUse is the size and use, in bytes, of the file system mounted at
// mnt on the node.
func (e *alloyDBEngine) volumeUse(ctx context.Context, mnt string) (size, used int64, err error) {
	out, err := nodeSh(ctx, e.cryptNode(), nil, `df -B1 --output=size,used "$1" | tail -n 1`, mnt)
	if err != nil {
		return 0, 0, err
	}
	f := strings.Fields(string(out))
	if len(f) != 2 {
		return 0, 0, fmt.Errorf("df of %s: %q", mnt, out)
	}
	if size, err = strconv.ParseInt(f[0], 10, 64); err == nil {
		used, err = strconv.ParseInt(f[1], 10, 64)
	}
	return size, used, err
}

// imageSize is the size of server's file system as its image holds it.
func (e *alloyDBEngine) imageSize(ctx context.Context, img string) (int64, error) {
	out, err := nodeSh(ctx, e.cryptNode(), nil, `stat -c %s "$1"`, img)
	if err != nil {
		return 0, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	return n - 4096, err
}

// growVolume grows server's open volume once if too little of it is free,
// and reports the new size (0 when it had room).
func (e *alloyDBEngine) growVolume(ctx context.Context, server string) (int64, error) {
	name, _, img, mnt := e.cryptPaths(server)
	_, used, err := e.volumeUse(ctx, mnt)
	if err != nil {
		return 0, err
	}
	size, err := e.imageSize(ctx, img)
	if err != nil {
		return 0, err
	}
	to := alloyDBGrowTo(size, used)
	if to == 0 {
		return 0, nil
	}
	if _, err := nodeSh(ctx, e.cryptNode(), nil, cryptGrowSh, name, img, strconv.FormatInt(to, 10)); err != nil {
		return 0, fmt.Errorf("grow the encrypted volume of %s to %d bytes: %w", server, to, err)
	}
	e.logf("AlloyDB server %s: its encrypted volume grew from %d to %d MiB (%d MiB used)", server, size>>20, to>>20, used>>20)
	return to, nil
}

// watchVolume grows server's open volume as it fills, until closeVolume.
func (e *alloyDBEngine) watchVolume(server string) {
	ctx, cancel := context.WithCancel(context.Background())
	e.mu.Lock()
	if stop := e.growers[server]; stop != nil {
		stop()
	}
	e.growers[server] = cancel
	e.mu.Unlock()
	go func() {
		t := time.NewTicker(alloyDBGrowEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			cctx, c := context.WithTimeout(ctx, time.Minute)
			if _, err := e.growVolume(cctx, server); err != nil && ctx.Err() == nil {
				e.logf("AlloyDB server %s: %v", server, err)
			}
			c()
		}
	}()
}

func (e *alloyDBEngine) unwatchVolume(server string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if stop := e.growers[server]; stop != nil {
		stop()
		delete(e.growers, server)
	}
}

var cryptNameRE = regexp.MustCompile(`[^a-z0-9-]`)

// cryptName is server's device-mapper name: unique across the instances
// sharing this machine's Docker VM, whose kernel names are global.
func (e *alloyDBEngine) cryptName(server string) string {
	h := sha256.Sum256([]byte(e.cfg.Name + "/alloydb/" + server))
	return alloyDBCryptPrefix(e.cfg.Name) + hex.EncodeToString(h[:12])
}

// alloyDBCryptPrefix starts the device-mapper name of each encrypted
// server of the instance (cryptName), 24 hex digits following it.
func alloyDBCryptPrefix(instance string) string {
	n := "cloudburrow-" + cryptNameRE.ReplaceAllString(strings.ToLower(instance), "-")
	if len(n) > 60 {
		n = n[:60]
	}
	return n + "-adb-"
}

func (e *alloyDBEngine) cryptNode() string { return e.cfg.ClusterName() + "-control-plane" }

// cryptPaths are server's image directory, image and mount on the node.
func (e *alloyDBEngine) cryptPaths(server string) (name, dir, img, mnt string) {
	name = e.cryptName(server)
	dir = alloyDBCryptStore + "/" + name
	return name, dir, dir + "/" + compute.CryptFile, cryptRoot + "/" + name
}

// openVolume opens spec's encrypted volume on the node, made empty on its
// first start, and returns where it is mounted; "" for a server whose
// cluster has no key.
func (e *alloyDBEngine) openVolume(ctx context.Context, spec alloydb.ServerSpec) (string, error) {
	if !spec.Encrypted {
		return "", nil
	}
	if len(spec.DataKey) != 32 {
		return "", fmt.Errorf("the server %s is encrypted with its cluster's customer-managed key, which cannot be used now", spec.Server)
	}
	e.volMu.Lock()
	defer e.volMu.Unlock()
	if e.opened == nil {
		e.opened = map[string]bool{}
	}
	e.opened[spec.Server] = true
	name, dir, img, mnt := e.cryptPaths(spec.Server)
	node := e.cryptNode()
	key, err := compute.CryptKey(spec.DataKey)
	if err != nil {
		return "", err
	}
	h, has, err := cryptHeaderOn(ctx, node, img)
	if err != nil {
		return "", err
	}
	if has {
		if err := compute.CheckCryptHeader(h, spec.DataKey); err != nil {
			return "", fmt.Errorf("the encrypted volume of %s: %w", spec.Server, err)
		}
		if _, err := nodeSh(ctx, node, keyInput(key), cryptOpenSh, name, img, mnt); err != nil {
			return "", fmt.Errorf("open the encrypted volume of %s: %w", spec.Server, err)
		}
		e.watchVolume(spec.Server)
		return mnt, nil
	}
	header, err := compute.CryptHeader(spec.DataKey)
	if err != nil {
		return "", err
	}
	if _, err := nodeSh(ctx, node, nil, `mkdir -p "$1"`, dir); err != nil {
		return "", err
	}
	if _, err := nodeSh(ctx, node, keyInput(key, header), cryptFormatSh, name, img, mnt, strconv.FormatInt(e.volumeInitial(), 10)); err != nil {
		_ = closeCrypt(context.Background(), node, name, mnt)
		return "", fmt.Errorf("make the encrypted volume of %s: %w", spec.Server, err)
	}
	e.logf("AlloyDB server %s: its volume is encrypted with its cluster's customer-managed key", spec.Server)
	e.watchVolume(spec.Server)
	return mnt, nil
}

// closeVolume unmounts and unmaps server's encrypted volume, if it is
// open; its image stays.
func (e *alloyDBEngine) closeVolume(ctx context.Context, server string) error {
	e.unwatchVolume(server)
	name, _, _, mnt := e.cryptPaths(server)
	return closeCrypt(ctx, e.cryptNode(), name, mnt)
}

// deleteVolume closes server's encrypted volume and deletes its image.
// A volume that will not close (still mounted after a minute) is released
// all the same (alloyDBCryptReleaseSh): unmounted lazily, its mapping
// removed by the kernel once nothing has it open, and its loop device
// with it, so none outlives the server (#2519).
func (e *alloyDBEngine) deleteVolume(ctx context.Context, server string) error {
	cerr := e.closeVolume(ctx, server)
	e.volMu.Lock()
	defer e.volMu.Unlock()
	delete(e.opened, server)
	name, _, _, _ := e.cryptPaths(server)
	if _, err := alloyDBCryptSh(ctx, e.cryptNode(), nil, alloyDBCryptReleaseSh,
		alloyDBCryptStore, cryptRoot, alloyDBCryptPrefix(e.cfg.Name), compute.CryptFile, "delete", name); err != nil {
		return errors.Join(cerr, fmt.Errorf("release the encrypted volume of %s: %w", server, err))
	}
	if cerr != nil {
		e.logf("AlloyDB server %s: its encrypted volume was released lazily: %v", server, cerr)
	}
	return nil
}

// alloyDBCryptSh runs an encrypted-volume script on the node; a variable
// for the unit tests.
var alloyDBCryptSh = nodeSh

// sweepVolumes releases, on the node, the mapping and loop device of every
// encrypted volume of this instance that no server in keep has open from
// this node's image, and deletes the images no server keeps (#2519): a
// deletion interrupted, a node stopped or deleted with its volumes open
// (the mappings and loop devices are the Docker VM kernel's, not the
// node's), leaves them. A volume this run opened is kept too. It returns
// the device-mapper names released or deleted.
func (e *alloyDBEngine) sweepVolumes(ctx context.Context, keep func() []string) ([]string, error) {
	kept := keep()
	e.volMu.Lock()
	defer e.volMu.Unlock()
	if !nodeRunning(ctx, e.cryptNode()) {
		return nil, nil
	}
	for s := range e.opened {
		kept = append(kept, s)
	}
	args := []string{alloyDBCryptStore, cryptRoot, alloyDBCryptPrefix(e.cfg.Name), compute.CryptFile, "sweep"}
	for _, s := range kept {
		args = append(args, e.cryptName(s))
	}
	out, err := alloyDBCryptSh(ctx, e.cryptNode(), nil, alloyDBCryptReleaseSh, args...)
	var gone []string
	seen := map[string]bool{}
	for _, n := range strings.Fields(out) {
		if !seen[n] {
			seen[n] = true
			gone = append(gone, n)
		}
	}
	return gone, err
}

// releaseAlloyDBVolumes releases every open encrypted AlloyDB volume of
// the instance on its node, before `cloudburrow stop` or `delete` stops
// or deletes the node (#2519): each is unmounted (lazily while a server's
// pod has it), and its mapping removed once nothing has it open, which
// frees its loop device. Their images stay; a next up opens them again. A
// node that is not running has none open.
func releaseAlloyDBVolumes(ctx context.Context, cfg config.Config) error {
	node := cfg.ClusterName() + "-control-plane"
	if !nodeRunning(ctx, node) {
		return nil
	}
	_, err := alloyDBCryptSh(ctx, node, nil, alloyDBCryptReleaseSh,
		alloyDBCryptStore, cryptRoot, alloyDBCryptPrefix(cfg.Name), compute.CryptFile, "release")
	return err
}

// alloyDBCryptReleaseSh releases encrypted AlloyDB volumes on the node
// (#2519). $1 is the images' directory, $2 the mounts', $3 the instance's
// device-mapper prefix (alloyDBCryptPrefix), $4 the image's file name, $5
// the mode:
//   - release: every mapping of the instance;
//   - sweep NAME...: every mapping of the instance but those named whose
//     loop device is on this node's own image (losetup -j matches the file
//     itself, not a former node's of the same path), then the images of
//     the instance not named and not mapped;
//   - delete NAME: NAME's mapping (closeCrypt having tried for a minute),
//     then its image.
//
// Only mappings named for the instance (the prefix and 24 hex digits)
// whose loop device's backing file is that name's own image are touched
// (the kernel names a former node's image, its /var volume gone, from
// below the volume: /lib/cloudburrow-alloydb/NAME/..., so the store's
// leading directories may be missing),
// and a loop device is detached only while its backing file is still that
// image: never another instance's. A mount busy is detached lazily, and a
// mapping still open is removed by the kernel once its last user closes it
// (dmsetup's deferred removal: the node's mounts go with the node). The
// loop device, set to clear itself when its mapping goes (cryptOpenSh),
// is detached as well, so none outlives its volume. It prints the names it
// releases or deletes. CLOUDBURROW_SYSFS stands in for /sys in the unit
// tests.
const alloyDBCryptReleaseSh = `store=$1; root=$2; prefix=$3; file=$4; mode=$5; shift 5
keep=" $* "; rc=0; sys=${CLOUDBURROW_SYSFS:-/sys}
ours() {
  rest=${1#"$prefix"}
  [ "$rest" != "$1" ] && [ ${#rest} -eq 24 ] || return 1
  case $rest in *[!0-9a-f]*) return 1;; esac
}
own_image() {
  bf=$(cat "$sys"/block/"$2"/loop/backing_file 2>/dev/null) || return 1
  bf=${bf% (deleted)}
  s=$store
  while :; do
    [ "$bf" = "$s/$1/$file" ] && return 0
    case ${s#/} in */*) s=/${s#/*/};; *) return 1;; esac
  done
}
loop_of() {
  dev=$(dmsetup table "$1" 2>/dev/null | awk '$3 == "crypt" { print $7; exit }')
  [ -n "$dev" ] || return 1
  l=$(readlink "$sys"/dev/block/"$dev" 2>/dev/null) || return 1
  l=${l##*/}
  case $l in loop[0-9]*) ;; *) return 1;; esac
  own_image "$1" "$l" || return 1
  echo "$l"
}
release() {
  mnt=$root/$1
  if mountpoint -q "$mnt" 2>/dev/null; then
    i=0
    until umount "$mnt" 2>/dev/null; do
      i=$((i+1))
      if [ $i -ge "$wait" ]; then umount -l "$mnt" || return 1; break; fi
      sleep 1
    done
  fi
  rmdir "$mnt" 2>/dev/null
  if dmsetup info "$1" >/dev/null 2>&1; then
    dmsetup remove --noudevsync "$1" 2>/dev/null || dmsetup remove --noudevsync --deferred "$1" || return 1
  fi
  if [ -n "$2" ] && own_image "$1" "$2"; then losetup -d /dev/"$2" 2>/dev/null; fi
  return 0
}
case $mode in
release|sweep)
  wait=0
  for name in $(dmsetup ls --target crypt 2>/dev/null | awk '{ print $1 }'); do
    ours "$name" || continue
    loop=$(loop_of "$name") || continue
    if [ "$mode" = sweep ]; then
      case $keep in
      *" $name "*)
        losetup -j "$store/$name/$file" -O NAME -n 2>/dev/null | awk -v l=/dev/"$loop" '$1 == l { f = 1 } END { exit !f }' && continue;;
      esac
    fi
    echo "$name"
    release "$name" "$loop" || rc=1
  done
  if [ "$mode" = sweep ]; then
    for d in "$store/$prefix"*; do
      [ -d "$d" ] || continue
      name=${d##*/}
      ours "$name" || continue
      case $keep in *" $name "*) continue;; esac
      dmsetup info "$name" >/dev/null 2>&1 && continue
      echo "$name"
      { rm -f "$d/$file" && rmdir "$d"; } || rc=1
    done
  fi;;
delete)
  name=$1; wait=5
  ours "$name" || { echo "$name is not this instance's" >&2; exit 1; }
  loop=$(loop_of "$name") || loop=
  release "$name" "$loop" || rc=1
  if [ $rc -eq 0 ] && [ -d "$store/$name" ]; then
    { rm -f "$store/$name/$file" && rmdir "$store/$name"; } || rc=1
  fi;;
*) echo "mode $mode" >&2; exit 2;;
esac
exit $rc
`

// sealedEntries is a dump directory whose files are sealed with dek as they
// are written and opened as they are read (alloydb.SealWriter).
type sealedEntries struct {
	dir dirEntries
	dek []byte
}

func (s sealedEntries) Add(name string, size int64, r io.Reader) error {
	p, err := s.dir.path(name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	w, err := alloydb.SealWriter(f, s.dek, name)
	var n int64
	if err == nil {
		if n, err = io.Copy(w, r); err == nil {
			err = w.Close()
		}
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n != size {
		err = fmt.Errorf("%s: wrote %d bytes, declared %d", name, n, size)
	}
	return err
}

func (s sealedEntries) Open(name string) (io.ReadCloser, error) {
	f, err := s.dir.Open(name)
	if err != nil {
		return nil, err
	}
	r, err := alloydb.OpenReader(f, s.dek, name)
	if err != nil {
		f.Close()
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{r, f}, nil
}

func (s sealedEntries) List(prefix string) []string { return s.dir.List(prefix) }

var _ alloydb.KeyedDumps = (*alloyDBEngine)(nil)

func (e *alloyDBEngine) DumpSealed(ctx context.Context, server, dir string, dek []byte) error {
	if len(dek) != 32 {
		return errors.New("a sealed dump needs a 256-bit data key")
	}
	return e.dump.archiver(e.target(server)).Export(ctx, sealedEntries{dirEntries(dir), dek})
}

func (e *alloyDBEngine) LoadSealed(ctx context.Context, server, dir string, dek []byte) error {
	if len(dek) != 32 {
		return errors.New("a sealed dump needs a 256-bit data key")
	}
	return e.dump.archiver(e.target(server)).Import(ctx, sealedEntries{dirEntries(dir), dek})
}

func (e *alloyDBEngine) RecoverToSealed(ctx context.Context, server string, at time.Time, dir string, dek []byte) error {
	if len(dek) != 32 {
		return errors.New("a sealed dump needs a 256-bit data key")
	}
	return e.dump.pgRecoverInto(ctx, e.target(server), at, sealedEntries{dirEntries(dir), dek})
}
