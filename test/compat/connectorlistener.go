package compat

import (
	"fmt"
	"net"
	"strings"
)

// The Cloud SQL and AlloyDB connectors dial a fixed port (3307, 5433) at the
// address the Admin API reports. An instance whose listener is elsewhere
// (--cloudsql-connector, --alloydb-connector, or another instance holding the
// port) needs every dialer redirected to it, from the harness's
// CLOUDBURROW_TEST_CLOUDSQL_CONNECTOR or CLOUDBURROW_TEST_ALLOYDB_CONNECTOR.
// When that variable is unset a test used to dial the default port anyway,
// and a local sql-shard run reached the demo instance's 127.0.0.1:3307
// because the shard did not export CLOUDSQL_CONNECTOR (#3031). Now the
// default is used only when the instance under test is known to hold it;
// otherwise the test fails and says why. Every compat test reads the
// listeners through connectorlisteners_test.go, which applies this.

// connectorListener is one connector listener the harness may be told of.
type connectorListener struct {
	// product names it in messages.
	product string
	// shardVar is the compat-env.sh name (TEST_VARS), without the
	// CLOUDBURROW_TEST_ prefix.
	shardVar string
	// envVar is what `cloudburrow env` exports when the listener is not at
	// the default.
	envVar string
	// port is the one the connectors dial.
	port string
	// flag moves the listener.
	flag string
}

var (
	cloudSQLConnectorListener = connectorListener{
		product: "Cloud SQL", shardVar: "CLOUDSQL_CONNECTOR",
		envVar: "CLOUDBURROW_CLOUDSQL_CONNECTOR_ENDPOINT", port: "3307", flag: "--cloudsql-connector",
	}
	alloyDBConnectorListener = connectorListener{
		product: "AlloyDB", shardVar: "ALLOYDB_CONNECTOR",
		envVar: "CLOUDBURROW_ALLOYDB_CONNECTOR_ENDPOINT", port: "5433", flag: "--alloydb-connector",
	}
)

// redirect is where a connector's dial of addr goes when the listener has
// moved to listener: addr's own host on the listener's port (#3379). The
// connector dials the instance's address at the default port, and the
// instance serves its connections at that address on the moved port: its
// own loopback address on Linux (127.0.0.2 onwards, whose server
// certificate names that address, not the shared listener's 127.0.0.1),
// the listener's host where it has none (macOS without aliases). Sending
// the whole dial to listener failed TLS verification on Linux ("certificate
// is valid for 127.0.0.1, not 127.0.0.2"), so only the port moves. A dial
// of another port is refused.
func (c connectorListener) redirect(addr, listener string) (string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || port != c.port {
		return "", fmt.Errorf("the connector dialed %s, want port %s", addr, c.port)
	}
	_, lport, err := net.SplitHostPort(listener)
	if err != nil || lport == "" {
		return "", fmt.Errorf("the %s connectors' listener %q: want host:port", c.product, listener)
	}
	return net.JoinHostPort(host, lport), nil
}

// harnessVar is the harness's variable for the listener.
func (c connectorListener) harnessVar() string { return "CLOUDBURROW_TEST_" + c.shardVar }

// instanceReport is what the CLI says about the instance under test.
type instanceReport struct {
	// cli is false when CLOUDBURROW_TEST_CLI is not set: nothing reports.
	cli bool
	// err is why `cloudburrow env`/`status` could not be read.
	err error
	// env is `cloudburrow env --format json`.
	env map[string]string
	// instance is `cloudburrow status --format json`'s instance name.
	instance string
}

// resolve says where a dial of the connectors' port must go: harness, the
// harness's variable, when it is set (TestMain has checked it against the
// CLI's report, checkTarget); "" when it is unset and the instance under
// test holds the default port itself; and an error otherwise. holder is the
// instance whose running listener recorded the default address ("" when
// none did, or for AlloyDB, whose listener moves off a taken 5433 by itself
// and reports where).
func (c connectorListener) resolve(harness string, r instanceReport, holder string) (string, error) {
	if harness = strings.TrimSpace(harness); harness != "" {
		return harness, nil
	}
	fix := fmt.Sprintf("export %s (the shard's TEST_VARS must name %s in scripts/compat-shards.sh; "+
		"compat-env.sh sets it from `cloudburrow env`)", c.harnessVar(), c.shardVar)
	switch {
	case !r.cli:
		return "", fmt.Errorf("%s is unset and CLOUDBURROW_TEST_CLI is not set, so nothing says the instance under test "+
			"holds the %s connectors' port %s; the test would dial whichever listener has it, possibly another instance's (#3031). %s",
			c.harnessVar(), c.product, c.port, fix)
	case r.err != nil:
		return "", fmt.Errorf("%s is unset and the CLI's report of the instance under test could not be read (%v), so nothing says "+
			"it holds the %s connectors' port %s (#3031). %s", c.harnessVar(), r.err, c.product, c.port, fix)
	case strings.TrimSpace(r.env[c.envVar]) != "":
		return "", fmt.Errorf("%s is unset, but the instance under test's %s connector listener is at %s (`cloudburrow env` %s): "+
			"a dial of port %s would reach another listener, possibly another instance's such as the demo's (#3031). %s",
			c.harnessVar(), c.product, r.env[c.envVar], c.envVar, c.port, fix)
	case holder != "" && holder != r.instance:
		return "", fmt.Errorf("%s is unset, and port %s is held by CloudBurrow instance %q, not the instance under test %q (#3031): "+
			"start the instance under test with %s on a port of its own and %s",
			c.harnessVar(), c.port, holder, r.instance, c.flag, fix)
	}
	return "", nil
}
