package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// fakeUpPID is the pid the faked running instances' runtime files name; the
// process table is faked to say it is their live `up`.
const fakeUpPID = 4242

// writeFakeRunning records a running `up` for name in dir: the runtime file
// raw (its pid and start time are set here), and a process table in which
// that up is alive. It returns the instance's configuration as plain flags
// load it.
func writeFakeRunning(t *testing.T, dir, name string, raw map[string]any) config.Config {
	t.Helper()
	fakeProcessTable(t, map[int]bool{fakeUpPID: true}, map[int]string{fakeUpPID: "test:1"}, map[int]string{fakeUpPID: "cloudburrow"})
	cfg, err := config.Load(config.Options{Args: []string{"--name", name, "--state-dir", dir}, Output: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.InstanceDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	raw["pid"], raw["procStart"], raw["control"] = fakeUpPID, "test:1", "127.0.0.1:1"
	b, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runtimePath(cfg), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, live := running(cfg); !live {
		t.Fatal("the faked instance is not seen as running")
	}
	return cfg
}

// An acceptance file an earlier `up` left behind: the running one was not
// started with the acceptance.
func writeStaleAcceptances(t *testing.T, cfg config.Config) {
	t.Helper()
	for _, f := range []string{mssqlEULAFile, omniTermsFile} {
		a := `{"acceptedBy":"someone-earlier","acceptedAt":"2026-01-01T00:00:00Z","via":"flag"}`
		if err := os.WriteFile(filepath.Join(cfg.InstanceDir(), f), []byte(a), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// `status --name x`, run without the flags `up` was given, describes the
// running instance as up recorded it: an ephemeral instance's mode and
// persistence, its bind address, IAM enforcement and unconfined containers,
// and no acceptance it was not started with (#2335). Text and JSON both.
func TestStatusReportsARunningEphemeralInstancesSettings(t *testing.T) {
	dir := t.TempDir()
	services := []string{"storage", "pubsub", "scheduler"}
	cfg := writeFakeRunning(t, dir, "eph", map[string]any{
		"services":  services,
		"endpoints": map[string]string{"storage": "127.0.0.7:27201", "pubsub": "127.0.0.7:27202", "scheduler": "127.0.0.7:27203"},
		"settings": map[string]any{
			"mode": "ephemeral", "bindAddress": "127.0.0.7", "iamEnforcement": "on",
			"allowUnconfinedContainers": true, "acceptMssqlEula": false, "acceptAlloydbOmniTerms": false,
		},
	})
	writeStaleAcceptances(t, cfg)
	if cfg.Mode != config.ModePersistent || cfg.BindAddress == "127.0.0.7" || cfg.IAMEnforced() || cfg.AllowUnconfinedContainers {
		t.Fatalf("the flags must describe another instance for this test: %+v", cfg)
	}

	var out strings.Builder
	_ = runStatus([]string{"--name", "eph", "--state-dir", dir}, &out, io.Discard)
	text := out.String()
	for _, want := range []string{
		"mode:       ephemeral\n",
		"bind:       127.0.0.7\n",
		"iam:        enforcement on\n",
		"containers: " + unconfinedLine(true) + "\n",
		"SQL Server licence: not accepted",
		"AlloyDB Omni terms: not accepted",
		"  storage          not persisted in ephemeral mode\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("status does not report %q:\n%s", want, text)
		}
	}
	for _, bad := range []string{"survives restart in persistent mode", "someone-earlier", "mode:       persistent"} {
		if strings.Contains(text, bad) {
			t.Errorf("status reports %q, which is the flags' or an earlier up's, not the running instance's:\n%s", bad, text)
		}
	}

	r, _ := buildStatusReport(cfg, &liveState{info: mustRunning(t, cfg)}, "running", "")
	if r.Mode != "ephemeral" || r.Bind != "127.0.0.7" || r.IAMEnforcement != "on" || !r.AllowUnconfinedContainers {
		t.Errorf("status --format json = mode %q, bind %q, iam %q, unconfined %v; want the running instance's ephemeral, 127.0.0.7, on, true",
			r.Mode, r.Bind, r.IAMEnforcement, r.AllowUnconfinedContainers)
	}
	if r.MSSQLEULA != nil || r.OmniTerms != nil {
		t.Errorf("status --format json reports an earlier up's acceptance: mssql %+v, omni %+v", r.MSSQLEULA, r.OmniTerms)
	}
	if len(r.Services) != len(services) {
		t.Errorf("status --format json lists %d services, want %d", len(r.Services), len(services))
	}
	for _, s := range r.Services {
		if s.Persistence != string(config.PersistenceNone) {
			t.Errorf("status --format json: %s persistence = %q in an ephemeral instance, want %q", s.ID, s.Persistence, config.PersistenceNone)
		}
	}
}

// A running instance's recorded acceptances are reported as its own: one
// started with them shows the acceptance its up wrote.
func TestStatusReportsARunningInstancesAcceptances(t *testing.T) {
	dir := t.TempDir()
	cfg := writeFakeRunning(t, dir, "acc", map[string]any{
		"services": []string{"scheduler"},
		"settings": map[string]any{
			"mode": "persistent", "bindAddress": "127.0.0.1", "iamEnforcement": "off",
			"acceptMssqlEula": true, "acceptAlloydbOmniTerms": true,
		},
	})
	writeStaleAcceptances(t, cfg)
	var out strings.Builder
	_ = runStatus([]string{"--name", "acc", "--state-dir", dir}, &out, io.Discard)
	for _, want := range []string{"SQL Server licence: accepted by someone-earlier", "AlloyDB Omni terms: accepted by someone-earlier"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("status does not report %q:\n%s", want, out.String())
		}
	}
	r, _ := buildStatusReport(cfg, &liveState{info: mustRunning(t, cfg)}, "running", "")
	if r.MSSQLEULA == nil || r.MSSQLEULA.Up == nil || r.OmniTerms == nil || r.OmniTerms.Up == nil {
		t.Errorf("status --format json does not report the running instance's acceptances: mssql %+v, omni %+v", r.MSSQLEULA, r.OmniTerms)
	}
}

// A runtime file written before the settings were recorded is still read:
// what it does not record comes from the flags, and the IAM enforcement and
// unconfined containers it recorded on their own are kept.
func TestStatusReadsARuntimeFileWithoutSettings(t *testing.T) {
	dir := t.TempDir()
	cfg := writeFakeRunning(t, dir, "old", map[string]any{
		"services":       []string{"storage"},
		"endpoints":      map[string]string{"storage": "127.0.0.1:27211"},
		"iamEnforcement": "on",
	})
	writeStaleAcceptances(t, cfg)

	var out strings.Builder
	_ = runStatus([]string{"--name", "old", "--state-dir", dir, "--mode", "ephemeral", "--bind-address", "127.0.0.9",
		"--allow-unconfined-containers"}, &out, io.Discard)
	text := out.String()
	for _, want := range []string{
		"mode:       ephemeral\n",
		"bind:       127.0.0.9\n",
		"iam:        enforcement on\n",
		// The older file's absent allowUnconfinedContainers is false: an up
		// that predates it could not allow them.
		"containers: " + unconfinedLine(false) + "\n",
		// No recorded settings: the acceptance file is the running up's.
		"SQL Server licence: accepted by someone-earlier",
		"  storage          not persisted in ephemeral mode\n",
		"  storage          127.0.0.1:27211\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("status does not report %q:\n%s", want, text)
		}
	}

	flagged, err := config.Load(config.Options{Args: []string{"--name", "old", "--state-dir", dir, "--mode", "ephemeral",
		"--bind-address", "127.0.0.9"}, Output: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	r, _ := buildStatusReport(flagged, &liveState{info: mustRunning(t, cfg)}, "running", "")
	if r.Mode != "ephemeral" || r.Bind != "127.0.0.9" || r.IAMEnforcement != "on" || r.AllowUnconfinedContainers {
		t.Errorf("status --format json = mode %q, bind %q, iam %q, unconfined %v; want ephemeral and 127.0.0.9 from the flags, on and false from the file",
			r.Mode, r.Bind, r.IAMEnforcement, r.AllowUnconfinedContainers)
	}
	if r.MSSQLEULA == nil || r.MSSQLEULA.Up == nil {
		t.Errorf("status --format json drops the acceptance of an instance whose runtime file records no settings: %+v", r.MSSQLEULA)
	}

	// Older still: no IAM enforcement either, which the flags then give.
	writeFakeRunning(t, dir, "older", map[string]any{"services": []string{"storage"}})
	out.Reset()
	_ = runStatus([]string{"--name", "older", "--state-dir", dir, "--iam-enforcement", "on"}, &out, io.Discard)
	if !strings.Contains(out.String(), "iam:        enforcement on\n") || !strings.Contains(out.String(), "mode:       persistent\n") {
		t.Errorf("status of an instance whose runtime file records no IAM enforcement or mode does not take the flags':\n%s", out.String())
	}
}

// `env` exports the running instance's bind address, not the flags' (#2335),
// and the flags' for a runtime file that predates the recorded settings.
func TestEnvUsesARunningInstancesBindAddress(t *testing.T) {
	for _, c := range []struct {
		name     string
		settings map[string]any
		want     string
	}{
		{"recorded", map[string]any{"mode": "ephemeral", "bindAddress": "127.0.0.7", "iamEnforcement": "off"}, "127.0.0.7:27301"},
		{"older", nil, "127.0.0.1:27301"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			raw := map[string]any{
				"services":  []string{"storage"},
				"endpoints": map[string]string{"storage": "127.0.0.7:27302", "metadata": "127.0.0.7:27301"},
			}
			if c.settings != nil {
				raw["settings"] = c.settings
			}
			writeFakeRunning(t, dir, "envbind", raw)
			var out strings.Builder
			if err := runEnv(context.Background(), []string{"--name", "envbind", "--state-dir", dir, "--format", "json"}, &out, io.Discard); err != nil {
				t.Fatal(err)
			}
			var vars map[string]string
			if err := json.Unmarshal([]byte(out.String()), &vars); err != nil {
				t.Fatalf("env --format json is not an object of strings: %v", err)
			}
			if got := vars["GCE_METADATA_HOST"]; got != c.want {
				t.Errorf("GCE_METADATA_HOST = %q, want %q", got, c.want)
			}
		})
	}
}

// A runtime file records every setting, false and off included, and nothing
// else: no secret or token, only whether a licence or terms were accepted.
func TestRuntimeFileRecordsTheSettings(t *testing.T) {
	cfg, err := config.Load(config.Options{Args: []string{"--name", "rec", "--state-dir", t.TempDir(), "--mode", "ephemeral",
		"--bind-address", "127.0.0.8", "--iam-enforcement", "on"}, Output: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	// Only the recorded boolean: nothing here starts SQL Server.
	cfg.AcceptMSSQLEULA = true
	b, err := json.Marshal(settingsOf(cfg))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"mode": "ephemeral", "bindAddress": "127.0.0.8", "iamEnforcement": "on",
		"allowUnconfinedContainers": false, "acceptMssqlEula": true, "acceptAlloydbOmniTerms": false,
		"acceptOracleInstantClientTerms": false}
	keys := func(m map[string]any) []string {
		var k []string
		for n := range m {
			k = append(k, n)
		}
		slices.Sort(k)
		return k
	}
	if !slices.Equal(keys(got), keys(want)) {
		t.Fatalf("recorded settings = %v, want exactly %v", keys(got), keys(want))
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("recorded %s = %v, want %v", k, got[k], v)
		}
	}

	// And they round-trip into the configuration status and env use.
	info := runtimeInfo{Services: []config.Service{config.ServiceStorage}, Settings: settingsOf(cfg)}
	plain, err := config.Load(config.Options{Args: []string{"--name", "rec", "--state-dir", t.TempDir()}, Output: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	served := servedConfig(plain, info, true)
	if served.Mode != config.ModeEphemeral || served.BindAddress != "127.0.0.8" || !served.IAMEnforced() ||
		served.AllowUnconfinedContainers || !served.AcceptMSSQLEULA || served.AlloyDB.AcceptOmniTerms {
		t.Errorf("servedConfig did not take the recorded settings: %+v", served)
	}
	if notLive := servedConfig(plain, info, false); notLive.Mode != plain.Mode || notLive.BindAddress != plain.BindAddress {
		t.Errorf("servedConfig applied the settings of an instance that is not running")
	}
}

func mustRunning(t *testing.T, cfg config.Config) runtimeInfo {
	t.Helper()
	info, live := running(cfg)
	if !live {
		t.Fatal("the faked instance is not running")
	}
	return info
}
