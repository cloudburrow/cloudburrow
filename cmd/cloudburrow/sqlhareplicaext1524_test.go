package main

import (
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
)

// TestExternalSourceEnvForFailover1524: a REGIONAL replica of an external
// MySQL server fails over to a server that replicates from the source with
// the source representation's user, password and port (#1524).
func TestExternalSourceEnvForFailover1524(t *testing.T) {
	if got := externalSourceEnv(sqladmin.Spec{}); got != "" {
		t.Errorf("a replica of a Cloud SQL instance: %q", got)
	}
	got := externalSourceEnv(sqladmin.Spec{External: &sqladmin.ExternalSource{Host: "10.0.0.9", Port: 3307, User: "migrator", Password: "p'w"}})
	for _, want := range []string{"export CLOUDSQL_PRIMARY_USER=migrator\n", "export CLOUDSQL_PRIMARY_PORT=3307\n",
		"export CLOUDSQL_REPLICATION_PASSWORD='p'\\''w'\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("env %q lacks %q", got, want)
		}
	}
	if strings.Contains(got, "SSL") {
		t.Errorf("env with no TLS files: %q", got)
	}
}
