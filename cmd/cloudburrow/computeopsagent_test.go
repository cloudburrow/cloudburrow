package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/compute"
)

// The pod tells the guest's Ops Agent where Cloud Logging and Cloud
// Monitoring are, each only when it is served (#2139).
func TestOpsAgentEnv(t *testing.T) {
	b := &computeVMs{}
	if env := b.opsAgentEnv(); env != nil {
		t.Fatalf("no hosts: %v", env)
	}
	b.opsAgentHosts = func() (string, string) { return "cloudburrow-host.ns.svc.cluster.local:9020", "" }
	env := b.opsAgentEnv()
	if len(env) != 1 || env[0].(map[string]string)["name"] != opsAgentLoggingEnv {
		t.Fatalf("logging only: %v", env)
	}
	b.opsAgentHosts = func() (string, string) { return "l:1", "m:2" }
	if env := b.opsAgentEnv(); len(env) != 2 || env[1].(map[string]string)["value"] != "m:2" {
		t.Fatalf("both: %v", env)
	}
	var s *computeService
	if l, m := s.telemetryHosts(); l != "" || m != "" {
		t.Fatalf("nil service: %q %q", l, m)
	}
}

// The guest's units run the agent only behind its fence: each agent unit
// starts after the fence and the metadata relay, in the fenced group, with
// its ExecCondition, and the main unit skips Google's startup health
// checks, which dial Google's APIs.
func TestOpsAgentUnitsAreFenced(t *testing.T) {
	for _, u := range []string{"google-cloud-ops-agent-fluent-bit", "google-cloud-ops-agent-opentelemetry-collector", "google-cloud-ops-agent"} {
		b := readGuestFile(t, "etc/systemd/system/"+u+".service.d/zz-cloudburrow.conf")
		for _, want := range []string{"Requires=cloudburrow-ops-agent-fence.service cloudburrow-metadata-server.service",
			"Group=cloudburrow-opsagent", "ExecCondition=+/usr/lib/cloudburrow/ops-agent condition", "\nExecStartPre=\n"} {
			if !strings.Contains(b, want) {
				t.Errorf("%s: no %q", u, want)
			}
		}
		if u != "google-cloud-ops-agent" && !strings.Contains(b, "ops-agent localize") {
			t.Errorf("%s: its configuration is not localized", u)
		}
	}
	for _, df := range []string{"Dockerfile.debian", "Dockerfile.rocky"} {
		b := readGuestFile(t, "../"+df)
		if !strings.Contains(b, "ARG OPS_AGENT_VERSION=2.73.0") || !strings.Contains(b, "cloudburrow-ops-agent-fence.service") {
			t.Errorf("%s: the pinned agent or its fence is missing", df)
		}
	}
}

