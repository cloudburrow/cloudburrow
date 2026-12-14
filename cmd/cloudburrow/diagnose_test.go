package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/doctor"
	"github.com/cloudburrow/cloudburrow/internal/k8s"
)

// A stopped instance still gives a bundle: configuration and doctor output,
// with every cluster step recorded as skipped and why.
func TestDiagnoseStoppedInstance(t *testing.T) {
	cfg := formatsConfig(t, "storage,pubsub")
	b := collectDiagnostics(context.Background(), cfg, newKubectl(cfg.KubeconfigPath()), tokenFileAdmin(cfg), false)
	if b.m.ClusterUp || b.m.Running {
		t.Fatalf("a stopped instance reported cluster_up=%v running=%v", b.m.ClusterUp, b.m.Running)
	}
	for _, f := range []string{"version.txt", "config.json", "doctor.txt"} {
		if len(b.files[f]) == 0 {
			t.Errorf("no %s", f)
		}
	}
	skipped := map[string]string{}
	for _, s := range b.m.Steps {
		if s.Status == "skipped" {
			skipped[s.Step] = s.Reason
		}
	}
	for _, step := range []string{"pods", "events", "logs", "readiness", "status"} {
		if skipped[step] == "" {
			t.Errorf("step %q was not recorded as skipped with a reason: %v", step, b.m.Steps)
		}
	}
	if !strings.Contains(skipped["pods"], "not running") {
		t.Errorf("pods skip reason does not say the cluster is down: %q", skipped["pods"])
	}

	out := filepath.Join(t.TempDir(), "b.tar.gz")
	if err := b.write(out); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(out); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("bundle mode: %v %v", fi.Mode(), err)
	}
	f, _ := os.Open(out)
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	hdr, err := tr.Next()
	if err != nil || hdr.Name != "manifest.json" {
		t.Fatalf("first entry is %v (%v), want manifest.json", hdr, err)
	}
	raw, _ := io.ReadAll(tr)
	var m diagnoseManifest
	if err := json.Unmarshal(raw, &m); err != nil || m.Format != "cloudburrow-diagnose" || len(m.Excluded) == 0 {
		t.Fatalf("manifest: %v %+v", err, m)
	}
}

func TestWithoutEnvValues(t *testing.T) {
	in := `{"items":[{"spec":{"containers":[{"name":"app","env":[
		{"name":"API_KEY","value":"sk-live-123"},
		{"name":"FROM_SECRET","valueFrom":{"secretKeyRef":{"name":"s","key":"k"}}}]}]}}]}`
	out := string(withoutEnvValues([]byte(in)))
	if strings.Contains(out, "sk-live-123") {
		t.Fatalf("env value survived: %s", out)
	}
	for _, want := range []string{"API_KEY", "FROM_SECRET", "secretKeyRef", `"name": "app"`} {
		if !strings.Contains(out, want) {
			t.Errorf("lost %s: %s", want, out)
		}
	}
	if got := string(withoutEnvValues([]byte("not json sk-live-123"))); strings.Contains(got, "sk-live") {
		t.Errorf("unparseable input passed through: %s", got)
	}
}

// TestDiagnoseGetArgsPutTheVerbFirst (#1583): `kubectl -A -l ... get ksvc`
// is refused as a plugin name, so the knative services step always failed.
func TestDiagnoseGetArgsPutTheVerbFirst(t *testing.T) {
	for _, ns := range []string{"", "cloudburrow"} {
		args := diagnoseGetArgs(ns, "ksvc", "demo")
		if args[0] != "get" || args[1] != "ksvc" {
			t.Errorf("diagnoseGetArgs(%q) = %q, want the get verb and kind first", ns, args)
		}
	}
	if got := strings.Join(diagnoseGetArgs("", "ksvc", "demo"), " "); got != "get ksvc -o json -A -l cloudburrow.dev/instance=demo" {
		t.Errorf("all namespaces: %s", got)
	}
}

// TestDiagnoseSerialArgs (#2250): a VM's serial console is its pod's vm
// container's log, the previous boot's when the guest restarted, each in
// a file of its own.
func TestDiagnoseSerialArgs(t *testing.T) {
	args, file := diagnoseSerialArgs("cloudburrow", "vm-1", false)
	if got := strings.Join(args, " "); got != "logs vm-1 -n cloudburrow -c vm --tail 2000" || file != "kubernetes/serial/vm-1.txt" {
		t.Errorf("current: %s %s", got, file)
	}
	args, file = diagnoseSerialArgs("cloudburrow", "vm-1", true)
	if got := strings.Join(args, " "); got != "logs vm-1 -n cloudburrow -c vm --tail 2000 --previous" || file != "kubernetes/serial/vm-1.previous.txt" {
		t.Errorf("previous: %s %s", got, file)
	}
}

// previousLogsKube answers `kubectl logs --previous` with a log naming its
// pod and container, and fails for the pod "gone".
type previousLogsKube struct{ calls []string }

func (f *previousLogsKube) Run(_ context.Context, _ string, args ...string) (string, error) {
	f.calls = append(f.calls, strings.Join(args, " "))
	if args[1] == "gone" {
		return "", errors.New("exit status 1")
	}
	return "\x1b[31mlast words of " + args[1] + "/" + args[5] + "\x1b[0m\n", nil
}

