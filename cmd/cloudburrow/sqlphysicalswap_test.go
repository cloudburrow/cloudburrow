package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/components"
	"sigs.k8s.io/yaml"
)

// TestPhysicalSwapScriptsParse (#2445): the swap's scripts parse; the
// staging scripts keep the server's own configuration and identity; the
// swap replaces the data directory by the copy and refuses to run without
// one, leaving the data directory as it was.
func TestPhysicalSwapScriptsParse(t *testing.T) {
	for name, c := range map[string]struct {
		script string
		want   []string
	}{
		"postgres stage":    {pgSwapStage, []string{"postgresql.auto.conf", "pg_hba.conf", "PG_VERSION", "chmod 700"}},
		"mysql stage":       {mysqlSwapStage, []string{"auto.cnf", "mysqld-auto.cnf", "*.pem"}},
		"swap":              {physicalSwapScript, []string{"rm -rf \"./$1\"", "mv " + physicalSwapDir}},
		"postgres ready":    {pgSwapReady, nil},
		"mysql ready":       {mysqlSwapReady, []string{"SELECT 1"}},
		"reset":             {pgPITRPrelude + `rm -rf "$R"`, nil},
		"postgres sync off": {pgSyncOff, []string{"RESET synchronous_standby_names", "pg_reload_conf"}},
		"mysql sync off":    {mysqlSyncOff, []string{"rpl_semi_sync_source_enabled = OFF"}},
	} {
		if out, err := exec.Command("sh", "-n", "-c", c.script).CombinedOutput(); err != nil {
			t.Errorf("%s: sh -n: %v %s", name, err, out)
		}
		for _, w := range c.want {
			if !strings.Contains(c.script, w) {
				t.Errorf("%s: lacks %q", name, w)
			}
		}
	}

	vol := t.TempDir()
	script := strings.ReplaceAll(physicalSwapScript, "/volume", vol)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(os.MkdirAll(filepath.Join(vol, "pgdata"), 0o700))
	must(os.WriteFile(filepath.Join(vol, "pgdata", "old"), []byte("old"), 0o600))
	if out, err := exec.Command("sh", "-c", script, "sh", "pgdata").CombinedOutput(); err == nil {
		t.Errorf("the swap ran with no copy: %s", out)
	}
	if _, err := os.Stat(filepath.Join(vol, "pgdata", "old")); err != nil {
		t.Errorf("the swap with no copy touched the data directory: %v", err)
	}
	must(os.MkdirAll(filepath.Join(vol, physicalSwapDir), 0o700))
	must(os.WriteFile(filepath.Join(vol, physicalSwapDir, "PG_VERSION"), []byte("16\n"), 0o600))
	if out, err := exec.Command("sh", "-c", script, "sh", "pgdata").CombinedOutput(); err != nil {
		t.Fatalf("swap: %v %s", err, out)
	}
	if _, err := os.Stat(filepath.Join(vol, "pgdata", "PG_VERSION")); err != nil {
		t.Errorf("the copy is not the data directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(vol, "pgdata", "old")); err == nil {
		t.Error("the old data directory's files are still there")
	}
	if _, err := os.Stat(filepath.Join(vol, physicalSwapDir)); err == nil {
		t.Error("the copy is still beside the data directory")
	}
}

// TestPhysicalSwapJob (#2445): the Job runs the server's image as root,
// with the server's claim at /volume and the data directory's name as the
// script's argument, once.
func TestPhysicalSwapJob(t *testing.T) {
	var job struct {
		Spec struct {
			BackoffLimit *int `json:"backoffLimit"`
			Template     struct {
				Spec struct {
					SecurityContext struct {
						RunAsUser *int `json:"runAsUser"`
					} `json:"securityContext"`
					Containers []struct {
						Image        string   `json:"image"`
						Command      []string `json:"command"`
						VolumeMounts []struct {
							MountPath string `json:"mountPath"`
						} `json:"volumeMounts"`
					} `json:"containers"`
					Volumes []struct {
						PersistentVolumeClaim struct {
							ClaimName string `json:"claimName"`
						} `json:"persistentVolumeClaim"`
					} `json:"volumes"`
				} `json:"spec"`
			} `json:"template"`
		} `json:"spec"`
	}
	m := physicalSwapJob("ns", "inst", "sqlswap-a", "postgres:16", "sqlinst-a-data", pgDataDir)
	if err := yaml.Unmarshal([]byte(m), &job); err != nil {
		t.Fatalf("%v\n%s", err, m)
	}
	s := job.Spec.Template.Spec
	if job.Spec.BackoffLimit == nil || *job.Spec.BackoffLimit != 0 || s.SecurityContext.RunAsUser == nil || *s.SecurityContext.RunAsUser != 0 {
		t.Errorf("backoffLimit/runAsUser: %s", m)
	}
	if len(s.Containers) != 1 || s.Containers[0].Image != "postgres:16" || len(s.Containers[0].Command) != 5 ||
		s.Containers[0].Command[2] != physicalSwapScript || s.Containers[0].Command[4] != pgDataDir {
		t.Errorf("container: %+v", s.Containers)
	}
	if len(s.Volumes) != 1 || s.Volumes[0].PersistentVolumeClaim.ClaimName != "sqlinst-a-data" ||
		len(s.Containers[0].VolumeMounts) != 1 || s.Containers[0].VolumeMounts[0].MountPath != "/volume" {
		t.Errorf("volume: %+v %+v", s.Volumes, s.Containers[0].VolumeMounts)
	}
}

// TestPhysicalSwapStandbyOf2445: a high-availability instance's standby is
// its other server, whichever of the two is the primary after failovers.
func TestPhysicalSwapStandbyOf2445(t *testing.T) {
	for primary, want := range map[string]string{
		components.SQLInstancePrefix + "db": components.SQLStandbyPrefix + "db",
		components.SQLStandbyPrefix + "db":  components.SQLInstancePrefix + "db",
	} {
		if got := standbyOf(primary); got != want || got != nodeName("db", 1-nodeIndex(primary)) {
			t.Errorf("standbyOf(%s) = %s, want %s", primary, got, want)
		}
	}
}

func nodeIndex(deployment string) int {
	if strings.HasPrefix(deployment, components.SQLStandbyPrefix) {
		return 1
	}
	return 0
}
