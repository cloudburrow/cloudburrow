//go:build compat

package compat

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLSelfServiceMaintenance2416 (#2416), in the sql shard.
// Through the official Go client (google.golang.org/api/sqladmin/v1): a
// new POSTGRES_16 instance answers maintenanceVersion
// POSTGRES_16_15.R20260921.00_00 and no availableMaintenanceVersions;
// insert with another maintenanceVersion is 400. Put on the older release
// POSTGRES_16_14.R20260708.00_00 (CloudBurrow's control endpoint), its
// databaseInstalledVersion, read from the server, is POSTGRES_16_14 and
// the newer release is available; an earlier version and another major
// version are 400. Then `gcloud sql instances describe` shows both, and
// `gcloud sql instances patch --maintenance-version` performs the
// self-service maintenance, after which the server is 16.15 again with no
// version left to move to.
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete, sql.operations.get
func TestCloudSQLSelfServiceMaintenance2416(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	const old, cur = "POSTGRES_16_14.R20260708.00_00", "POSTGRES_16_15.R20260921.00_00"
	svc := sqlAdminService(t, h)
	project := h.Project()
	name := fmt.Sprintf("ssm-%d", time.Now().UnixNano()%1e6)
	if _, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name + "x", DatabaseVersion: "POSTGRES_16", MaintenanceVersion: old,
		Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}}).Do(); err == nil {
		t.Errorf("insert with maintenanceVersion %s was taken", old)
	} else {
		wantHTTP(t, "insert with an old maintenanceVersion", err, http.StatusBadRequest)
	}
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "POSTGRES_16", RootPassword: "Root-pass1",
		Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if d, err := svc.Instances.Delete(project, name).Do(); err == nil {
			waitSQLOpDone(t, svc, project, d)
		}
	})
	if op = waitSQLOpDone(t, svc, project, op); op.Error != nil {
		t.Fatalf("create %s: %+v", name, op.Error.Errors[0])
	}
	in, err := svc.Instances.Get(project, name).Do()
	if err != nil || in.MaintenanceVersion != cur || len(in.AvailableMaintenanceVersions) != 0 || in.DatabaseInstalledVersion != "POSTGRES_16_15" {
		t.Fatalf("new instance: %q %v %q %v", in.MaintenanceVersion, in.AvailableMaintenanceVersions, in.DatabaseInstalledVersion, err)
	}

	url := "http://" + h.Endpoint(EnvSQLAdmin) + "/cloudburrow/v1/projects/" + project + "/instances/" + name + ":setMaintenanceVersion"
	res, err := instanceHTTP.Post(url, "application/json", bytes.NewBufferString(`{"maintenanceVersion":"`+old+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("setMaintenanceVersion: %d", res.StatusCode)
	}
	in, err = svc.Instances.Get(project, name).Do()
	if err != nil || in.MaintenanceVersion != old || in.DatabaseInstalledVersion != "POSTGRES_16_14" ||
		len(in.AvailableMaintenanceVersions) != 1 || in.AvailableMaintenanceVersions[0] != cur || in.State != "RUNNABLE" {
		t.Fatalf("on the old release: %q %v %q %s %v", in.MaintenanceVersion, in.AvailableMaintenanceVersions, in.DatabaseInstalledVersion, in.State, err)
	}
	for _, mv := range []string{"POSTGRES_16_13.R20260101.00_00", "POSTGRES_17_11.R20260921.00_00"} {
		_, err := svc.Instances.Patch(project, name, &sqladmin.DatabaseInstance{MaintenanceVersion: mv}).Do()
		wantHTTP(t, "patch to "+mv, err, http.StatusBadRequest)
	}

	g := newGcloudSession(t, h)
	out := g.must("sql", "instances", "describe", name, "--project", project, "--format=value(maintenanceVersion,availableMaintenanceVersions)")
	if !strings.Contains(out, old) || !strings.Contains(out, cur) {
		t.Errorf("gcloud describe: %q", out)
	}
	g.must("sql", "instances", "patch", name, "--project", project, "--maintenance-version="+cur, "--quiet")
	in, err = svc.Instances.Get(project, name).Do()
	if err != nil || in.MaintenanceVersion != cur || len(in.AvailableMaintenanceVersions) != 0 || in.DatabaseInstalledVersion != "POSTGRES_16_15" || in.State != "RUNNABLE" {
		t.Fatalf("after self-service maintenance: %q %v %q %s %v", in.MaintenanceVersion, in.AvailableMaintenanceVersions, in.DatabaseInstalledVersion, in.State, err)
	}
	ops, err := svc.Operations.List(project).Instance(name).Do()
	found := false
	for _, o := range ops.Items {
		found = found || (o.OperationType == "SELF_SERVICE_MAINTENANCE" && o.Status == "DONE" && o.Error == nil)
	}
	if err != nil || !found {
		t.Errorf("no finished SELF_SERVICE_MAINTENANCE operation: %v", err)
	}
	out = g.must("sql", "instances", "describe", name, "--project", project, "--format=value(maintenanceVersion)")
	if strings.TrimSpace(out) != cur {
		t.Errorf("gcloud describe after: %q", out)
	}
}
