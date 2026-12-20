package components

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// mlStandby3276 is version's high-availability standby on its ML image,
// as cmd/cloudburrow's provisioner makes it: the instance's server with the
// integration and cloudsql_vector on, then the standby's command.
func mlStandby3276(t *testing.T, version string) (Backend, string) {
	t.Helper()
	img, _, ok := CloudSQLMySQLMLBuild(version)
	if !ok {
		t.Fatalf("%s has no ML image", version)
	}
	b := CloudSQLInstanceBackend("p", version, true, "pw", nil)
	b = WithCloudSQLMySQLML(b, img, "http://gw", "p", "proj", "us-central1")
	b = WithCloudSQLMySQLVector(b, img, true, 1<<30)
	return CloudSQLMySQLStandbyBackend(b, "sqlinst-p", 2, 3), img
}

// TestCloudSQLMySQLStandbyMLEntrypoint3276 (#3276): a MySQL standby on a
// Cloud SQL for MySQL ML image runs that image's entrypoint,
// cloudsql-ml-entrypoint.sh, which makes the Agent Platform integration's
// and the vector functions at every start (and then runs
// docker-entrypoint.sh): the standby's command used to exec
// docker-entrypoint.sh itself, so a standby, and the primary a failover
// made of it, had none of the functions. The command keeps its epoch
// marker, its server ID and GTID arguments, and the backend's arguments;
// the ML and vector settings stay in its environment.
func TestCloudSQLMySQLStandbyMLEntrypoint3276(t *testing.T) {
	for _, v := range []string{"MYSQL_8_0", "MYSQL_8_4", "MYSQL_9_7"} {
		sb, img := mlStandby3276(t, v)
		if sb.Image != img || !IsCloudSQLMySQLMLImage(sb.Image) {
			t.Errorf("%s standby's image %s, want the ML image %s", v, sb.Image, img)
		}
		cmd := strings.Join(sb.Command, " ")
		if !strings.Contains(cmd, "exec "+CloudSQLMySQLMLEntrypoint+" 'mysqld' '--datadir=/var/lib/mysql/data'") {
			t.Errorf("%s ML standby does not exec the image's entrypoint with its arguments:\n%s", v, cmd)
		}
		if strings.Contains(cmd, "exec docker-entrypoint.sh") {
			t.Errorf("%s ML standby still bypasses the image's entrypoint:\n%s", v, cmd)
		}
		for _, w := range []string{"--server-id=3", "--gtid-mode=ON", "--enforce-gtid-consistency=ON", "--relay-log=relay-bin",
			"marker=/var/lib/mysql/cloudsql-standby-epoch", "rm -rf /var/lib/mysql/data"} {
			if !strings.Contains(cmd, w) {
				t.Errorf("%s ML standby's command lacks %q:\n%s", v, w, cmd)
			}
		}
		if len(sb.Args) != 0 {
			t.Errorf("%s ML standby keeps arguments beside its command: %v", v, sb.Args)
		}
		for k, want := range map[string]string{"CLOUDSQL_STANDBY_EPOCH": "2", "CLOUDSQL_PRIMARY_HOST": "sqlinst-p",
			"CLOUDSQL_ML_GATEWAY": "http://gw", "CLOUDSQL_VECTOR": "on"} {
			if sb.Env[k] != want {
				t.Errorf("%s ML standby's %s = %q, want %q", v, k, sb.Env[k], want)
			}
		}
	}
	// An official image's entrypoint is docker-entrypoint.sh; 5.7 keeps
	// its open-files limit.
	for _, v := range []string{"MYSQL_8_4", "MYSQL_5_7"} {
		sb := CloudSQLMySQLStandbyBackend(CloudSQLInstanceBackend("p", v, true, "pw", nil), "sqlinst-p", 1, 3)
		cmd := strings.Join(sb.Command, " ")
		if IsCloudSQLMySQLMLImage(sb.Image) || !strings.Contains(cmd, "exec docker-entrypoint.sh 'mysqld'") || strings.Contains(cmd, CloudSQLMySQLMLEntrypoint) {
			t.Errorf("%s standby on %s:\n%s", v, sb.Image, cmd)
		}
		if got := strings.Contains(cmd, "ulimit -n 1048576"); got != (v == "MYSQL_5_7") {
			t.Errorf("%s standby's open-files limit: %v\n%s", v, got, cmd)
		}
	}
}

