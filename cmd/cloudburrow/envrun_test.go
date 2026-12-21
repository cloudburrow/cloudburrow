package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// Cloud Run v2 has CLOUDBURROW_RUN_ENDPOINT, like every other service the CLI
// hosts, so code that deploys or lists services builds its client from it
// instead of hard-coding 9004 (#707). Pinned as a golden.
func TestEnvRunGolden(t *testing.T) {
	cfg := formatsConfig(t, "run")
	var shell bytes.Buffer
	writeShell(&shell, envVars(cfg, cfg.DefaultProject(), "/host/only/adc.json"))
	envGolden(t, "run_shell", shell.Bytes())
	if !strings.Contains(shell.String(), `export CLOUDBURROW_RUN_ENDPOINT="127.0.0.1:9004"`) {
		t.Errorf("env does not export the Run endpoint:\n%s", shell.String())
	}
}

// The variable follows --port-base like the port it names.
func TestEnvRunEndpointFollowsThePortBase(t *testing.T) {
	cfg, err := config.Load(config.Options{
		Args:   []string{"--name", "golden", "--state-dir", t.TempDir(), "--services", "run", "--port-base", "9100"},
		Getenv: func(string) string { return "" },
	})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, v := range envVars(cfg, cfg.DefaultProject(), "/adc.json") {
		got[v.Name] = v.Value
	}
	if got["CLOUDBURROW_RUN_ENDPOINT"] != "127.0.0.1:9104" {
		t.Errorf("CLOUDBURROW_RUN_ENDPOINT = %q under --port-base 9100, want 127.0.0.1:9104", got["CLOUDBURROW_RUN_ENDPOINT"])
	}
}

// With run enabled, `env` exports gcloud's run override at this instance,
// as gcloud-setup writes it, and not the local refusal (#3297): gcloud
// reads the variable over the configuration file, so the refusal said run
// was "not served by this instance" while it was. Without run, run is
// refused as before.
func TestEnvGcloudRunOverride3297(t *testing.T) {
	for _, tc := range []struct {
		services string
		want     string
	}{
		{"run", "http://run.localhost:9104/"},
		{"storage", "/_cloudburrow/unserved/run/"},
	} {
		cfg, err := config.Load(config.Options{
			Args:   []string{"--name", "golden", "--state-dir", t.TempDir(), "--services", tc.services, "--port-base", "9100"},
			Getenv: func(string) string { return "" },
		})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string][]string{}
		for _, v := range envOutputVars("shell", cfg, envVars(cfg, cfg.DefaultProject(), "/adc.json")) {
			got[v.Name] = append(got[v.Name], v.Value)
		}
		run := got["CLOUDSDK_API_ENDPOINT_OVERRIDES_RUN"]
		if len(run) != 1 || !strings.HasSuffix(run[0], tc.want) {
			t.Errorf("--services %s: CLOUDSDK_API_ENDPOINT_OVERRIDES_RUN = %q, want one value ending %q", tc.services, run, tc.want)
		}
		if tc.services == "run" {
			for _, p := range []string{"ARTIFACTREGISTRY", "CLOUDBUILD", "CLOUDFUNCTIONS"} {
				if v := got["CLOUDSDK_API_ENDPOINT_OVERRIDES_"+p]; len(v) != 1 || v[0] != "http://127.0.0.1:9104/" {
					t.Errorf("CLOUDSDK_API_ENDPOINT_OVERRIDES_%s = %q, want the Run port", p, v)
				}
			}
		}
	}
	// In a container, run.localhost is the container: rewritten as any
	// loopback host is.
	if got := toContainerHost("http://run.localhost:9104/"); got != "http://"+composeHost+":9104/" {
		t.Errorf("toContainerHost(run.localhost) = %q", got)
	}
}
