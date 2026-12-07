package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// sinkCheck tells a dead sink from a node that is being stopped (#2641):
// `docker stop` has the node's systemd stop every process in it, the sink
// among them, while Docker still reports the node running. A move off a
// compute host stops its node that way, and the watch reported the sink
// down for a node that was going: while systemd stopped its units
// ("stopping") and after it handed PID 1 to systemd-shutdown ("offline").
func TestSinkCheckTellsAStoppingNodeFromADeadSink2641(t *testing.T) {
	t.Parallel()
	run := func(t *testing.T, pid int, systemState string) string {
		t.Helper()
		dir := t.TempDir()
		bin := filepath.Join(dir, "bin")
		if err := os.MkdirAll(bin, 0o755); err != nil {
			t.Fatal(err)
		}
		fake := "#!/bin/sh\n[ \"$*\" = is-system-running ] || exit 2\necho " + systemState + "\n"
		if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(fake), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(pid)), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", "-c", sinkCheck, "kindblock", dir)
		cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("sinkCheck: %v: %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	// A process that has exited: its PID is free.
	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	dead := gone.Process.Pid
	for _, c := range []struct {
		pid   int
		state string
		want  string
	}{
		{os.Getpid(), "running", ""},
		{os.Getpid(), "stopping", ""},
		{dead, "running", "SINKDOWN"},
		{dead, "degraded", "SINKDOWN"},
		{dead, "stopping", "NODESTOPPING"},
		{dead, "offline", "NODESTOPPING"},
		{dead, "maintenance", "SINKDOWN"},
	} {
		if got := run(t, c.pid, c.state); got != c.want {
			t.Errorf("sink pid %d, systemd %s: %q, want %q", c.pid, c.state, got, c.want)
		}
	}
}
