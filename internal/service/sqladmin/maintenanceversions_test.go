package sqladmin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"

	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
)

const (
	mv1614 = "POSTGRES_16_14.R20260708.00_00"
	mv1615 = "POSTGRES_16_15.R20260921.00_00"
)

func setMaintVersion(t *testing.T, url, project, name, mv string) {
	t.Helper()
	res, err := apiauthtest.Client().Post(url+MaintenanceControlPrefix+project+"/instances/"+name+":setMaintenanceVersion", "application/json",
		bytes.NewBufferString(`{"maintenanceVersion":"`+mv+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("setMaintenanceVersion %s: %d %v", mv, res.StatusCode, out)
	}
}

// TestSelfServiceMaintenance2416: a new instance answers its version's
// newest maintenance version and none available; insert with another is
// 400; on an older release it lists the newer one, and patch to it is a
// SELF_SERVICE_MAINTENANCE operation that restarts the replica, then the
// primary, on the new release's image. An earlier version, another major
// version, an unknown one and a stopped instance are refused.
func TestSelfServiceMaintenance2416(t *testing.T) {
	prov := newPoolProv()
	srv := NewServer("", newFake())
	srv.EnableInstanceWrites(prov, "")
	ts := serve(t, srv)
	svc, err := sqladmin.NewService(context.Background(), option.WithEndpoint(ts.URL+"/"), apiauthtest.REST())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "pgx", DatabaseVersion: "POSTGRES_16", MaintenanceVersion: mv1614,
		Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}}).Do(); err == nil || !strings.Contains(err.Error(), "cannot be set when an instance is created") {
		t.Fatalf("insert with an old maintenance version: %v", err)
	}
	op, err := svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "pgv", DatabaseVersion: "POSTGRES_16",
		Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	wait(t, svc, "proj", op)
	in, err := svc.Instances.Get("proj", "pgv").Do()
	if err != nil || in.MaintenanceVersion != mv1615 || len(in.AvailableMaintenanceVersions) != 0 {
		t.Fatalf("new instance: %q %v %v", in.MaintenanceVersion, in.AvailableMaintenanceVersions, err)
	}
	op, err = svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: "pgv-r", MasterInstanceName: "pgv", DatabaseVersion: "POSTGRES_16",
		Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	wait(t, svc, "proj", op)
	for _, n := range []string{"pgv-r", "pgv"} {
		setMaintVersion(t, ts.URL, "proj", n, mv1614)
		if got := startedMV(prov, n); got != mv1614 {
			t.Fatalf("%s started on %q", n, got)
		}
	}
	in, err = svc.Instances.Get("proj", "pgv").Do()
	if err != nil || in.MaintenanceVersion != mv1614 || len(in.AvailableMaintenanceVersions) != 1 || in.AvailableMaintenanceVersions[0] != mv1615 {
		t.Fatalf("old release: %q %v %v", in.MaintenanceVersion, in.AvailableMaintenanceVersions, err)
	}
	for _, tc := range []struct{ mv, want string }{
		{"POSTGRES_16_13.R20260101.00_00", "earlier than the current maintenance version"},
		{"POSTGRES_17_11.R20260921.00_00", "major version"},
		{"MYSQL_8_4_11.R20260921.00_00", "major version"},
		{"POSTGRES_16_16.R20261126.04_08", "not available for this instance; its available maintenance versions are " + mv1615},
	} {
		if _, err := svc.Instances.Patch("proj", "pgv", &sqladmin.DatabaseInstance{MaintenanceVersion: tc.mv}).Do(); err == nil ||
			!strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "400") {
			t.Errorf("patch to %s: %v, want 400 %s", tc.mv, err, tc.want)
		}
	}
	op, err = svc.Instances.Patch("proj", "pgv", &sqladmin.DatabaseInstance{MaintenanceVersion: mv1615}).Do()
	if err != nil || op.OperationType != "SELF_SERVICE_MAINTENANCE" {
		t.Fatalf("self-service maintenance: %+v %v", op, err)
	}
	wait(t, svc, "proj", op)
	for _, n := range []string{"pgv", "pgv-r"} {
		got, err := svc.Instances.Get("proj", n).Do()
		if err != nil || got.MaintenanceVersion != mv1615 || len(got.AvailableMaintenanceVersions) != 0 || got.State != "RUNNABLE" {
			t.Errorf("%s after: %q %v %v", n, got.MaintenanceVersion, got.AvailableMaintenanceVersions, err)
		}
		if startedMV(prov, n) != mv1615 {
			t.Errorf("%s's server started on %q", n, startedMV(prov, n))
		}
	}
	// The same version again changes nothing; back is refused.
	if op, err := svc.Instances.Patch("proj", "pgv", &sqladmin.DatabaseInstance{MaintenanceVersion: mv1615}).Do(); err != nil || op.OperationType != "UPDATE" {
		t.Errorf("patch to the current version: %+v %v", op, err)
	}
	if _, err := svc.Instances.Patch("proj", "pgv", &sqladmin.DatabaseInstance{MaintenanceVersion: mv1614}).Do(); err == nil || !strings.Contains(err.Error(), "earlier") {
		t.Errorf("patch back: %v", err)
	}
	// A stopped instance.
	setMaintVersion(t, ts.URL, "proj", "pgv-r", mv1614)
	op, err = svc.Instances.Patch("proj", "pgv", &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{ActivationPolicy: "NEVER"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	wait(t, svc, "proj", op)
	setMaintVersionDirect(t, srv, "pgv", mv1614)
	if _, err := svc.Instances.Patch("proj", "pgv", &sqladmin.DatabaseInstance{MaintenanceVersion: mv1615}).Do(); err == nil || !strings.Contains(err.Error(), "stopped instance") {
		t.Errorf("patch of a stopped instance: %v", err)
	}
	// A replica on its own.
	op, err = svc.Instances.Patch("proj", "pgv-r", &sqladmin.DatabaseInstance{MaintenanceVersion: mv1615}).Do()
	if err != nil || op.OperationType != "SELF_SERVICE_MAINTENANCE" {
		t.Fatalf("replica's self-service maintenance: %+v %v", op, err)
	}
	wait(t, svc, "proj", op)
	if got, _ := svc.Instances.Get("proj", "pgv-r").Do(); got == nil || got.MaintenanceVersion != mv1615 {
		t.Errorf("replica after: %+v", got)
	}
}

// setMaintVersionDirect records mv on a stopped instance, which the
// control endpoint (a restart) cannot.
func setMaintVersionDirect(t *testing.T, srv *Server, name, mv string) {
	t.Helper()
	srv.emu.Lock()
	defer srv.emu.Unlock()
	c := srv.writes.byName[name]
	sp := c.spec
	sp.MaintenanceVersion = mv
	c.spec = sp
}

// TestMaintenanceVersionTarget2416 checks the refusals' rules directly,
// MySQL's minor version among them.
func TestMaintenanceVersionTarget2416(t *testing.T) {
	my := Spec{DatabaseVersion: "MYSQL_8_4"}
	if err := checkMaintenanceTarget(my, "MYSQL_8_4_13.R20261013.02_15"); err == nil || !strings.Contains(err.Error(), "minor version") {
		t.Errorf("MySQL minor version: %v", err)
	}
	if err := checkMaintenanceTarget(Spec{DatabaseVersion: "SQLSERVER_2022_STANDARD"}, "SQLSERVER_2022_STANDARD_CU16.R20260101.00_00"); err == nil ||
		!strings.Contains(err.Error(), "does not implement") {
		t.Errorf("SQL Server: %v", err)
	}
	if got := upMaintenanceVersion("POSTGRES_17", "POSTGRES_17_11"); got != "POSTGRES_17_11.R20260921.00_00" {
		t.Errorf("up server's maintenance version %q", got)
	}
	// An instance kept from before #2416 runs its version's newest.
	if got := (Spec{DatabaseVersion: "POSTGRES_16"}).maintenanceVersion(); got != mv1615 {
		t.Errorf("unset maintenance version %q", got)
	}
}

func startedMV(p *poolProv, n string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.started[n].MaintenanceVersion
}
