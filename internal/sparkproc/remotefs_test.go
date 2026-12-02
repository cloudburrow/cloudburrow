package sparkproc

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/hostmount"
)

// fakeHostDocker makes hostmount's docker CLI a script that logs each
// command line and answers as a Docker with no volumes yet; it returns
// the log's path. Its volumes keep their mount-id label.
func fakeHostDocker(t *testing.T, instance string) string {
	t.Helper()
	bin := t.TempDir()
	logf := filepath.Join(t.TempDir(), "docker.log")
	vols := t.TempDir()
	script := `#!/bin/sh
echo "$*" >> "` + logf + `"
case "$1 $2" in
"volume inspect")
	for last; do :; done
	[ -f "` + vols + `/$last" ] || exit 1
	case "$*" in *Mountpoint*) echo "/var/lib/docker/volumes/$last/_data"; exit 0 ;; esac
	cat "` + vols + `/$last"; exit 0 ;;
"volume create")
	id=""
	for a; do case "$a" in cloudburrow.dev/mount-id=*) id="${a#cloudburrow.dev/mount-id=}" ;; esac; last="$a"; done
	echo "$id" > "` + vols + `/$last"; exit 0 ;;
"volume ls") exit 0 ;;
esac
case "$1" in
create) echo helper-id ;;
cp) cat > /dev/null ;;
run) cat > /dev/null ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	hostmount.SetRemote(&hostmount.Config{Instance: instance, StateDir: t.TempDir(), Helper: "node-image", Docker: filepath.Join(bin, "docker")})
	t.Cleanup(func() { hostmount.SetRemote(nil) })
	return logf
}

// TestRemoteArgsLocalComputeUnchanged: with this machine's Docker every
// bind mount stays a bind mount.
func TestRemoteArgsLocalComputeUnchanged(t *testing.T) {
	hostmount.SetRemote(nil)
	d := &Docker{}
	in := []string{"run", "-d", "-v", "/x/node.sh:/cb/node.sh:ro", "img"}
	out, err := d.remoteArgs(context.Background(), in)
	if err != nil || strings.Join(out, " ") != strings.Join(in, " ") {
		t.Fatalf("%q %v", out, err)
	}
	if m, err := d.addTree(context.Background(), t.TempDir()); m != nil || err != nil {
		t.Fatalf("a tree with local compute: %v %v", m, err)
	}
}

// TestRemoteArgsMountTheClustersTrees2209: on a remote compute host a
// cluster node's every -v becomes a volume there: an entry of the cluster's
// directory (a file or a directory, read-only kept), the hosts file (left
// out of the pushes, written in place), the event logs (a tree of their
// own), a node's disk (a volume of its own, kept there), a jar elsewhere on
// this machine (read-only); a named volume and the image's command are left
// alone, and an exec pushes the trees first.
func TestRemoteArgsMountTheClustersTrees2209(t *testing.T) {
	logf := fakeHostDocker(t, "rfs")
	ctx := context.Background()
	d := &Docker{Instance: "rfs"}
	dir := t.TempDir()
	for _, sub := range []string{"conf", "history", "disks/c1/n-w-0", "warehouse"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o777); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"node.sh", "hosts", "conf/core-site.xml"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(f), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	jar := filepath.Join(t.TempDir(), "connector.jar")
	if err := os.WriteFile(jar, []byte("jar"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := &Cluster{d: d, dir: dir, addrs: &nodeAddrs{hosts: filepath.Join(dir, "hosts"), byAlias: map[string]uint32{}}}
	if err := c.remoteTrees(ctx); err != nil {
		t.Fatal(err)
	}
	root, hist := d.tree(dir), d.tree(filepath.Join(dir, "history"))
	if root == nil || hist == nil || root.Volume() == hist.Volume() {
		t.Fatalf("trees: root %v history %v", root, hist)
	}
	in := []string{"run", "-d", "--name", "n",
		"-v", filepath.Join(dir, "node.sh") + ":/cb/node.sh:ro",
		"-v", filepath.Join(dir, "conf") + ":/cb-conf:ro",
		"-v", filepath.Join(dir, "warehouse") + ":/cb-warehouse",
		"-v", filepath.Join(dir, "hosts") + ":/etc/hosts:ro",
		"-v", filepath.Join(dir, "history") + ":/cb/history",
		"-v", filepath.Join(dir, "disks/c1/n-w-0") + ":/hadoop",
		"-v", jar + ":/cb-connector/spark-bigquery.jar:ro",
		"-v", "named:/data",
		"--entrypoint", "/bin/bash", "img", "/cb/node.sh", "-v", "worker"}
	out, err := d.remoteArgs(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(out, " ")
	for _, want := range []string{
		"--mount type=volume,src=" + root.Volume() + ",dst=/cb/node.sh,volume-subpath=node.sh,readonly",
		"--mount type=volume,src=" + root.Volume() + ",dst=/cb-conf,volume-subpath=conf,readonly",
		"--mount type=volume,src=" + root.Volume() + ",dst=/cb-warehouse,volume-subpath=warehouse ",
		// Docker 27 refuses a volume-subpath at /etc/hosts: the file in the
		// volume's directory on the host is bound there.
		"-v /var/lib/docker/volumes/" + root.Volume() + "/_data/hosts:/etc/hosts:ro",
		"--mount type=volume,src=" + hist.Volume() + ",dst=/cb/history ",
		"-v named:/data",
		"img /cb/node.sh -v worker",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("args lack %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "-v "+dir) || strings.Contains(got, "-v "+jar) {
		t.Errorf("a bind mount of a path of this machine is left:\n%s", got)
	}
	var disk, connector string
	for i, a := range out {
		if a != "--mount" {
			continue
		}
		switch {
		case strings.Contains(out[i+1], "dst=/hadoop"):
			disk = out[i+1]
		case strings.Contains(out[i+1], "dst=/cb-connector/"):
			connector = out[i+1]
		}
	}
	if !strings.HasPrefix(disk, "type=volume,src=cb-mount-rfs-") || strings.Contains(disk, "readonly") || strings.Contains(disk, root.Volume()) {
		t.Errorf("the node's disk is mounted %q, want a writable volume of its own", disk)
	}
	if !strings.HasPrefix(connector, "type=volume,src=cb-mount-rfs-") || !strings.HasSuffix(connector, ",volume-subpath=connector.jar,readonly") {
		t.Errorf("the connector is mounted %q, want a read-only volume holding it", connector)
	}

	// The hosts file is never pushed (it is written in place), and neither
	// are the history and the disks, which are their own volumes.
	log, _ := os.ReadFile(logf)
	if err := os.WriteFile(filepath.Join(dir, "hosts"), []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := len(strings.Split(string(log), "\n"))
	if _, err := d.remoteArgs(ctx, []string{"exec", "n", "true"}); err != nil {
		t.Fatal(err)
	}
	log, _ = os.ReadFile(logf)
	after := strings.Split(string(log), "\n")[before-1:]
	for _, l := range after {
		if strings.HasPrefix(l, "cp ") || strings.HasPrefix(l, "create ") {
			t.Errorf("a change to the hosts file alone was pushed: %q", l)
		}
	}
	// A change of the directory's own files is pushed before an exec.
	if err := os.WriteFile(filepath.Join(dir, "conf", "nodes_exclude"), []byte("n-w-1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before = len(after) + before - 1
	if _, err := d.remoteArgs(ctx, []string{"exec", "n", "true"}); err != nil {
		t.Fatal(err)
	}
	log, _ = os.ReadFile(logf)
	if !strings.Contains(strings.Join(strings.Split(string(log), "\n")[before-1:], "\n"), "cp - helper-id:/d") {
		t.Errorf("a new file of the cluster's directory was not pushed before the exec:\n%s", log)
	}

	// The hosts file is rewritten in place on the host.
	c.addrs.byAlias["n-m"] = 10
	c.addrs.base = 0x0a000000
	if err := c.writeHostsLocked(); err != nil {
		t.Fatal(err)
	}
	log, _ = os.ReadFile(logf)
	if !strings.Contains(string(log), "run --rm -i --network none") || !strings.Contains(string(log), "src="+root.Volume()+",dst=/d --entrypoint /bin/sh node-image -c") {
		t.Errorf("the hosts file was not written in place on the host:\n%s", log)
	}

	// Delete's dropTree forgets the trees and the disk root under the
	// directory, and asks the host for their volumes.
	d.dropTree(ctx, dir)
	if d.tree(dir) != nil || d.tree(filepath.Join(dir, "history")) != nil {
		t.Error("the trees outlive the cluster")
	}
	if _, _, disk := d.resolve(filepath.Join(dir, "disks/c1/n-w-0")); disk {
		t.Error("the disk root outlives the cluster")
	}
	log, _ = os.ReadFile(logf)
	if !strings.Contains(string(log), "volume ls --filter label=io.cloudburrow.instance=rfs --filter label="+hostmount.MountPathLabel) {
		t.Errorf("Delete did not look up the cluster's volumes:\n%s", log)
	}
}

// TestBatchHistoryIsATree2209: a batch's event log directory is one tree,
// the one the instance's History Server mounts too, so both use one volume.
func TestBatchHistoryIsATree2209(t *testing.T) {
	fakeHostDocker(t, "rfs2")
	ctx := context.Background()
	d := &Docker{Instance: "rfs2", History: t.TempDir()}
	if _, err := d.addTree(ctx, d.History); err != nil {
		t.Fatal(err)
	}
	out, err := d.remoteArgs(ctx, []string{"run", "--name", "s", "-v", d.History + ":/cb-history", "img"})
	if err != nil {
		t.Fatal(err)
	}
	c := &Cluster{d: d, dir: t.TempDir(), history: d.History}
	if err := c.remoteTrees(ctx); err != nil {
		t.Fatal(err)
	}
	node, err := d.remoteArgs(ctx, []string{"run", "--name", "h", "-v", c.HistoryDir() + ":/cb/history", "img"})
	if err != nil {
		t.Fatal(err)
	}
	vol := "src=" + d.tree(d.History).Volume() + ","
	if !strings.Contains(strings.Join(out, " "), vol) || !strings.Contains(strings.Join(node, " "), vol) {
		t.Fatalf("the batch %q and the History Server %q do not share the event logs' volume", out, node)
	}
	// Deleting the History Server's cluster keeps the batches' tree.
	d.dropTree(ctx, c.dir)
	if d.tree(d.History) == nil {
		t.Fatal("the instance's History Server's deletion dropped the batches' event logs")
	}
	if err := d.SyncHistory(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestWaitForwarded2209: with local compute a published port is not
// waited for; with remote compute an address that never answers fails
// with the port named.
func TestWaitForwarded2209(t *testing.T) {
	hostmount.SetRemote(nil)
	if err := waitForwarded(context.Background(), "127.0.0.1:1"); err != nil {
		t.Fatal(err)
	}
	fakeHostDocker(t, "rfs3")
	old := forwardWait
	forwardWait = 300 * time.Millisecond
	defer func() { forwardWait = old }()
	if err := waitForwarded(context.Background(), "127.0.0.1:1"); err == nil || !strings.Contains(err.Error(), "127.0.0.1:1") {
		t.Fatalf("%v", err)
	}
}
