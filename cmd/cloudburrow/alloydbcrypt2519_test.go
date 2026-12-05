package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// cryptFake is a node for alloyDBCryptReleaseSh (#2519): fake dmsetup,
// losetup, mountpoint and umount on PATH, a fake sysfs, and real images
// and mounts directories, every call logged.
type cryptFake struct {
	t                     *testing.T
	dir, store, root, sys string
	prefix                string
}

const cryptFakeTools = `#!/bin/sh
f=$FAKE
echo "$(basename "$0") $*" >> "$f/log"
case $(basename "$0") in
dmsetup)
  case $1 in
  ls) [ -s "$f/dm" ] && cat "$f/dm" || echo "No devices found";;
  table) [ -e "$f/table-$2" ] || exit 1; cat "$f/table-$2";;
  info) [ -e "$f/table-$2" ];;
  remove)
    for a; do n=$a; done
    case " $* " in *" --deferred "*) touch "$f/deferred-$n"; exit 0;; esac
    [ -e "$f/busy-$n" ] && exit 1
    rm -f "$f/table-$n"; grep -v "^$n " "$f/dm" > "$f/dm.new"; mv "$f/dm.new" "$f/dm";;
  esac;;
losetup)
  case $1 in
  -j) n=$(basename "$(dirname "$2")"); [ -e "$f/j-$n" ] && cat "$f/j-$n"; exit 0;;
  -d) exit 0;;
  esac;;
mountpoint) [ -e "$f/mounted-$(basename "$2")" ];;
umount)
  for a; do m=$a; done
  [ "$1" = -l ] || [ ! -e "$f/busy-mount-$(basename "$m")" ] || exit 1
  rm -f "$f/mounted-$(basename "$m")";;
esac
`

func newCryptFake(t *testing.T, instance string) *cryptFake {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	d := t.TempDir()
	f := &cryptFake{t: t, dir: d, store: filepath.Join(d, "store"), root: filepath.Join(d, "root"), sys: filepath.Join(d, "sys"),
		prefix: alloyDBCryptPrefix(instance)}
	bin := filepath.Join(d, "bin")
	for _, p := range []string{bin, f.store, f.root, filepath.Join(f.sys, "dev", "block")} {
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, tool := range []string{"dmsetup", "losetup", "mountpoint", "umount"} {
		if err := os.WriteFile(filepath.Join(bin, tool), []byte(cryptFakeTools), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.write("dm", "")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE", d)
	t.Setenv("CLOUDBURROW_SYSFS", f.sys)
	return f
}

func (f *cryptFake) write(name, s string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(s), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *cryptFake) exists(name string) bool {
	_, err := os.Stat(filepath.Join(f.dir, name))
	return err == nil
}

// mapping makes the mapping name on loopN, backed by backing ("" for
// name's own image), with its image and, if mounted, its mount.
func (f *cryptFake) mapping(name string, n int, backing string, mounted bool) {
	f.t.Helper()
	loop := "loop" + string(rune('0'+n))
	if backing == "" {
		backing = f.store + "/" + name + "/" + compute.CryptFile
	}
	dm, _ := os.ReadFile(filepath.Join(f.dir, "dm"))
	f.write("dm", string(dm)+name+"\t(253:"+string(rune('0'+n))+")\n")
	f.write("table-"+name, "0 20971520 crypt aes-xts-plain64 0000000000000000 0 7:"+string(rune('0'+n))+" 8\n")
	blk := filepath.Join(f.sys, "block", loop, "loop")
	if err := os.MkdirAll(blk, 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blk, "backing_file"), []byte(backing+"\n"), 0o644); err != nil {
		f.t.Fatal(err)
	}
	_ = os.Symlink("../../devices/virtual/block/"+loop, filepath.Join(f.sys, "dev", "block", "7:"+string(rune('0'+n))))
	f.image(name)
	if mounted {
		if err := os.MkdirAll(filepath.Join(f.root, name), 0o755); err != nil {
			f.t.Fatal(err)
		}
		f.write("mounted-"+name, "")
	}
}

func (f *cryptFake) image(name string) {
	f.t.Helper()
	if err := os.MkdirAll(filepath.Join(f.store, name), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.store, name, compute.CryptFile), []byte("h\n"), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *cryptFake) run(mode string, names ...string) (string, error) {
	f.t.Helper()
	args := append([]string{"-c", alloyDBCryptReleaseSh, "sh", f.store, f.root, f.prefix, compute.CryptFile, mode}, names...)
	out, err := exec.Command("sh", args...).Output()
	return string(out), err
}

// calls are the logged calls of tool.
func (f *cryptFake) calls(tool string) []string {
	b, _ := os.ReadFile(filepath.Join(f.dir, "log"))
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, tool+" ") {
			out = append(out, strings.TrimPrefix(l, tool+" "))
		}
	}
	return out
}

