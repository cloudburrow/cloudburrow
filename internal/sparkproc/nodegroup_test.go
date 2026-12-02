package sparkproc

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeDocker puts a docker on PATH that answers inspect from
// dir/<container>.running and records kill in dir/killed.<container>.
func fakeDocker(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
d=` + dir + `
case "$1" in
inspect) n=$4; [ -f "$d/$n.running" ] || { echo "Error: No such object: $n"; exit 1; }; cat "$d/$n.running" ;;
kill) : > "$d/killed.$2" ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return dir
}

func setRunning(t *testing.T, dir, node string, running bool) {
	t.Helper()
	v := "false"
	if running {
		v = "true"
	}
	if err := os.WriteFile(filepath.Join(dir, node+".running"), []byte(v+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestDriverOnFirstRunningMaster (#2296): a High Availability cluster's
// job driver runs in the network of the first running master, a driver
// node group's on its node, other clusters' in a container of their own.
func TestDriverOnFirstRunningMaster(t *testing.T) {
	dir := fakeDocker(t)
	ctx := context.Background()
	c := &Cluster{d: &Docker{}, spec: ClusterSpec{Name: "ha", Masters: 3}, master: "cb-ha-m", network: "cb-ha-net"}
	setRunning(t, dir, "cb-ha-m", true)
	setRunning(t, dir, "cb-ha-m-1", true)
	setRunning(t, dir, "cb-ha-m-2", true)
	args, host, node := c.driverNodeNetwork(ctx, Job{}, "cb-ha-d-1")
	if host != "ha-m-0" || node != "cb-ha-m" || strings.Join(args, " ") != "--network container:cb-ha-m" {
		t.Errorf("all masters running: %q %s %s", args, host, node)
	}
	setRunning(t, dir, "cb-ha-m", false)
	if args, host, node = c.driverNodeNetwork(ctx, Job{}, "cb-ha-d-1"); host != "ha-m-1" || node != "cb-ha-m-1" || args[1] != "container:cb-ha-m-1" {
		t.Errorf("-m-0 stopped: %q %s %s", args, host, node)
	}
	setRunning(t, dir, "cb-ha-m-1", false)
	if _, host, node = c.driverNodeNetwork(ctx, Job{}, "cb-ha-d-1"); host != "ha-m-2" || node != "cb-ha-m-2" {
		t.Errorf("-m-0 and -m-1 stopped: %s %s", host, node)
	}
	c.groupNodes = map[string]string{"ha-ng-0": "cb-ha-ng-0"}
	if args, host, node = c.driverNodeNetwork(ctx, Job{DriverNode: "ha-ng-0"}, "cb-ha-d-1"); host != "ha-ng-0" || node != "cb-ha-ng-0" || args[1] != "container:cb-ha-ng-0" {
		t.Errorf("driver node: %q %s %s", args, host, node)
	}
	one := &Cluster{d: &Docker{}, spec: ClusterSpec{Name: "one", Masters: 1}, master: "cb-one-m", network: "cb-one-net"}
	if args, host, node = one.driverNodeNetwork(ctx, Job{}, "cb-one-d-1"); host != "cb-one-d-1" || node != "" || strings.Join(args, " ") != "--hostname cb-one-d-1 --network cb-one-net" {
		t.Errorf("a standard cluster: %q %s %s", args, host, node)
	}
}

// TestWatchDriverNode (#2296): a driver ends when its node stops, and the
// job's error says a signal ended it.
func TestWatchDriverNode(t *testing.T) {
	dir := fakeDocker(t)
	c := &Cluster{d: &Docker{}, spec: ClusterSpec{Name: "ha", Masters: 3}}
	setRunning(t, dir, "node-a", true)
	if stopped := c.watchDriverNode("node-a", "drv-a")(); stopped {
		t.Error("a running node reported stopped")
	}
	done := c.watchDriverNode("node-a", "drv-b")
	setRunning(t, dir, "node-a", false)
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "killed.drv-b")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the driver was not killed once its node stopped")
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !done() {
		t.Error("watchDriverNode: the node's stop not reported")
	}
	// The driver ended before a poll: its node's state once it ended.
	setRunning(t, dir, "node-c", true)
	done = c.watchDriverNode("node-c", "drv-c")
	setRunning(t, dir, "node-c", false)
	if !done() {
		t.Error("a node stopped before the first poll not reported")
	}
	if c.watchDriverNode("", "drv-d")() {
		t.Error("no node: reported stopped")
	}
	if got := driverNodeStopped(137); got != "Driver received SIGTERM/SIGKILL signal and exited with 137 code" {
		t.Errorf("driverNodeStopped = %q", got)
	}
}