// readGuestFile reads a file of the VM image's root/ tree.
func readGuestFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "internal", "service", "compute", "guest", "root", rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The Collector's configuration, as Google's generator writes it, is made
// to export to Google's names over TLS (the relay's, in /etc/hosts), where
// its exporters present the VM's token, and never in the clear, where they
// present none (#3435). An exporter of another kind, or another Google
// host, is refused.
func TestOpsAgentLocalizesTheCollector3435(t *testing.T) {
	script := readGuestFile(t, "usr/lib/cloudburrow/ops-agent")
	from, to := strings.Index(script, "localize_otel() {"), strings.Index(script, "localize() {")
	if from < 0 || to < from {
		t.Fatal("no localize_otel in the script")
	}
	run := func(conf string) (string, error) {
		dir := t.TempDir()
		p := filepath.Join(dir, "otel.yaml")
		if err := os.WriteFile(p, []byte(conf), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", "-c", script[from:to]+"\nlocalize_otel")
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "RUNTIME_DIRECTORY=" + dir, "GOOGLE_CLOUD_PROJECT=p1"}
		_, err := cmd.CombinedOutput()
		b, _ := os.ReadFile(p)
		return string(b), err
	}
	const head = "exporters:\n  googlecloud:\n    metric:\n      prefix: \"\"\n    user_agent: agent\n"
	out, err := run(head + "  googlemanagedprometheus:\n    user_agent: agent\nservice:\n  pipelines: {}\n")
	if err != nil {
		t.Fatalf("the generated configuration was refused: %v\n%s", err, out)
	}
	if strings.Contains(out, "use_insecure") || strings.Count(out, "      endpoint: monitoring.googleapis.com:443\n") != 2 ||
		strings.Count(out, "      endpoint: logging.googleapis.com:443\n") != 1 || strings.Count(out, "    project: p1\n") != 2 {
		t.Errorf("the localized configuration:\n%s", out)
	}
	for name, bad := range map[string]string{
		"an OTLP exporter": head + "  otlphttp:\n    metrics_endpoint: https://telemetry.googleapis.com\n",
		"another host":     head + "    trace:\n      endpoint: cloudtrace.googleapis.com:443\n",
		"in the clear":     head + "    trace:\n      use_insecure: true\n",
	} {
		if out, err := run(bad); err == nil {
			t.Errorf("%s was accepted:\n%s", name, out)
		}
	}
}

// A VM an earlier release started, taken back running, gets this release's
// Ops Agent script and addresses, and its fence is started again, once; a
// guest without the agent is left as it is. A boot disk that release
// seeded gets the script when the VM starts again.
func TestAnOlderVMsOpsAgentIsRenewed3413(t *testing.T) {
	if _, err := exec.LookPath("sha256sum"); err != nil {
		t.Skip("no sha256sum on this machine; the guests have it")
	}
	dir := t.TempDir()
	guest, calls := filepath.Join(dir, "ops-agent"), filepath.Join(dir, "calls")
	if err := os.WriteFile(filepath.Join(dir, "systemctl"), []byte("#!/bin/sh\necho \"$@\" >> "+calls+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	script := strings.ReplaceAll(adoptOpsAgentScript("l:1", "relay:443"), compute.OpsAgentScriptPath, guest)
	run := func(podEnv string) string {
		_ = os.Remove(calls)
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH"), opsAgentMonitoringEnv + "=" + podEnv}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		b, _ := os.ReadFile(calls)
		return string(b)
	}
	if got := run("mon:2"); got != "" {
		t.Errorf("a guest without the agent: systemctl %q", got)
	}
	if err := os.WriteFile(guest, []byte("#!/bin/sh\n# an earlier release's\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	const want = "set-environment CLOUDBURROW_LOGGING_HOST=l:1 CLOUDBURROW_MONITORING_HOST=relay:443\n" +
		"--no-block try-restart cloudburrow-ops-agent-fence.service\n"
	if got := run("mon:2"); got != want {
		t.Errorf("systemctl %q; want %q", got, want)
	}
	b, err := os.ReadFile(guest)
	if err != nil || string(b) != readGuestFile(t, "usr/lib/cloudburrow/ops-agent") {
		t.Errorf("the guest's script is not this release's (%v)", err)
	}
	if fi, err := os.Stat(guest); err != nil || fi.Mode().Perm() != 0o755 {
		t.Errorf("the guest's script: %v, %v; want it executable", fi, err)
	}
	if got := run("relay:443"); got != "" {
		t.Errorf("a VM of this release: systemctl %q; want nothing done", got)
	}

	b2 := &computeVMs{}
	if m := b2.podManifest(compute.VMSpec{Key: "vm-1", Name: "vm", BootDisk: compute.DiskSpec{Key: "disk-0"}}, "img"); !strings.Contains(m,
		"touch /disk/.cloudburrow-seeded; fi; if [ -f "+compute.OpsAgentScriptPath+" ]") {
		t.Errorf("the seed does not renew the script on a disk seeded before: %s", m)
	}
}
