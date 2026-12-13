package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
	"github.com/cloudburrow/cloudburrow/internal/workloadca"
)

const testRelayCAPEM = "-----BEGIN CERTIFICATE-----\nMIIBcloudburrowtest\n-----END CERTIFICATE-----\n"

// The boot step adds the CA to a Debian-like and a RHEL-like guest's own
// stores, once however many times the guest boots, and changes nothing
// without the CA (#2689).
func TestVMGuestTrustsTheRelayCA2689(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	write := func(p, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	read := func(p string) string {
		t.Helper()
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	deb, rhel := filepath.Join(dir, "deb"), filepath.Join(dir, "rhel")
	write(filepath.Join(deb, "etc/ssl/certs/ca-certificates.crt"), "PUBLIC\n")
	write(filepath.Join(deb, "etc/environment"), "PATH=/usr/bin\n")
	if err := os.MkdirAll(filepath.Join(deb, "etc/systemd/system"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(rhel, "etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem"), "PUBLIC\n")
	if err := os.MkdirAll(filepath.Join(rhel, "etc/pki/ca-trust/source/anchors"), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(root string) {
		t.Helper()
		if out, err := exec.Command("sh", "-c", vmCAScript(root, ca)).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	// No CA: nothing changes.
	run(deb)
	if read(filepath.Join(deb, "etc/ssl/certs/ca-certificates.crt")) != "PUBLIC\n" {
		t.Fatal("the bundle changed without a CA")
	}
	write(ca, testRelayCAPEM)
	for range 2 {
		run(deb)
		run(rhel)
	}
	for _, f := range []string{filepath.Join(deb, "etc/ssl/certs/ca-certificates.crt"),
		filepath.Join(rhel, "etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem")} {
		got := read(f)
		if !strings.HasPrefix(got, "PUBLIC\n") || strings.Count(got, "MIIBcloudburrowtest") != 1 {
			t.Errorf("%s after two boots:\n%s", f, got)
		}
	}
	if read(filepath.Join(deb, "usr/local/share/ca-certificates/cloudburrow-googleapis-relay.crt")) != testRelayCAPEM {
		t.Error("the Debian anchor")
	}
	if read(filepath.Join(rhel, "etc/pki/ca-trust/source/anchors/cloudburrow-googleapis-relay.pem")) != testRelayCAPEM {
		t.Error("the RHEL anchor")
	}
	env := read(filepath.Join(deb, "etc/environment"))
	if strings.Count(env, "REQUESTS_CA_BUNDLE=/etc/ssl/certs/ca-certificates.crt\n") != 1 || !strings.HasPrefix(env, "PATH=/usr/bin\n") {
		t.Errorf("/etc/environment:\n%s", env)
	}
	unit := read(filepath.Join(deb, "etc/systemd/system/cloudburrow-googleapis-relay.service"))
	if !strings.Contains(unit, "update-ca-certificates") || !strings.Contains(unit, "WantedBy=multi-user.target") {
		t.Errorf("unit:\n%s", unit)
	}
	if _, err := os.Lstat(filepath.Join(deb, "etc/systemd/system/multi-user.target.wants/cloudburrow-googleapis-relay.service")); err != nil {
		t.Error("the unit is not enabled")
	}
}

// A guest's pod mounts the CA into its seed step only once it is applied.
func TestVMPodMountsTheRelayCA2689(t *testing.T) {
	spec := map[string]any{
		"initContainers": []any{map[string]any{"name": "seed", "command": []string{"/bin/sh", "-c", "seed"},
			"volumeMounts": []any{map[string]any{"name": "boot", "mountPath": "/disk"}}}},
		"volumes": []any{map[string]any{"name": "boot"}},
	}
	withVMCA(spec)
	b, _ := json.Marshal(spec)
	for _, want := range []string{`"name":"cloudburrow-googleapis-ca","optional":true`, `"mountPath":"` + workloadca.MountPath + `"`,
		`seed\nD=/disk; CA=` + workloadca.MountPath + `/ca.pem\n`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("missing %s in %s", want, b)
		}
	}
}

// The CA's ConfigMap goes to Cloud Run's namespace and the instance's, and
// only then does TrustEnv name it (#2689).
func TestGoogleAPIsCAApplies2689(t *testing.T) {
	relay := &googleAPIsRelay{}
	if relay.TrustEnv() != nil || relay.TrustsCA() {
		t.Fatal("trust before the CA is applied")
	}
	var nilRelay *googleAPIsRelay
	if nilRelay.TrustEnv() != nil || nilRelay.TrustsCA() {
		t.Fatal("a nil relay trusts")
	}
	cfg := config.Config{}
	cfg.Cluster.Namespace = "cloudburrow"
	var applied []string
	w := &googleAPIsCA{relay: relay, cfg: cfg, apply: func(_ context.Context, ns, m string) error {
		applied = append(applied, ns)
		return nil
	}}
	if err := w.once(context.Background(), w.apply); err == nil {
		t.Fatal("applied without a CA")
	}
	if got := googleAPIsCANamespaces(cfg); strings.Join(got, ",") != "default,cloudburrow" {
		t.Errorf("namespaces %v", got)
	}
	if relay.TrustEnv() != nil {
		t.Error("TrustEnv before an apply")
	}
	relay.caApplied.Store(true)
	if relay.TrustEnv()["SSL_CERT_FILE"] != workloadca.MountPath+"/bundle.pem" {
		t.Error("TrustEnv after the apply")
	}
	_ = applied
}
