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
	n := "cloudburrow-" + cryptNameRE.ReplaceAllString(strings.ToLower(e.cfg.Name), "-")
	if len(n) > 60 {
		n = n[:60]
	}
	return n + "-adb-" + hex.EncodeToString(h[:12])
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
func (e *alloyDBEngine) deleteVolume(ctx context.Context, server string) error {
	if err := e.closeVolume(ctx, server); err != nil {
		return err
	}
	_, dir, img, _ := e.cryptPaths(server)
	_, err := nodeSh(ctx, e.cryptNode(), nil, `[ -d "$1" ] || exit 0; rm -f "$2" && rmdir "$1"`, dir, img)
	return err
}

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
