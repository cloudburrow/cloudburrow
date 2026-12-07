package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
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

// keep reports a dead sink only once it has stayed down for sinkGrace,
// longer than a node's `docker stop` takes, and again each sinkGrace while
// it stays down; a sink back up starts the count again.
func TestSinkWatchReportsASinkDownPastAStop2641(t *testing.T) {
	t.Parallel()
	var s sinkWatch
	t0 := time.Unix(1_800_000_000, 0)
	at := func(d time.Duration) time.Time { return t0.Add(d) }
	for _, c := range []struct {
		down bool
		at   time.Duration
		want bool
	}{
		{true, 0, false},
		{true, 30 * time.Second, false},
		{false, 33 * time.Second, false}, // back up: a restart, not a death
		{true, 36 * time.Second, false},
		{true, 36*time.Second + sinkGrace - time.Second, false},
		{true, 36*time.Second + sinkGrace, true},
		{true, 36*time.Second + sinkGrace + 3*time.Second, false},
		{true, 36*time.Second + 2*sinkGrace, true},
	} {
		if got := s.report(c.down, at(c.at)); got != c.want {
			t.Errorf("down=%v at %s: reported %v, want %v", c.down, c.at, got, c.want)
		}
	}
	if sinkGrace <= 30*time.Second {
		t.Errorf("sinkGrace %s is not longer than the move's docker stop -t 30", sinkGrace)
	}
}
