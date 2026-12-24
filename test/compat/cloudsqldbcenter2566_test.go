//go:build compat

package compat

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// sqlDBCenterRaw reads an instance's Database Center settings as the API
// answers them: the Go client's bool cannot tell false from absent.
func sqlDBCenterRaw(t *testing.T, h *Harness, project, name string) (enabled *bool, state *string) {
	t.Helper()
	res, err := instanceHTTP.Get("http://" + h.Endpoint(EnvSQLAdmin) + "/v1/projects/" + project + "/instances/" + name)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var in struct {
		Enabled *bool   `json:"databaseCenterIntegrationEnabled"`
		State   *string `json:"databaseCenterIntegration"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&in) != nil {
		t.Fatalf("get %s: %d", name, res.StatusCode)
	}
	return in.Enabled, in.State
}

// TestCloudSQLDatabaseCenterIntegration2566 (#2566), in the sql shard:
// through the official Go client (google.golang.org/api/sqladmin/v1), a
// POSTGRES_17 instance created with databaseCenterIntegrationEnabled false
// answers false (a BoolValue: presence is kept), and never had
// databaseCenterIntegration; patched to true, then given
// databaseCenterIntegration DISABLED, it answers each, each patch done at
// once with the instance RUNNABLE (no restart); a value outside the enum
// is 400 naming the field. Then gcloud's hidden
// --no-database-center-integration-enabled,
// --database-center-integration=enabled and
// --clear-database-center-integration (in the pinned gcloud 593.0.0;
// skipped on a gcloud that does not have them) change what `gcloud sql
// instances describe` answers.
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete
func TestCloudSQLDatabaseCenterIntegration2566(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	name := fmt.Sprintf("dbc-%d", time.Now().UnixNano()%1e6)

	if enabled, state := sqlDBCenterRaw(t, h, project, "postgres"); enabled != nil || state != nil {
		t.Errorf("an instance never given them answers %v %v; want neither", enabled, state)
	}
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "POSTGRES_17", RootPassword: "Root-pass1",
		Settings:                         &sqladmin.Settings{Tier: "db-custom-1-3840"},
		DatabaseCenterIntegrationEnabled: false, ForceSendFields: []string{"DatabaseCenterIntegrationEnabled"}}).Do()
	if err != nil {
		t.Fatalf("insert with databaseCenterIntegrationEnabled false: %v", err)
	}
	t.Cleanup(func() {
		if d, err := svc.Instances.Delete(project, name).Do(); err == nil {
			waitSQLOpDone(t, svc, project, d)
		}
	})
	if op = waitSQLOpDone(t, svc, project, op); op.Error != nil {
		t.Fatalf("create: %+v", op.Error.Errors[0])
	}
	if enabled, state := sqlDBCenterRaw(t, h, project, name); enabled == nil || *enabled || state != nil {
		t.Errorf("created with false: %v %v; want false and no databaseCenterIntegration", enabled, state)
	}

	patch := func(what string, in *sqladmin.DatabaseInstance) {
		t.Helper()
		op, err := svc.Instances.Patch(project, name, in).Do()
		if err != nil {
			t.Fatalf("patch %s: %v", what, err)
		}
		if op.Status != "DONE" {
			t.Errorf("patch %s: operation %s, want DONE at once (metadata only, no restart)", what, op.Status)
		}
		got, err := svc.Instances.Get(project, name).Do()
		if err != nil || got.State != "RUNNABLE" {
			t.Errorf("after patch %s: %v %v; want RUNNABLE", what, err, got)
		}
	}
	patch("true", &sqladmin.DatabaseInstance{DatabaseCenterIntegrationEnabled: true})
	if got, err := svc.Instances.Get(project, name).Do(); err != nil || !got.DatabaseCenterIntegrationEnabled || got.DatabaseCenterIntegration != "" {
		t.Errorf("patched to true: %v %v %q", err, got.DatabaseCenterIntegrationEnabled, got.DatabaseCenterIntegration)
	}
	patch("DISABLED", &sqladmin.DatabaseInstance{DatabaseCenterIntegration: "DISABLED"})
	if got, err := svc.Instances.Get(project, name).Do(); err != nil || !got.DatabaseCenterIntegrationEnabled || got.DatabaseCenterIntegration != "DISABLED" {
		t.Errorf("patched to DISABLED: %v %v %q; want true kept and DISABLED", err, got.DatabaseCenterIntegrationEnabled, got.DatabaseCenterIntegration)
	}
	_, err = svc.Instances.Patch(project, name, &sqladmin.DatabaseInstance{DatabaseCenterIntegration: "ON"}).Do()
	wantHTTP(t, "databaseCenterIntegration ON", err, http.StatusBadRequest)
	if err == nil || !strings.Contains(err.Error(), "database_center_integration") {
		t.Errorf("databaseCenterIntegration ON: %v; want the field named", err)
	}

	// gcloud's flags (hidden in gcloud 593.0.0 and 594.0.1, b/531563818).
	g := newGcloudSession(t, h)
	out, err := g.run(nil, "sql", "instances", "patch", name, "--project", project, "--no-database-center-integration-enabled", "--quiet")
	if err != nil && strings.Contains(out, "unrecognized arguments") {
		t.Skipf("this gcloud has no --database-center-integration-enabled: %s", out)
	}
	if err != nil {
		t.Fatalf("gcloud patch --no-database-center-integration-enabled: %v %s", err, out)
	}
	describe := func(field string) string {
		return strings.TrimSpace(g.must("sql", "instances", "describe", name, "--project", project, "--format=value("+field+")"))
	}
	if got := describe("databaseCenterIntegrationEnabled"); got != "False" {
		t.Errorf("gcloud describe after --no-database-center-integration-enabled: %q, want False", got)
	}
	g.must("sql", "instances", "patch", name, "--project", project, "--database-center-integration=enabled", "--quiet")
	if got := describe("databaseCenterIntegration"); got != "ENABLED" {
		t.Errorf("gcloud describe after --database-center-integration=enabled: %q, want ENABLED", got)
	}
	g.must("sql", "instances", "patch", name, "--project", project, "--clear-database-center-integration", "--quiet")
	if got := describe("databaseCenterIntegration"); got != "" {
		t.Errorf("gcloud describe after --clear-database-center-integration: %q, want none", got)
	}
	if enabled, state := sqlDBCenterRaw(t, h, project, name); enabled == nil || *enabled || state != nil {
		t.Errorf("after gcloud's patches: %v %v; want false and no databaseCenterIntegration", enabled, state)
	}
}
