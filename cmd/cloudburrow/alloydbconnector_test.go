package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/config"
)

// envAlloyDBConnector runs `env --offline --format plain` with args and
// returns the AlloyDB connector variable, never the rest: the output holds
// credentials.
func envAlloyDBConnector(t *testing.T, args ...string) (string, bool) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if err := run(append([]string{"env", "--offline", "--format", "plain"}, args...), &stdout, &stderr); err != nil {
		t.Fatalf("env = %v\n%s", err, stderr.String())
	}
	for _, line := range strings.Split(stdout.String(), "\n") {
		if v, ok := strings.CutPrefix(line, "CLOUDBURROW_ALLOYDB_CONNECTOR_ENDPOINT="); ok {
			return v, true
		}
	}
	return "", false
}

// TestEnvReportsTheAlloyDBConnector (#2386): at the default layout the
// connectors' listener is at 5433 and `env` exports no variable; with
// --port-base it is at the base + 85, and with --alloydb-connector where
// the flag puts it, which `env` exports for the application's dialer;
// once `up` recorded a moved listener, `env` with only --name and
// --state-dir reports it, and a flag passed to `env` still wins.
func TestEnvReportsTheAlloyDBConnector(t *testing.T) {
	dir := t.TempDir()
	base := []string{"--name", "adb-conn", "--state-dir", dir, "--services", "alloydb"}
	if v, ok := envAlloyDBConnector(t, base...); ok {
		t.Errorf("at the default layout, env exported the connector at %q", v)
	}
	if v, _ := envAlloyDBConnector(t, append(base, "--port-base", "23100")...); v != "127.0.0.1:23185" {
		t.Errorf("env --port-base 23100: connector = %q, want 127.0.0.1:23185", v)
	}
	if v, _ := envAlloyDBConnector(t, append(base, "--alloydb-connector", "127.0.0.1:23433")...); v != "127.0.0.1:23433" {
		t.Errorf("env --alloydb-connector: connector = %q, want 127.0.0.1:23433", v)
	}
	if v, ok := envAlloyDBConnector(t, append(base, "--alloydb-connector", "127.0.0.2:5433")...); ok {
		t.Errorf("env --alloydb-connector at port 5433 exported %q: the connectors reach it unredirected", v)
	}

	cfg, err := config.Load(config.Options{Args: append(append([]string{}, base...), "--port-base", "23100"),
		Getenv: func(string) string { return "" }})
	if err != nil {
		t.Fatal(err)
	}
	recordAlloyDBConnector(cfg, cfg.AlloyDBConnectorAddr())
	if v, _ := envAlloyDBConnector(t, base...); v != "127.0.0.1:23185" {
		t.Errorf("env without the base: connector = %q, want the recorded 127.0.0.1:23185", v)
	}
	if v, _ := envAlloyDBConnector(t, append(base, "--alloydb-connector", "127.0.0.1:23434")...); v != "127.0.0.1:23434" {
		t.Errorf("env --alloydb-connector after a record: connector = %q, want 127.0.0.1:23434", v)
	}
	recordAlloyDBConnector(cfg, "127.0.0.1:5433")
	if v, ok := envAlloyDBConnector(t, base...); ok {
		t.Errorf("after an up at 5433, env still exported the connector at %q", v)
	}
}

// TestAlloyDBInstancePorts (#2386): CLOUDBURROW_ALLOYDB_INSTANCE_PORTS is
// a range low-high of ports; anything else is refused.
func TestAlloyDBInstancePorts(t *testing.T) {
	got, err := alloyDBInstancePorts(" 20100-20103 ")
	if err != nil || len(got) != 4 || got[0] != 20100 || got[3] != 20103 {
		t.Errorf("20100-20103 = %v, %v; want 20100 to 20103", got, err)
	}
	for _, bad := range []string{"20100", "20103-20100", "0-10", "20100-70000", "a-b", "20100,20101"} {
		if got, err := alloyDBInstancePorts(bad); err == nil {
			t.Errorf("%q = %v; want refused", bad, got)
		}
	}
}