// TestCloudSQLMySQLMLImageEntrypoint3276 (#3276): every image
// CloudSQLMySQLMLBuild builds, of each version and of an older
// maintenance release, is one IsCloudSQLMySQLMLImage recognises, and its
// Dockerfile's ENTRYPOINT is CloudSQLMySQLMLEntrypoint, the file the
// Dockerfile installs: the standby's command names what the image runs.
func TestCloudSQLMySQLMLImageEntrypoint3276(t *testing.T) {
	for _, v := range []string{"MYSQL_8_0", "MYSQL_8_4", "MYSQL_9_7", "MYSQL_8_0_41"} {
		tag, _, ok := CloudSQLMySQLMLBuild(v)
		if !ok || !IsCloudSQLMySQLMLImage(tag) {
			t.Errorf("%s: ML image %q (%v) not recognised", v, tag, ok)
		}
	}
	for _, img := range []string{CloudSQLVersionImages["MYSQL_8_4"], CloudSQLVersionImages["MYSQL_5_7"], "", "mysql:8.4",
		"dev.local/cloudburrow-cloudsql-mysqlx:8.4"} {
		if IsCloudSQLMySQLMLImage(img) {
			t.Errorf("%q is taken for an ML image", img)
		}
	}
	if !strings.Contains(CloudSQLMySQLMLDockerfile, `ENTRYPOINT ["`+CloudSQLMySQLMLEntrypoint+`"]`) ||
		!strings.Contains(CloudSQLMySQLMLDockerfile, "COPY entrypoint.sh /usr/local/bin/"+CloudSQLMySQLMLEntrypoint) {
		t.Errorf("the ML image's Dockerfile does not install and run %s:\n%s", CloudSQLMySQLMLEntrypoint, CloudSQLMySQLMLDockerfile)
	}
	if !strings.Contains(string(cloudSQLMySQLMLEntrypoint), `exec docker-entrypoint.sh "$@"`) {
		t.Error("the ML entrypoint no longer runs the official image's entrypoint")
	}
}

// TestCloudSQLMySQLStandbyMLEntrypointRuns3276 (#3276) runs the ML
// standby's command with /var/lib/mysql moved to a temporary directory and
// stand-ins for both entrypoints on PATH: a new epoch removes the data
// directory and records the epoch, the recorded epoch keeps it, and each
// start runs the ML image's entrypoint, never docker-entrypoint.sh
// directly, with mysqld, the data directory, the server ID and the GTID
// arguments.
func TestCloudSQLMySQLStandbyMLEntrypointRuns3276(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	lib := filepath.Join(dir, "lib")
	bin := filepath.Join(dir, "bin")
	out := filepath.Join(dir, "ran")
	for _, d := range []string{filepath.Join(lib, "data"), bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{CloudSQLMySQLMLEntrypoint, "docker-entrypoint.sh"} {
		stub := "#!/bin/sh\necho \"" + n + " $*\" >> \"" + out + "\"\n"
		if err := os.WriteFile(filepath.Join(bin, n), []byte(stub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	sb, _ := mlStandby3276(t, "MYSQL_8_4")
	script := strings.ReplaceAll(sb.Command[2], "/var/lib/mysql", lib)
	if strings.Contains(script, "/var/lib/mysql") {
		t.Fatalf("the command still names /var/lib/mysql:\n%s", script)
	}
	run := func(epoch string) string {
		t.Helper()
		_ = os.Remove(out)
		c := exec.Command(sh, "-c", script)
		c.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "CLOUDSQL_STANDBY_EPOCH=" + epoch}
		if b, err := c.CombinedOutput(); err != nil {
			t.Fatalf("epoch %s: %v %s", epoch, err, b)
		}
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	keep := filepath.Join(lib, "data", "kept")
	if err := os.WriteFile(keep, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	got := run("2")
	if !strings.HasPrefix(got, CloudSQLMySQLMLEntrypoint+" mysqld --datadir="+lib+"/data ") || strings.Contains(got, "docker-entrypoint.sh") {
		t.Errorf("a new standby ran: %q", got)
	}
	for _, w := range []string{"--server-id=3", "--gtid-mode=ON", "--enforce-gtid-consistency=ON"} {
		if !strings.Contains(got, w) {
			t.Errorf("a new standby's entrypoint lacks %s: %q", w, got)
		}
	}
	if _, err := os.Stat(filepath.Join(lib, "data")); !os.IsNotExist(err) {
		t.Errorf("a new epoch kept the data directory: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(lib, "cloudsql-standby-epoch")); strings.TrimSpace(string(b)) != "2" {
		t.Errorf("recorded epoch %q, want 2", b)
	}
	if err := os.MkdirAll(filepath.Join(lib, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keep, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := run("2"); !strings.HasPrefix(got, CloudSQLMySQLMLEntrypoint+" mysqld ") {
		t.Errorf("a restarted standby ran: %q", got)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Errorf("the recorded epoch's data directory was not kept: %v", err)
	}
}
