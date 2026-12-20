package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// physicalML3278 is an ephemeral instance's physically synced MYSQL_8_0
// replica, with cloudsql_vector on, as the provisioner makes its server
// once the instance's model gateway has built the version's ML image.
func physicalML3278(t *testing.T) (components.Backend, string) {
	t.Helper()
	img, _, ok := components.CloudSQLMySQLMLBuild("MYSQL_8_0")
	if !ok {
		t.Fatal("MYSQL_8_0 has no ML image")
	}
	old := sqlML
	sqlML = &cloudSQLML{servers: map[string]bool{}, images: map[string]string{"MYSQL_8_0": img}, failed: map[string]bool{}, url: "http://gw/tok"}
	t.Cleanup(func() { sqlML = old })
	spec := sqladmin.Spec{Name: "rep", Project: "p", DatabaseVersion: "MYSQL_8_0", MasterInstanceName: "src-rep", RootPassword: "pw",
		ExternalSyncStarted: true, Flags: []sqladmin.Flag{{Name: "cloudsql_vector", Value: "on"}},
		External: &sqladmin.ExternalSource{Host: "10.1.2.3", Port: 3306, User: "migrator", Password: "pw", Physical: true}}
	return (&sqlProvisioner{}).backend(spec), img
}

// TestPhysicalReplicaMLEntrypoint3278 (#3278): an ephemeral instance's
// physically synced MySQL replica on a Cloud SQL for MySQL ML image (every
// MySQL 8.0.36+ server's, #2732) starts through that image's entrypoint,
// cloudsql-ml-entrypoint.sh, which makes the Agent Platform integration's
// and the vector functions at every start; physicalWrapper used to exec
// docker-entrypoint.sh itself, so a replica restored from a source without
// the functions, and the instance its promotion made, had none. A server
// on an official image (MySQL 5.7, or before the ML image is built) keeps
// docker-entrypoint.sh, and MySQL 5.7 its open-files limit.
func TestPhysicalReplicaMLEntrypoint3278(t *testing.T) {
	b, img := physicalML3278(t)
	if b.Image != img || !components.IsCloudSQLMySQLMLImage(b.Image) {
		t.Fatalf("the replica's image %s, want the ML image %s", b.Image, img)
	}
	if len(b.Command) != 4 || b.Command[3] != "sh" {
		t.Fatalf("the replica's command: %q", b.Command)
	}
	cmd := b.Command[2]
	if !strings.Contains(cmd, `exec `+components.CloudSQLMySQLMLEntrypoint+` "$@"`) || strings.Contains(cmd, "docker-entrypoint.sh") {
		t.Errorf("the ML replica does not exec its image's entrypoint:\n%s", cmd)
	}
	for _, w := range []string{"mv " + physicalRestoredDir + " data", "--init-file=/var/lib/mysql/" + physicalInitFile} {
		if !strings.Contains(cmd, w) {
			t.Errorf("the ML replica's command lacks %q:\n%s", w, cmd)
		}
	}
	if b.Env["CLOUDSQL_VECTOR"] != "on" {
		t.Errorf("the ML replica's CLOUDSQL_VECTOR = %q", b.Env["CLOUDSQL_VECTOR"])
	}
	if a := strings.Join(b.Args, " "); !strings.HasPrefix(a, "mysqld ") || strings.Contains(a, "--init-file") {
		t.Errorf("the ML replica's arguments: %v", b.Args)
	}
	if got := physicalStart("MYSQL_8_0", img); got != cmd {
		t.Errorf("physicalStart(MYSQL_8_0, ML image) is not the replica's command:\n%s", got)
	}
	for v, image := range map[string]string{"MYSQL_8_0": components.CloudSQLVersionImages["MYSQL_8_0"], "MYSQL_5_7": components.CloudSQLVersionImages["MYSQL_5_7"]} {
		st := physicalStart(v, image)
		if !strings.Contains(st, `exec docker-entrypoint.sh "$@"`) || strings.Contains(st, components.CloudSQLMySQLMLEntrypoint) {
			t.Errorf("%s on %s:\n%s", v, image, st)
		}
		if got := strings.HasPrefix(st, "set -e\nulimit -n 1048576\n"); got != (v == "MYSQL_5_7") {
			t.Errorf("%s's open-files limit: %v\n%s", v, got, st)
		}
	}
}

// TestPhysicalReplicaMLEntrypointRuns3278 (#3278) runs the ML replica's
// command with /var/lib/mysql moved to a temporary directory and stand-ins
// for both entrypoints on PATH: with a restored copy ready, the copy is
// swapped in and the ML image's entrypoint, never docker-entrypoint.sh
// directly, starts mysqld with the backend's arguments and the restore's
// --init-file, which that entrypoint merges with its own; a later start,
// with nothing to swap, runs it again.
func TestPhysicalReplicaMLEntrypointRuns3278(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	lib := filepath.Join(dir, "lib")
	bin := filepath.Join(dir, "bin")
	out := filepath.Join(dir, "ran")
	for _, d := range []string{filepath.Join(lib, "data"), filepath.Join(lib, physicalRestoredDir), bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{components.CloudSQLMySQLMLEntrypoint, "docker-entrypoint.sh"} {
		stub := "#!/bin/sh\necho \"" + n + " $*\" >> \"" + out + "\"\n"
		if err := os.WriteFile(filepath.Join(bin, n), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for f, body := range map[string]string{
		filepath.Join(lib, physicalRestoredDir, "restored"): "",
		filepath.Join(lib, physicalSwapMarker):              "",
		filepath.Join(lib, physicalInitFile):                "SET sql_log_bin = 0;\n",
	} {
		if err := os.WriteFile(f, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := physicalML3278(t)
	script := strings.ReplaceAll(b.Command[2], "/var/lib/mysql", lib)
	if strings.Contains(script, "/var/lib/mysql") {
		t.Fatalf("the command still names /var/lib/mysql:\n%s", script)
	}
	run := func() string {
		t.Helper()
		_ = os.Remove(out)
		c := exec.Command(sh, append([]string{"-c", script, "sh"}, b.Args...)...)
		c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
		if o, err := c.CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, o)
		}
		o, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(o))
	}
	got := run()
	if !strings.HasPrefix(got, components.CloudSQLMySQLMLEntrypoint+" mysqld ") || strings.Contains(got, "docker-entrypoint.sh") ||
		!strings.HasSuffix(got, " --init-file="+lib+"/"+physicalInitFile) {
		t.Errorf("the restored replica's start ran: %q", got)
	}
	if _, err := os.Stat(filepath.Join(lib, "data", "restored")); err != nil {
		t.Errorf("the restored copy was not swapped in: %v", err)
	}
	if _, err := os.Stat(filepath.Join(lib, physicalSwapMarker)); !os.IsNotExist(err) {
		t.Errorf("the swap marker stays: %v", err)
	}
	if got := run(); !strings.HasPrefix(got, components.CloudSQLMySQLMLEntrypoint+" mysqld ") {
		t.Errorf("a later start ran: %q", got)
	}
}
