//go:build compat

package compat

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// The connectors' listeners, read here and nowhere else in test/compat
// (#3031; test/repo's TestCompatConnectorListenersReadInOnePlace keeps it
// so): each helper returns the harness's variable when it is set, "" when
// the instance under test holds the default port itself, and fails the test
// otherwise (connectorListener.resolve).

// EnvCloudSQLConnector is the Cloud SQL connectors' TLS listener (#1364),
// set when it is not at 3307.
const EnvCloudSQLConnector = "CLOUDBURROW_TEST_CLOUDSQL_CONNECTOR"

// EnvAlloyDBConnector is the AlloyDB connectors' listener when it is not at
// port 5433 (--alloydb-connector or --port-base moved it, #2386, or another
// instance holds it).
const EnvAlloyDBConnector = "CLOUDBURROW_TEST_ALLOYDB_CONNECTOR"

var instanceUnderTest struct {
	once   sync.Once
	report instanceReport
}

// reportInstanceUnderTest is the CLI's `env` and `status` for
// CLOUDBURROW_TEST_CLI_ARGS, read once.
func reportInstanceUnderTest() instanceReport {
	instanceUnderTest.once.Do(func() {
		r := &instanceUnderTest.report
		cli := os.Getenv(EnvCLI)
		if r.cli = cli != ""; !r.cli {
			return
		}
		args := cliArgs()
		out, err := exec.Command(cli, append([]string{"env", "--format", "json"}, args...)...).Output()
		if err == nil {
			err = json.Unmarshal(out, &r.env)
		}
		if err != nil {
			r.err = fmt.Errorf("`cloudburrow env --format json %s`: %v%s", strings.Join(args, " "), err, stderrOf(err))
			return
		}
		// status exits 3 when the instance is not running and 4 when it is
		// not ready, and prints its report either way.
		out, err = exec.Command(cli, append([]string{"status", "--format", "json"}, args...)...).Output()
		var ee *exec.ExitError
		if err != nil && !(errors.As(err, &ee) && (ee.ExitCode() == 3 || ee.ExitCode() == 4)) {
			r.err = fmt.Errorf("`cloudburrow status --format json %s`: %v%s", strings.Join(args, " "), err, stderrOf(err))
			return
		}
		var st targetStatus
		if err := json.Unmarshal(out, &st); err != nil {
			r.err = fmt.Errorf("`cloudburrow status --format json %s` printed no JSON object: %v", strings.Join(args, " "), err)
			return
		}
		r.instance = st.Instance
	})
	return instanceUnderTest.report
}

// cloudSQLConnectorRedirect is where a dial of the Cloud SQL connectors'
// port 3307 must go: the listener's host:port, or "" when the instance under
// test holds 3307 itself (CI's shards, which pass no --cloudsql-connector).
func cloudSQLConnectorRedirect(t testing.TB) string {
	t.Helper()
	harness := strings.TrimSpace(os.Getenv(EnvCloudSQLConnector))
	if harness != "" {
		return harness // TestMain checked it against the CLI's report
	}
	holder := ""
	// The listener binds the instance's bind address (127.0.0.1, or all).
	for _, addr := range []string{"127.0.0.1:3307", "0.0.0.0:3307", "[::]:3307"} {
		if holder = sqladmin.ConnectorHolder(addr); holder != "" {
			break
		}
	}
	l, err := cloudSQLConnectorListener.resolve(harness, reportInstanceUnderTest(), holder)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// cloudSQLConnectorAddress is the address the Cloud SQL connector listener
// of the instance under test is reached at from this machine: its
// listener, or 127.0.0.1:3307 when it holds that itself.
func cloudSQLConnectorAddress(t testing.TB) string {
	t.Helper()
	if l := cloudSQLConnectorRedirect(t); l != "" {
		return l
	}
	return net.JoinHostPort("127.0.0.1", cloudSQLConnectorListener.port)
}

// alloyDBConnectorRedirect is where a dial of the AlloyDB connectors' port
// 5433 must go: the listener, or "" when the instance under test holds 5433
// at the address GetConnectionInfo reports. The listener moves off a taken
// 5433 by itself and `env` reports where, which resolve checks.
func alloyDBConnectorRedirect(t testing.TB) string {
	t.Helper()
	harness := strings.TrimSpace(os.Getenv(EnvAlloyDBConnector))
	if harness != "" {
		return harness // TestMain checked it against the CLI's report
	}
	l, err := alloyDBConnectorListener.resolve(harness, reportInstanceUnderTest(), "")
	if err != nil {
		t.Fatal(err)
	}
	return l
}
