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

// newComputeCryptFake is cryptFake (alloydbcrypt2519_test.go) for
// computeCryptReleaseSh: the instance's Compute Engine prefix, and images
// in claim directories.
func newComputeCryptFake(t *testing.T, instance string) *cryptFake {
	f := newCryptFake(t, instance)
	f.prefix = computeCryptPrefix(instance)
	return f
}

// claimImage is the image of name in a claim directory of its own, as
// local-path names it.
func claimImage(f *cryptFake, name string) string {
	return f.store + "/pvc-" + name[len(name)-6:] + "_cloudburrow_disk-1/" + compute.CryptFile
}

func runComputeCrypt(f *cryptFake, mode string, names ...string) (string, error) {
	f.t.Helper()
	args := append([]string{"-c", computeCryptReleaseSh, "sh", f.root, f.prefix, compute.CryptFile, mode}, names...)
	out, err := exec.Command("sh", args...).Output()
	return string(out), err
}

// cloudburrow stop and delete release every open encrypted disk of the
// instance, rekey's mappings included, and only those whose loop device
// is on a disk image: never another instance's, nor AlloyDB's (#2536).
func TestComputeCryptRelease(t *testing.T) {
	f := newComputeCryptFake(t, "w2536")
	a, src, gone := f.name('a'), f.name('b')+"-src", f.name('d')
	other := computeCryptPrefix("w25360") + strings.Repeat("c", 24)
	adb := alloyDBCryptPrefix("w2536") + strings.Repeat("e", 24)
	f.mapping(a, 0, claimImage(f, a), true)
	f.mapping(src, 1, claimImage(f, src)+".new", true)
	f.mapping(other, 2, claimImage(f, other), false)
	f.mapping(adb, 3, claimImage(f, adb), false)
	// A former node's image, as the kernel names it once the node's /var
	// volume is gone.
	f.mapping(gone, 4, "/local-path-provisioner/pvc-x_cloudburrow_disk-2/"+compute.CryptFile+" (deleted)", false)
	f.mapping(f.name('f'), 5, "/var/lib/elsewhere/disk.img", false)
	f.mapping(f.prefix+"short", 6, claimImage(f, "short1"), false)
	out, err := runComputeCrypt(f, "release")
	if err != nil {
		t.Fatalf("release: %v\n%s", err, f.calls("dmsetup"))
	}
	if got, want := strings.Fields(out), []string{a, src, gone}; !reflect.DeepEqual(got, want) {
		t.Fatalf("released %q, want %q", got, want)
	}
	for _, n := range []string{other, adb, f.name('f'), f.prefix + "short"} {
		if !f.exists("table-" + n) {
			t.Errorf("%s was removed: not one of the instance's disk images", n)
		}
	}
	for _, n := range []string{a, src, gone} {
		if f.exists("table-"+n) || f.exists("mounted-"+n) {
			t.Errorf("the released %s is still mapped or mounted", n)
		}
	}
	if got, want := f.calls("losetup"), []string{"-d /dev/loop0", "-d /dev/loop1", "-d /dev/loop4"}; !reflect.DeepEqual(got, want) {
		t.Errorf("losetup calls %q, want %q", got, want)
	}
}

