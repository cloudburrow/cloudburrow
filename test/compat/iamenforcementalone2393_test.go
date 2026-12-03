//go:build compat

package compat

import (
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// hostCallerServiceIDs are the services whose in-cluster pods ask the
// host's evaluator under --iam-enforcement=on (cmd/cloudburrow's
// hostCallerServices, #2393): before #2393 Spanner's, Bigtable's,
// Firestore's and Datastore's fronts were given its address only beside
// BigQuery, Cloud Storage or Pub/Sub.
var hostCallerServiceIDs = []string{"bigquery", "storage", "pubsub", "firestore", "datastore", "spanner", "bigtable"}

// requireServedAlone skips unless the instance under test enforces IAM and
// serves id and none of the other services whose pods ask the host
// (hostCallerServiceIDs), as `cloudburrow status` reports it. ci.yml's
// iam shard starts such an instance for each of these tests (its alone
// step, scripts/compat-shards.sh).
func requireServedAlone(t *testing.T, id string) {
	t.Helper()
	requireIAMEnforcement(t)
	cli := os.Getenv(EnvCLI)
	if cli == "" {
		t.Skipf("%s is not set: the instance's services cannot be read", EnvCLI)
	}
	out, err := exec.Command(cli, append([]string{"status", "--format", "json"}, cliArgs()...)...).Output()
	var st struct {
		Services []struct {
			ID string `json:"id"`
		} `json:"services"`
	}
	if jerr := json.Unmarshal(out, &st); jerr != nil {
		t.Fatalf("status --format json (%v): %v\n%s", err, jerr, out)
	}
	served := map[string]bool{}
	for _, s := range st.Services {
		served[s.ID] = true
	}
	if !served[id] {
		t.Skipf("the instance does not serve %s", id)
	}
	var others []string
	for _, s := range hostCallerServiceIDs {
		if served[s] && s != id {
			others = append(others, s)
		}
	}
	if len(others) > 0 {
		t.Skipf("the instance serves %s beside %s: this test is for an instance of %s alone", strings.Join(others, ", "), id, id)
	}
}

// covers: google.spanner.v1.Spanner/CreateSession, google.spanner.v1.Spanner/ExecuteStreamingSql, google.spanner.v1.Spanner/Commit, google.spanner.admin.database.v1.DatabaseAdmin/GetDatabaseDdl
//
// TestIAMEnforcementSpannerAlone2393 is TestIAMEnforcementSpanner on an
// instance that serves Spanner and no other service whose pods ask the
// host (`up --services spanner --iam-enforcement=on`, #2393): with the
// official Spanner clients, a caller without a role is refused
// PERMISSION_DENIED "Caller is missing IAM permission P on resource R.",
// Google's text, and is let through once granted; before #2393 the front
// was never given the host's evaluator there, so every call went through.
func TestIAMEnforcementSpannerAlone2393(t *testing.T) {
	requireServedAlone(t, "spanner")
	TestIAMEnforcementSpanner(t)
}

// covers: google.bigtable.v2.Bigtable/ReadRows, google.bigtable.v2.Bigtable/MutateRow, google.bigtable.admin.v2.BigtableTableAdmin/GetTable
//
// TestIAMEnforcementBigtableAlone2393 is TestIAMEnforcementBigtable on an
// instance that serves Bigtable alone (#2393): with the official Bigtable
// clients, PERMISSION_DENIED "Permission 'P' denied on resource 'R' (or it
// may not exist)." until Bigtable Reader, then User, is granted.
func TestIAMEnforcementBigtableAlone2393(t *testing.T) {
	requireServedAlone(t, "bigtable")
	TestIAMEnforcementBigtable(t)
}
