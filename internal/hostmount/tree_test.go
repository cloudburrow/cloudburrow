package hostmount

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestTreeLocalComputeIsTheDirectory: with local compute a Tree's entries
// are bind mounts, Push and Sync do nothing, WriteInPlace writes the file.
func TestTreeLocalComputeIsTheDirectory(t *testing.T) {
	SetRemote(nil)
	ctx := context.Background()
	dir := t.TempDir()
	tr, err := Tree(ctx, dir, "hosts")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(tr.Sub("conf", "/cb-conf", true), " "); got != "-v "+filepath.Join(dir, "conf")+":/cb-conf:ro" {
		t.Fatalf("Sub %q", got)
	}
	if got := strings.Join(tr.Sub("", "/cb", false), " "); got != "-v "+dir+":/cb" {
		t.Fatalf("Sub of the root %q", got)
	}
	if err := tr.WriteInPlace(ctx, "hosts", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "hosts")); string(b) != "x" {
		t.Fatalf("hosts %q", b)
	}
	if tr.Push(ctx) != nil || tr.Sync(ctx) != nil || DropUnder(ctx, dir) != nil {
		t.Fatal("a local tree's Push, Sync or DropUnder did something")
	}
	if err := tr.WriteInPlace(ctx, "../escape", nil); err == nil {
		t.Fatal("WriteInPlace wrote outside the tree")
	}
}

// TestTreeOnTheHost2209 runs a Tree against this machine's own Docker, as
// TestVolumeCarriesThePath does (the remote flow is the same docker CLI
// over whichever socket DOCKER_HOST names): a Dataproc node's hosts file,
// mounted alone, follows WriteInPlace while the node runs; a file added to
// a mounted directory reaches it on Push; an event log a container writes
// comes back on Sync, a file written here since is kept and sent, and one
// the container removes goes; DropUnder removes the volumes of every path
// under the cluster's directory. The image (busybox or alpine:3.20, never
// pulled) stands in for the kind node image as the helper.
func TestTreeOnTheHost2209(t *testing.T) {
	image := "busybox:latest"
	if exec.Command("docker", "image", "inspect", image).Run() != nil {
		image = "alpine:3.20"
	}
	dockerWith(t, image)
	instance := "hmtree-" + randomHex(3)
	state := t.TempDir()
	SetRemote(&Config{Instance: instance, StateDir: state, Helper: image})
	defer SetRemote(nil)
	ctx := context.Background()
	node := "hmtree-node-" + randomHex(3)
	var volumes []string
	defer func() {
		_ = exec.Command("docker", "rm", "-f", "-v", node).Run()
		for _, v := range volumes {
			_ = exec.Command("docker", "volume", "rm", "-f", v).Run()
		}
	}()

	dir := t.TempDir()
	must(t, os.MkdirAll(filepath.Join(dir, "conf"), 0o755))
	must(t, os.MkdirAll(filepath.Join(dir, "history"), 0o777))
	must(t, os.WriteFile(filepath.Join(dir, "conf", "core-site.xml"), []byte("<core/>"), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, "hosts"), []byte("never pushed"), 0o644))
	root, err := Tree(ctx, dir, "hosts", "history")
	if err != nil {
		t.Fatal(err)
	}
	volumes = append(volumes, root.Volume())
	hist, err := Tree(ctx, filepath.Join(dir, "history"))
	if err != nil {
		t.Fatal(err)
	}
	volumes = append(volumes, hist.Volume())
	must(t, root.WriteInPlace(ctx, "hosts", []byte("10.0.0.2\tc-m\n")))

	args := append([]string{"run", "-d", "--name", node, "--network", "none"}, root.Sub("hosts", "/etc/hosts", true)...)
	args = append(args, root.Sub("conf", "/cb-conf", true)...)
	args = append(args, hist.Sub("", "/cb/history", false)...)
	run(t, append(args, image, "sleep", "300")...)
	if got := run(t, "exec", node, "cat", "/etc/hosts"); got != "10.0.0.2\tc-m" {
		t.Fatalf("the node's /etc/hosts %q", got)
	}
	// A node added: the running node's file changes, as a bind-mounted
	// file rewritten here would.
	must(t, root.WriteInPlace(ctx, "hosts", []byte("10.0.0.2\tc-m\n10.0.0.5\tc-w-0\n")))
	if got := run(t, "exec", node, "cat", "/etc/hosts"); got != "10.0.0.2\tc-m\n10.0.0.5\tc-w-0" {
		t.Fatalf("after WriteInPlace the node's /etc/hosts %q", got)
	}
	// A file added to a directory the node mounts: there after Push.
	must(t, os.WriteFile(filepath.Join(dir, "conf", "nodes_exclude"), []byte("c-w-1\n"), 0o644))
	must(t, root.Push(ctx))
	if got := run(t, "exec", node, "cat", "/cb-conf/nodes_exclude"); got != "c-w-1" {
		t.Fatalf("nodes_exclude on the node %q", got)
	}
	if got := run(t, "exec", node, "ls", "/cb-conf"); strings.Contains(got, "history") || strings.Contains(got, "hosts") {
		t.Fatalf("a left-out name is in the volume: %q", got)
	}

	// The node writes an event log; this machine writes a PHS's copy; Sync
	// brings the first here and sends the second there.
	run(t, "exec", node, "sh", "-c", "echo '{\"Event\":\"x\"}' > /cb/history/local-1")
	must(t, os.WriteFile(filepath.Join(dir, "history", "app-phs"), []byte("copied here"), 0o644))
	must(t, hist.Sync(ctx))
	if b, err := os.ReadFile(filepath.Join(dir, "history", "local-1")); err != nil || string(b) != "{\"Event\":\"x\"}\n" {
		t.Fatalf("the node's event log here: %q %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "history", "app-phs")); err != nil || string(b) != "copied here" {
		t.Fatalf("the copy written here: %q %v", b, err)
	}
	if got := run(t, "exec", node, "cat", "/cb/history/app-phs"); got != "copied here" {
		t.Fatalf("the copy on the node %q", got)
	}
	// The node removes a log: it goes here too.
	run(t, "exec", node, "rm", "/cb/history/local-1")
	must(t, hist.Sync(ctx))
	if _, err := os.Stat(filepath.Join(dir, "history", "local-1")); !os.IsNotExist(err) {
		t.Fatalf("a log the node removed is still here: %v", err)
	}

	if u := UsageOf(state); u.Volumes < 2 || u.Bytes < int64(len("copied here")) {
		t.Fatalf("usage %+v", u)
	}
	run(t, "rm", "-f", "-v", node)
	must(t, DropUnder(ctx, dir))
	for _, v := range volumes {
		if exec.Command("docker", "volume", "inspect", v).Run() == nil {
			t.Errorf("DropUnder left %s", v)
		}
	}
	if u := UsageOf(state); u.Volumes != 0 {
		t.Errorf("manifests left after DropUnder: %+v", u)
	}
}
