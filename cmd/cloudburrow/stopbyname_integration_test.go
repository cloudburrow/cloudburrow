//go:build integration

package main

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/dockergc"
)

// TestStopByNameWithoutStateDir is #2576 end to end, with two real
// instances, each started with a --state-dir of its own. `stop --name a`
// without --state-dir must end a's up as well as stop its cluster, and
// leave b's alone; a --state-dir that is not b's must refuse and touch
// nothing; `delete --name b` without --state-dir must end b's up and
// delete its cluster.
//
// CLOUDBURROW_TEST_NAME_PREFIX names the instances (<prefix>-a and
// <prefix>-b), so a shared machine can reserve them first;
// CLOUDBURROW_TEST_PORT_BASE pins the first's port base (the second's is
// 100 above).
func TestStopByNameWithoutStateDir(t *testing.T) {
	bin := integrationCLI(t)
	prefix := os.Getenv("CLOUDBURROW_TEST_NAME_PREFIX")
	if prefix == "" {
		prefix = fmt.Sprintf("sn%d", time.Now().UnixNano()%1e6)
	}
	base := 20000 + int(time.Now().UnixNano()%110)*100
	if v, err := strconv.Atoi(os.Getenv("CLOUDBURROW_TEST_PORT_BASE")); err == nil {
		base = v
	}
	type instance struct {
		name, stateDir string
		base           int
	}
	a := instance{prefix + "-a", t.TempDir(), base}
	b := instance{prefix + "-b", t.TempDir(), base + 100}
	ports := func(in instance) []string {
		return []string{"--port-base", strconv.Itoa(in.base),
			"--cloudsql-connector", "127.0.0.1:" + strconv.Itoa(in.base+95),
			"--alloydb-connector", "127.0.0.1:" + strconv.Itoa(in.base+96)}
	}
	full := func(in instance) []string {
		return append([]string{"--name", in.name, "--state-dir", in.stateDir,
			"--services", "secretmanager", "--mode", "ephemeral"}, ports(in)...)
	}
	for _, in := range []instance{a, b} {
		t.Cleanup(func() {
			_ = exec.Command(bin, append([]string{"delete"}, full(in)...)...).Run()
			_ = exec.Command("kind", "delete", "cluster", "--name", dockergc.ClusterName(in.name)).Run()
		})
	}
	cb := func(args ...string) (string, error) {
		out, err := exec.Command(bin, args...).CombinedOutput()
		return string(out), err
	}
	upPID := func(in instance) int {
		t.Helper()
		cfg, err := config.Load(config.Options{Args: full(in)})
		if err != nil {
			t.Fatal(err)
		}
		info, ok := running(cfg)
		if !ok {
			t.Fatalf("%s has no running up", in.name)
		}
		return info.PID
	}
	alive := func(pid int) bool { return exec.Command("kill", "-0", strconv.Itoa(pid)).Run() == nil }
	clusterRunning := func(in instance) bool {
		out, _ := exec.Command("docker", "ps", "--filter", "label=io.x-k8s.kind.cluster="+dockergc.ClusterName(in.name), "-q").Output()
		return strings.TrimSpace(string(out)) != ""
	}
	clusterExists := func(in instance) bool {
		out, _ := exec.Command("docker", "ps", "-a", "--filter", "label=io.x-k8s.kind.cluster="+dockergc.ClusterName(in.name), "-q").Output()
		return strings.TrimSpace(string(out)) != ""
	}
	// exited waits a little for a signalled process to be reaped.
	exited := func(pid int) bool {
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
			if !alive(pid) {
				return true
			}
		}
		return false
	}

	for _, in := range []instance{a, b} {
		if out, err := cb(append([]string{"up", "--detach", "--detach-timeout", "20m"}, full(in)...)...); err != nil {
			t.Fatalf("up %s: %v\n%s", in.name, err, out)
		}
	}
	pidA, pidB := upPID(a), upPID(b)

	// The issue's command: --name, and the ports, but no --state-dir.
	out, err := cb(append([]string{"stop", "--name", a.name}, ports(a)...)...)
	if err != nil {
		t.Fatalf("stop --name %s: %v\n%s", a.name, err, out)
	}
	if !exited(pidA) {
		t.Errorf("stop --name %s reported success but its up (pid %d) still runs:\n%s", a.name, pidA, out)
	}
	if clusterRunning(a) {
		t.Errorf("stop --name %s left its cluster running:\n%s", a.name, out)
	}
	if !strings.Contains(out, "runs with state directory "+a.stateDir) || !strings.Contains(out, fmt.Sprintf("stopped cloudburrow up (pid %d)", pidA)) {
		t.Errorf("stop --name %s said:\n%s", a.name, out)
	}
	if !alive(pidB) || !clusterRunning(b) {
		t.Fatalf("stopping %s stopped %s too", a.name, b.name)
	}

	// Another --state-dir than b's: refused, nothing touched.
	out, err = cb(append([]string{"stop", "--name", b.name, "--state-dir", t.TempDir()}, ports(b)...)...)
	if err == nil || !strings.Contains(out, "Nothing was stopped") || !strings.Contains(out, b.stateDir) {
		t.Errorf("stop with another --state-dir than b's = %v:\n%s", err, out)
	}
	if !alive(pidB) || !clusterRunning(b) {
		t.Fatalf("a refused stop stopped %s", b.name)
	}

	// delete, too, finds b's up without --state-dir.
	out, err = cb(append([]string{"delete", "--name", b.name}, ports(b)...)...)
	if err != nil {
		t.Fatalf("delete --name %s: %v\n%s", b.name, err, out)
	}
	if !exited(pidB) {
		t.Errorf("delete --name %s left its up (pid %d) running:\n%s", b.name, pidB, out)
	}
	if clusterExists(b) {
		t.Errorf("delete --name %s left its cluster:\n%s", b.name, out)
	}
}