// up keeps the disks running instances have open on an image the node
// still has, and releases the rest: a stale mapping of a kept disk's name
// (a former node's image) included (#2536).
func TestComputeCryptSweep(t *testing.T) {
	f := newComputeCryptFake(t, "w2536")
	live, stale, unkept, missing := f.name('1'), f.name('2'), f.name('3'), f.name('4')
	liveImg := claimImage(f, live)
	if err := os.MkdirAll(filepath.Dir(liveImg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(liveImg, []byte("h\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.mapping(live, 0, liveImg, true)
	f.mapping(stale, 1, claimImage(f, stale)+" (deleted)", false)
	f.mapping(unkept, 2, claimImage(f, unkept), true)
	f.mapping(missing, 3, "/local-path-provisioner/pvc-y_cloudburrow_disk-4/"+compute.CryptFile, false)
	out, err := runComputeCrypt(f, "sweep", live, stale, missing)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	got := strings.Fields(out)
	sort.Strings(got)
	want := []string{stale, unkept, missing}
	sort.Strings(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("swept %q, want %q", got, want)
	}
	if !f.exists("table-"+live) || !f.exists("mounted-"+live) {
		t.Error("the live kept disk was released")
	}
	for _, n := range want {
		if f.exists("table-"+n) || f.exists("mounted-"+n) {
			t.Errorf("%s is still mapped or mounted", n)
		}
	}
}

// A disk still busy after cryptCloseSh's minute is released all the same:
// its mount lazily, its mapping deferred until its last user closes it;
// another instance's name is refused (#2536).
func TestComputeCryptCloseBusy(t *testing.T) {
	f := newComputeCryptFake(t, "w2536")
	n := f.name('e')
	f.mapping(n, 0, claimImage(f, n), true)
	f.write("busy-mount-"+n, "")
	f.write("busy-"+n, "")
	if out, err := runComputeCrypt(f, "close", n, n+"-new"); err != nil || strings.Fields(out)[0] != n {
		t.Fatalf("close: %q %v\n%q", out, err, f.calls("umount"))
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
	for _, bad := range []string{computeCryptPrefix("w25360") + strings.Repeat("f", 24), alloyDBCryptPrefix("w2536") + strings.Repeat("f", 24), n + "-old"} {
		if _, err := runComputeCrypt(f, "close", bad); err == nil {
			t.Errorf("close of %s, not this instance's disk, succeeded", bad)
		}
	}
}

// fakeComputeCryptSh replaces computeCryptSh and nodeSh's close for the
// Go side's tests: closes fail for the names in busy.
func fakeComputeCryptSh(t *testing.T, running bool) *[][]string {
	t.Helper()
	var calls [][]string
	oldSh, oldRun := computeCryptSh, nodeRunning
	t.Cleanup(func() { computeCryptSh, nodeRunning = oldSh, oldRun })
	nodeRunning = func(context.Context, string) bool { return running }
	computeCryptSh = func(_ context.Context, node string, _ io.Reader, script string, args ...string) (string, error) {
		if script != computeCryptReleaseSh {
			t.Errorf("script %q", script)
		}
		calls = append(calls, append([]string{node}, args...))
		return "x\ny\n", nil
	}
	return &calls
}

// sweepCrypt keeps the disks named and those this run opened; stop and
// delete release them all; neither runs on a node that is not running
// (#2536).
func TestComputeSweepCryptArgs(t *testing.T) {
	var cfg config.Config
	cfg.Name = "w2536"
	b := &computeVMs{cfg: cfg, cryptNodes: map[string]string{"disk-9": "n"}}
	calls := fakeComputeCryptSh(t, true)
	gone, err := b.sweepCrypt(context.Background(), []string{"disk-1"})
	if err != nil || !reflect.DeepEqual(gone, []string{"x", "y"}) {
		t.Fatalf("sweepCrypt = %q, %v", gone, err)
	}
	node := cfg.ClusterName() + "-control-plane"
	want := []string{node, cryptRoot, computeCryptPrefix("w2536"), compute.CryptFile, "sweep", b.cryptName("disk-1"), b.cryptName("disk-9")}
	if !reflect.DeepEqual((*calls)[0], want) {
		t.Errorf("sweep args %q, want %q", (*calls)[0], want)
	}
	if err := releaseComputeDisks(context.Background(), cfg); err != nil || !reflect.DeepEqual((*calls)[1], []string{node, cryptRoot, computeCryptPrefix("w2536"), compute.CryptFile, "release"}) {
		t.Errorf("release: %v %q", err, (*calls)[1])
	}

	calls = fakeComputeCryptSh(t, false)
	if err := releaseComputeDisks(context.Background(), cfg); err != nil || len(*calls) != 0 {
		t.Errorf("release on a stopped node: %v %q", err, *calls)
	}
	if g, err := b.sweepCrypt(context.Background(), nil); err != nil || g != nil || len(*calls) != 0 {
		t.Errorf("sweep on a stopped node: %q %v %q", g, err, *calls)
	}
}

// The script is valid sh; the prefix is cryptName's, and an AlloyDB name
// of the same instance is not one of its 24-hex-digit names.
func TestComputeCryptPrefix(t *testing.T) {
	if out, err := exec.Command("sh", "-n", "-c", computeCryptReleaseSh).CombinedOutput(); err != nil {
		t.Fatalf("sh -n: %v %s", err, out)
	}
	var cfg config.Config
	cfg.Name = "W_2536"
	b := &computeVMs{cfg: cfg}
	n := b.cryptName("disk-1")
	p := computeCryptPrefix(cfg.Name)
	if !strings.HasPrefix(n, p) || len(n) != len(p)+24 || p != "cloudburrow-w-2536-" {
		t.Errorf("cryptName %q, prefix %q", n, p)
	}
	if a := (&alloyDBEngine{cfg: cfg}).cryptName("alloydb-x"); len(strings.TrimPrefix(a, p)) == 24 {
		t.Errorf("AlloyDB's %q looks like a Compute Engine name", a)
	}
}