func (f *cryptFake) name(c byte) string { return f.prefix + strings.Repeat(string(c), 24) }

// cloudburrow stop and delete release every open volume of the instance,
// and only those whose loop device is on the instance's own image
// (#2519).
func TestAlloyDBCryptRelease(t *testing.T) {
	f := newCryptFake(t, "w2519")
	a, d := f.name('a'), f.name('d')
	other := alloyDBCryptPrefix("w25190") + strings.Repeat("c", 24)
	f.mapping(a, 0, "", true)
	f.mapping(f.name('b'), 1, "/var/lib/elsewhere/disk", false)
	f.mapping(other, 2, "", false)
	f.mapping(d, 3, f.store+"/"+d+"/"+compute.CryptFile+" (deleted)", false)
	f.mapping(f.prefix+"short", 4, "", false)
	// A former node's image, as the kernel names it once the node's /var
	// volume is gone (seen on the Docker VM, 2026-12-05).
	g := f.name('9')
	f.mapping(g, 5, strings.TrimPrefix(f.store, filepath.Dir(f.store))+"/"+g+"/"+compute.CryptFile+" (deleted)", false)
	// Another directory's image of the same name is not the instance's.
	h := f.name('8')
	f.mapping(h, 6, "/elsewhere/"+h+"/"+compute.CryptFile, false)
	out, err := f.run("release")
	if err != nil {
		t.Fatalf("release: %v\n%s", err, f.calls("dmsetup"))
	}
	if got, want := strings.Fields(out), []string{a, d, g}; !reflect.DeepEqual(got, want) {
		t.Fatalf("released %q, want %q", got, want)
	}
	for _, n := range []string{f.name('b'), other, f.prefix + "short", h} {
		if !f.exists("table-" + n) {
			t.Errorf("%s was removed: not the instance's own image", n)
		}
	}
	if f.exists("table-"+a) || f.exists("table-"+d) || f.exists("mounted-"+a) {
		t.Errorf("a released volume is still mapped or mounted")
	}
	if got, want := f.calls("losetup"), []string{"-d /dev/loop0", "-d /dev/loop3", "-d /dev/loop5"}; !reflect.DeepEqual(got, want) {
		t.Errorf("losetup calls %q, want %q", got, want)
	}
	// Release keeps the images: a next up opens them again.
	if _, err := os.Stat(filepath.Join(f.store, a, compute.CryptFile)); err != nil {
		t.Errorf("release deleted an image: %v", err)
	}
}

// up keeps the kept servers' volumes open on this node's images and
// releases the rest: a stale mapping of a kept server's name (a former
// node's image) included; it deletes the images no server keeps (#2519).
func TestAlloyDBCryptSweep(t *testing.T) {
	f := newCryptFake(t, "w2519")
	live, stale, gone, img, keptImg := f.name('1'), f.name('2'), f.name('3'), f.name('4'), f.name('5')
	f.mapping(live, 0, "", true)
	f.write("j-"+live, "/dev/loop0\n")
	f.mapping(stale, 1, f.store+"/"+stale+"/"+compute.CryptFile+" (deleted)", false)
	f.mapping(gone, 2, "", true)
	f.image(img)
	f.image(keptImg)
	out, err := f.run("sweep", live, stale, keptImg)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	got := strings.Fields(out)
	sort.Strings(got)
	want := []string{stale, gone, gone, img}
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("swept %q, want %q", got, want)
	}
	if !f.exists("table-"+live) || !f.exists("mounted-"+live) {
		t.Error("the live kept volume was released")
	}
	if f.exists("table-"+stale) || f.exists("table-"+gone) || f.exists("mounted-"+gone) {
		t.Error("a stale or unkept volume is still mapped or mounted")
	}
	for n, keep := range map[string]bool{live: true, stale: true, keptImg: true, gone: false, img: false} {
		if _, err := os.Stat(filepath.Join(f.store, n)); (err == nil) != keep {
			t.Errorf("image of %s kept %v, want %v", n, err == nil, keep)
		}
	}
}

