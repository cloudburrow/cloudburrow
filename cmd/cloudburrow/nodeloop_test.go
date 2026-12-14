package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Every node script that attaches an image to a loop device goes through
// loop_attach, which makes a loop device's missing node first (main run
// 49198198654: "device node /dev/loop8 (7:8) is lost").
func TestNodeScriptsAttachThroughLoopAttach(t *testing.T) {
	for name, sh := range map[string]string{"kafka open": kafkaDiskOpenSh, "crypt open": cryptOpenSh, "crypt format": cryptFormatSh} {
		if !strings.HasPrefix(sh, nodeLoopAttachFn) || !strings.Contains(sh, `loop=$(loop_attach "$img")`) {
			t.Errorf("%s does not attach its image with loop_attach", name)
		}
		if strings.Count(sh, "losetup -f --show") != strings.Count(nodeLoopAttachFn, "losetup -f --show") {
			t.Errorf("%s runs losetup -f --show outside loop_attach", name)
		}
		if out, err := exec.Command("sh", "-n", "-c", sh).CombinedOutput(); err != nil {
			t.Errorf("%s: %v: %s", name, err, out)
		}
	}
}

// loop_attach makes the node of the device losetup -f names when the node
// is missing, attaches the image there and prints the device; when another
// takes the device first, it asks again.
func TestLoopAttachMakesTheLostNode(t *testing.T) {
	bin := t.TempDir()
	log := filepath.Join(t.TempDir(), "calls")
	fake := func(name, body string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\necho \""+name+" $*\" >> "+log+"\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The first free device, loop908, has no node and is taken by another
	// node before the attach; loop909 is next (numbers no runner has, so
	// neither has a node).
	fake("losetup", `n=$(grep -c '^losetup -f$' `+log+`)
if [ "$1" = -f ] && [ $# = 1 ]; then
  d=/dev/loop$((907 + n))
  echo "losetup: device node $d (7:$((907 + n))) is lost. You may use mknod(1) to recover it." >&2
  echo "$d"
  exit 1
fi
[ "$1" = /dev/loop909 ] || exit 1
`)
	fake("mknod", "exit 0\n")
	fake("sleep", "exit 0\n")
	cmd := exec.Command("sh", "-c", nodeLoopAttachFn+`loop_attach /var/lib/x.img`)
	cmd.Env = append(os.Environ(), "PATH="+bin+":/usr/bin:/bin")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("loop_attach: %v: %s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "/dev/loop909" {
		t.Errorf("loop_attach printed %q, want /dev/loop909", got)
	}
	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"mknod /dev/loop908 b 7 908", "losetup /dev/loop908 /var/lib/x.img", "mknod /dev/loop909 b 7 909", "losetup /dev/loop909 /var/lib/x.img"} {
		if !strings.Contains(string(calls), want+"\n") {
			t.Errorf("no %q in the calls:\n%s", want, calls)
		}
	}
}