// TestDiagnosePreviousLogs (#2959): every container that restarted, an init
// container or not, in any pod, has its previous run's log in the bundle,
// kubernetes/previous/<pod>.<container>.txt, so a crash's last output is
// not lost; a container that did not restart has none, and a VM's guest
// console stays addSerialConsoles'. A log kubectl cannot give is a failed
// step, not a missing file without a reason.
func TestDiagnosePreviousLogs(t *testing.T) {
	pods := `{"items":[
 {"metadata":{"name":"spanner-5d5694bc84-m5jhc"},"status":{"containerStatuses":[
   {"name":"front","restartCount":0},{"name":"spanner","restartCount":1}]}},
 {"metadata":{"name":"pubsub-1"},"status":{"initContainerStatuses":[{"name":"setup","restartCount":2}],
   "containerStatuses":[{"name":"pubsub","restartCount":0}]}},
 {"metadata":{"name":"vm-1","labels":{"cloudburrow.dev/vm":"vm-1"}},"status":{"containerStatuses":[
   {"name":"vm","restartCount":3},{"name":"agent","restartCount":1}]}},
 {"metadata":{"name":"gone"},"status":{"containerStatuses":[{"name":"c","restartCount":1}]}},
 {"metadata":{"name":"pending"},"status":{}}]}`
	f := &previousLogsKube{}
	k := &kubectl{kube: k8s.NewWith(f, "", "", "")}
	cfg := config.Config{}
	cfg.Cluster.Namespace = "cloudburrow"
	b := &bundle{files: map[string][]byte{}}
	b.addPreviousLogs(context.Background(), cfg, k, []byte(pods))
	want := []string{
		"logs spanner-5d5694bc84-m5jhc -n cloudburrow -c spanner --previous --tail 2000",
		"logs pubsub-1 -n cloudburrow -c setup --previous --tail 2000",
		"logs vm-1 -n cloudburrow -c agent --previous --tail 2000",
		"logs gone -n cloudburrow -c c --previous --tail 2000",
	}
	if strings.Join(f.calls, "\n") != strings.Join(want, "\n") {
		t.Errorf("kubectl calls\n%s\nwant\n%s", strings.Join(f.calls, "\n"), strings.Join(want, "\n"))
	}
	for file, log := range map[string]string{
		"kubernetes/previous/spanner-5d5694bc84-m5jhc.spanner.txt": "last words of spanner-5d5694bc84-m5jhc/spanner\n",
		"kubernetes/previous/pubsub-1.setup.txt":                   "last words of pubsub-1/setup\n",
		"kubernetes/previous/vm-1.agent.txt":                       "last words of vm-1/agent\n",
	} {
		if got, ok := b.files[file]; !ok || string(got) != log {
			t.Errorf("%s = %q (%v), want %q", file, got, ok, log)
		}
	}
	if len(b.files) != 3 {
		t.Errorf("files %v, want 3", b.order)
	}
	failed := 0
	for _, s := range b.m.Steps {
		if s.Status == "failed" {
			failed++
			if s.Step != "previous container log gone/c" {
				t.Errorf("failed step %+v", s)
			}
		}
	}
	if failed != 1 {
		t.Errorf("%d failed steps, want 1: %+v", failed, b.m.Steps)
	}
	// unreadable pods: one failed step, no kubectl call
	f.calls = nil
	b = &bundle{files: map[string][]byte{}}
	b.addPreviousLogs(context.Background(), cfg, k, []byte("not json"))
	if len(f.calls) != 0 || len(b.m.Steps) != 1 || b.m.Steps[0].Status != "failed" {
		t.Errorf("unreadable pods: calls %v steps %+v", f.calls, b.m.Steps)
	}
}

// -offline leaves the reachability probes out: each endpoint's row reads
// "unknown: not probed", and no probe ran (#2389). Without it the doctor
// probes every endpoint, concurrently: the count is atomic (run
// 47181621262's race detector caught a plain one, written by two of those
// probes at once).
func TestDiagnoseOfflineProbesNothing(t *testing.T) {
	cfg := formatsConfig(t, "storage,pubsub")
	var probed atomic.Int64
	real := diagnoseDoctorEnv
	diagnoseDoctorEnv = func() doctor.Env {
		e := real()
		e.Reach = func(context.Context, string) error { probed.Add(1); return nil }
		return e
	}
	t.Cleanup(func() { diagnoseDoctorEnv = real })
	b := collectDiagnostics(context.Background(), cfg, newKubectl(cfg.KubeconfigPath()), tokenFileAdmin(cfg), true)
	if n := probed.Load(); n != 0 {
		t.Errorf("-offline probed %d endpoints", n)
	}
	if doc := string(b.files["doctor.txt"]); strings.Count(doc, "not probed") != len(doctor.Endpoints) {
		t.Errorf("doctor.txt does not say each of the %d endpoints was not probed:\n%s", len(doctor.Endpoints), doc)
	}
	collectDiagnostics(context.Background(), cfg, newKubectl(cfg.KubeconfigPath()), tokenFileAdmin(cfg), false)
	if n := probed.Load(); n != int64(len(doctor.Endpoints)) {
		t.Errorf("without -offline %d endpoints were probed, want all %d", n, len(doctor.Endpoints))
	}
}