// A server's deletion releases its volume even while it stays busy: the
// mount lazily, the mapping deferred until its last user closes it; its
// image goes (#2519).
func TestAlloyDBCryptDeleteBusy(t *testing.T) {
	f := newCryptFake(t, "w2519")
	n := f.name('e')
	f.mapping(n, 0, "", true)
	f.write("busy-mount-"+n, "")
	f.write("busy-"+n, "")
	if _, err := f.run("delete", n); err != nil {
		t.Fatalf("delete: %v\n%q", err, f.calls("umount"))
	}
	if !f.exists("deferred-" + n) {
		t.Errorf("the busy mapping's removal was not deferred: %q", f.calls("dmsetup"))
	}
	if u := f.calls("umount"); len(u) == 0 || !strings.HasPrefix(u[len(u)-1], "-l ") {
		t.Errorf("the busy mount was not detached lazily: %q", u)
	}
	if got, want := f.calls("losetup"), []string{"-d /dev/loop0"}; !reflect.DeepEqual(got, want) {
		t.Errorf("losetup calls %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(f.store, n)); !os.IsNotExist(err) {
		t.Errorf("the image stays: %v", err)
	}
	// Another instance's name is refused.
	if _, err := f.run("delete", alloyDBCryptPrefix("w25190")+strings.Repeat("f", 24)); err == nil {
		t.Error("delete of another instance's volume succeeded")
	}
}

// sweepVolumes keeps the volumes this run opened as well as those named,
// and releaseAlloyDBVolumes does nothing on a node not running (#2519).
func TestAlloyDBSweepVolumesArgs(t *testing.T) {
	var cfg config.Config
	cfg.Name = "w2519"
	e := &alloyDBEngine{cfg: cfg, opened: map[string]bool{"alloydb-new": true}}
	var calls [][]string
	oldSh, oldRun := alloyDBCryptSh, nodeRunning
	t.Cleanup(func() { alloyDBCryptSh, nodeRunning = oldSh, oldRun })
	running := true
	nodeRunning = func(context.Context, string) bool { return running }
	alloyDBCryptSh = func(_ context.Context, node string, _ io.Reader, script string, args ...string) (string, error) {
		if script != alloyDBCryptReleaseSh {
			t.Errorf("script %q", script)
		}
		calls = append(calls, append([]string{node}, args...))
		return "x\nx\ny\n", nil
	}
	gone, err := e.sweepVolumes(context.Background(), func() []string { return []string{"alloydb-kept"} })
	if err != nil || !reflect.DeepEqual(gone, []string{"x", "y"}) {
		t.Fatalf("sweepVolumes = %q, %v", gone, err)
	}
	want := []string{cfg.ClusterName() + "-control-plane", alloyDBCryptStore, cryptRoot, alloyDBCryptPrefix("w2519"), compute.CryptFile,
		"sweep", e.cryptName("alloydb-kept"), e.cryptName("alloydb-new")}
	if !reflect.DeepEqual(calls[0], want) {
		t.Errorf("sweep args %q, want %q", calls[0], want)
	}
	if err := releaseAlloyDBVolumes(context.Background(), cfg); err != nil || calls[1][5] != "release" {
		t.Errorf("release: %v %q", err, calls[1])
	}
	running = false
	calls = nil
	if err := releaseAlloyDBVolumes(context.Background(), cfg); err != nil || len(calls) != 0 {
		t.Errorf("release on a stopped node: %v %q", err, calls)
	}
	if g, err := e.sweepVolumes(context.Background(), func() []string { return nil }); err != nil || g != nil || len(calls) != 0 {
		t.Errorf("sweep on a stopped node: %q %v %q", g, err, calls)
	}
}

// The script is valid sh, and the device-mapper prefix is cryptName's.
func TestAlloyDBCryptPrefix(t *testing.T) {
	if out, err := exec.Command("sh", "-n", "-c", alloyDBCryptReleaseSh).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v %s", err, out)
	}
	var cfg config.Config
	cfg.Name = "W_2519"
	e := &alloyDBEngine{cfg: cfg}
	n := e.cryptName("alloydb-x")
	if p := alloyDBCryptPrefix(cfg.Name); !strings.HasPrefix(n, p) || len(n) != len(p)+24 || p != "cloudburrow-w-2519-adb-" {
		t.Errorf("cryptName %q, prefix %q", n, p)
	}
}
