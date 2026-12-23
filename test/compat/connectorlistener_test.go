package compat

import (
	"errors"
	"strings"
	"testing"
)

// TestConnectorListenerDefaultOnlyWhenOwned (#3031): a test dials the
// connectors' default port only when the instance under test holds it;
// with the listener elsewhere and the harness not told, or no way to tell,
// it fails and names the variable the shard must export.
func TestConnectorListenerDefaultOnlyWhenOwned(t *testing.T) {
	ci := instanceReport{cli: true, env: map[string]string{"CLOUDSDK_CORE_PROJECT": "p"}, instance: "compat"}
	moved := instanceReport{cli: true, env: map[string]string{
		"CLOUDBURROW_CLOUDSQL_CONNECTOR_ENDPOINT": "127.0.0.1:23307",
		"CLOUDBURROW_ALLOYDB_CONNECTOR_ENDPOINT":  "127.0.0.1:25433",
	}, instance: "w3031"}
	for _, c := range []struct {
		name     string
		l        connectorListener
		harness  string
		report   instanceReport
		holder   string
		want     string
		wantErrs []string
	}{
		// CI: no --cloudsql-connector, the instance holds 3307 itself.
		{name: "default, owned", l: cloudSQLConnectorListener, report: ci, holder: "compat"},
		{name: "default, no record", l: cloudSQLConnectorListener, report: ci},
		{name: "alloydb default", l: alloyDBConnectorListener, report: ci},
		{name: "harness set", l: cloudSQLConnectorListener, harness: " 127.0.0.1:23307 ", report: moved, want: "127.0.0.1:23307"},
		{name: "alloydb harness set", l: alloyDBConnectorListener, harness: "127.0.0.1:25433", report: moved, want: "127.0.0.1:25433"},
		// The #3031 run: the shard left the variable out, the instance's
		// listener is elsewhere, and 3307 is the demo's.
		{name: "moved, not exported", l: cloudSQLConnectorListener, report: moved, holder: "demo",
			wantErrs: []string{"CLOUDBURROW_TEST_CLOUDSQL_CONNECTOR is unset", "127.0.0.1:23307", "CLOUDSQL_CONNECTOR in scripts/compat-shards.sh"}},
		{name: "alloydb moved, not exported", l: alloyDBConnectorListener, report: moved,
			wantErrs: []string{"CLOUDBURROW_TEST_ALLOYDB_CONNECTOR is unset", "127.0.0.1:25433", "port 5433"}},
		{name: "another instance holds 3307", l: cloudSQLConnectorListener, report: instanceReport{cli: true, env: map[string]string{}, instance: "w3031"}, holder: "demo",
			wantErrs: []string{`instance "demo"`, `instance under test "w3031"`, "--cloudsql-connector"}},
		{name: "no CLI", l: cloudSQLConnectorListener, report: instanceReport{},
			wantErrs: []string{"CLOUDBURROW_TEST_CLI is not set", "port 3307"}},
		{name: "CLI failed", l: alloyDBConnectorListener, report: instanceReport{cli: true, err: errors.New("exit status 1")},
			wantErrs: []string{"exit status 1", "ALLOYDB_CONNECTOR"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := c.l.resolve(c.harness, c.report, c.holder)
			if len(c.wantErrs) == 0 {
				if err != nil || got != c.want {
					t.Fatalf("resolve = %q, %v; want %q", got, err, c.want)
				}
				return
			}
			if err == nil {
				t.Fatalf("resolve = %q, want an error", got)
			}
			for _, w := range c.wantErrs {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("the error does not say %q: %v", w, err)
				}
			}
		})
	}
}

// TestAlloyDBConnectorRedirectKeepsHost (#3379): a moved AlloyDB listener
// redirects only the port; the connector still dials the instance's own
// address, whose server certificate names it (127.0.0.2 on Linux).
func TestAlloyDBConnectorRedirectKeepsHost(t *testing.T) {
	for _, c := range []struct {
		addr, listener, want, wantErr string
	}{
		{addr: "127.0.0.2:5433", listener: "127.0.0.1:25433", want: "127.0.0.2:25433"},
		{addr: "127.0.0.1:5433", listener: "127.0.0.1:25433", want: "127.0.0.1:25433"},
		{addr: "[::1]:5433", listener: "127.0.0.1:25433", want: "[::1]:25433"},
		{addr: "127.0.0.2:5432", listener: "127.0.0.1:25433", wantErr: "want port 5433"},
		{addr: "127.0.0.2", listener: "127.0.0.1:25433", wantErr: "want port 5433"},
		{addr: "127.0.0.2:5433", listener: "25433", wantErr: "want host:port"},
	} {
		got, err := alloyDBConnectorListener.redirect(c.addr, c.listener)
		if c.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("redirect(%q, %q) = %q, %v; want an error containing %q", c.addr, c.listener, got, err, c.wantErr)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("redirect(%q, %q) = %q, %v; want %q", c.addr, c.listener, got, err, c.want)
		}
	}
}
