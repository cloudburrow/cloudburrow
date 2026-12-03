package remotecompute

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/hostmount"
)

// TestStandInSparkTreesFollowThisMachine2209 runs, on the stand-in host over
// the session, the mounts a Dataproc cluster's nodes and a batch's Spark
// container make there (internal/sparkproc's remoteFS, through
// internal/hostmount's Tree): a running node's /etc/hosts, mounted alone
// from the cluster's volume, follows this machine's rewrite in place; a
// file added to its configuration directory here is there after a push;
// the event log a container writes on the host comes back here, where the
// Dataproc API reads it, and a Persistent History Server's copy written
// here goes there; deleting the cluster removes its volumes from the host.
// The image (CLOUDBURROW_TEST_REMOTE_IMAGE, busybox) stands in for the
// Spark image and the kind node image both.
func TestStandInSparkTreesFollowThisMachine2209(t *testing.T) {
	tg, sshConfig := standIn(t)
	image := os.Getenv(envRemoteImage)
	if image == "" {
		t.Skipf("%s names no image on the host", envRemoteImage)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	state := t.TempDir()
	const instance = "standin-sparktrees"
	s, err := Connect(ctx, Options{Target: tg, StateDir: state, Instance: instance, SSHConfig: sshConfig})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	t.Setenv("DOCKER_HOST", s.DockerHost())
	t.Setenv("DOCKER_CONTEXT", "")
	hostmount.SetRemote(&hostmount.Config{Instance: instance, StateDir: state, Helper: image})
	defer hostmount.SetRemote(nil)
	node := "cb-dpc-standin-m-" + time.Now().Format("150405")
	var volumes []string
	defer func() {
		_, _ = s.docker(context.Background(), "rm", "-f", "-v", node)
		for _, v := range volumes {
			_, _ = s.docker(context.Background(), "volume", "rm", "-f", v)
		}
	}()
	dock := func(args ...string) string {
		t.Helper()
		out, err := s.docker(ctx, args...)
		if err != nil {
			t.Fatalf("docker %s: %v: %s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(out)
	}

	// The cluster's directory, on this machine only.
	dir := t.TempDir()
	for _, sub := range []string{"conf", "history"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o777); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "conf", "core-site.xml"), []byte("<configuration/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Run(ctx, "test -e "+shellQuote(dir)); err == nil {
		t.Fatalf("the host has %s already; the test needs a path only this machine has", dir)
	}
	root, err := hostmount.Tree(ctx, dir, "hosts", "history")
	if err != nil {
		t.Fatal(err)
	}
	volumes = append(volumes, root.Volume())
	hist, err := hostmount.Tree(ctx, filepath.Join(dir, "history"))
	if err != nil {
		t.Fatal(err)
	}
	volumes = append(volumes, hist.Volume())
	if err := root.WriteInPlace(ctx, "hosts", []byte("10.9.0.2\tstandin-m\n")); err != nil {
		t.Fatal(err)
	}

	args := append([]string{"run", "-d", "--name", node, "--network", "none"}, root.Sub("hosts", "/etc/hosts", true)...)
	args = append(args, root.Sub("conf", "/cb-conf", true)...)
	args = append(args, hist.Sub("", "/cb/history", false)...)
	dock(append(args, image, "sleep", "600")...)
	if got := dock("exec", node, "cat", "/etc/hosts"); got != "10.9.0.2\tstandin-m" {
		t.Fatalf("the node's /etc/hosts %q", got)
	}
	// A worker added: the running master's file is rewritten in place.
	if err := root.WriteInPlace(ctx, "hosts", []byte("10.9.0.2\tstandin-m\n10.9.0.5\tstandin-w-0\n")); err != nil {
		t.Fatal(err)
	}
	if got := dock("exec", node, "cat", "/etc/hosts"); got != "10.9.0.2\tstandin-m\n10.9.0.5\tstandin-w-0" {
		t.Fatalf("after the rewrite the node's /etc/hosts %q", got)
	}
	// A decommission's exclude file, written here, is there after a push.
	if err := os.WriteFile(filepath.Join(dir, "conf", "nodes_exclude"), []byte("standin-w-0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := root.Push(ctx); err != nil {
		t.Fatal(err)
	}
	if got := dock("exec", node, "cat", "/cb-conf/nodes_exclude"); got != "standin-w-0" {
		t.Fatalf("nodes_exclude on the node %q", got)
	}

	// A job's event log on the host comes back; a PHS copy written here goes.
	dock("exec", node, "sh", "-c", `echo '{"Event":"SparkListenerLogStart"}' > /cb/history/app-1`)
	if err := os.WriteFile(filepath.Join(dir, "history", "local-9"), []byte("copied to the PHS"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := hist.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "history", "app-1")); err != nil || !strings.Contains(string(b), "SparkListenerLogStart") {
		t.Fatalf("the event log came back as %q (%v)", b, err)
	}
	if got := dock("exec", node, "cat", "/cb/history/local-9"); got != "copied to the PHS" {
		t.Fatalf("the PHS copy on the host %q", got)
	}

	// The cluster deleted: its volumes go from the host.
	dock("rm", "-f", "-v", node)
	if err := hostmount.DropUnder(ctx, dir); err != nil {
		t.Fatal(err)
	}
	for _, v := range volumes {
		if _, err := s.docker(ctx, "volume", "inspect", v); err == nil {
			t.Errorf("the deleted cluster's volume %s is still on the host", v)
		}
	}
}
