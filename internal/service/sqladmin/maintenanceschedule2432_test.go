package sqladmin

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
	"github.com/cloudburrow/cloudburrow/internal/components"
	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestMaintenanceEventMovesToNewestRelease2432 (#2432), on a fake clock
// (the time maintenanceTick and runMaintenance are given): a primary
// behind its version's newest release gets a maintenance event in its
// first window a week away, its replica none; a deny period skips the
// event and a later tick schedules another; rescheduleMaintenance's
// NEXT_AVAILABLE_WINDOW moves it a window on; when it runs, the replica,
// then the primary, start on the newest release's image in MAINTENANCE
// operations, and no further event is scheduled. A primary already on
// its newest release gets none.
func TestMaintenanceEventMovesToNewestRelease2432(t *testing.T) {
	prov := newPoolProv()
	srv := NewServer("", newFake())
	srv.EnableInstanceWrites(prov, "")
	ts := serve(t, srv)
	svc, err := sqladmin.NewService(context.Background(), option.WithEndpoint(ts.URL+"/"), apiauthtest.REST())
	if err != nil {
		t.Fatal(err)
	}
	for _, in := range []*sqladmin.DatabaseInstance{
		{Name: "pge", DatabaseVersion: "POSTGRES_16", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840",
			MaintenanceWindow: &sqladmin.MaintenanceWindow{Day: 7, Hour: 3, UpdateTrack: "stable"}}},
		{Name: "pge-r", MasterInstanceName: "pge", DatabaseVersion: "POSTGRES_16", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}},
	} {
		op, err := svc.Instances.Insert("proj", in).Do()
		if err != nil {
			t.Fatal(err)
		}
		wait(t, svc, "proj", op)
	}
	now := time.Now().UTC()
	srv.maintenanceTick(now)
	if sm := scheduled(t, svc, "pge"); sm != nil {
		t.Fatalf("an instance on its newest release got an event: %+v", sm)
	}
	for _, n := range []string{"pge-r", "pge"} {
		setMaintVersion(t, ts.URL, "proj", n, mv1614)
	}

	srv.maintenanceTick(now)
	sm := scheduled(t, svc, "pge")
	if sm == nil {
		t.Fatal("no maintenance event for an instance behind its newest release")
	}
	start, _ := time.Parse(time.RFC3339Nano, sm.StartTime)
	deadline, _ := time.Parse(time.RFC3339Nano, sm.ScheduleDeadlineTime)
	if start.Before(now.Add(7*24*time.Hour)) || start.After(now.Add(14*24*time.Hour)) || start.Weekday() != time.Sunday || start.Hour() != 3 ||
		!deadline.Equal(start.Add(28*24*time.Hour)) || !sm.CanReschedule {
		t.Errorf("event %+v: want the first Sunday 03:00 window a week after %s, deadline 28 days on", sm, now)
	}
	if r := scheduled(t, svc, "pge-r"); r != nil {
		t.Errorf("the replica got an event of its own: %+v", r)
	}

	// A deny maintenance period over the event skips it: nothing moves.
	srv.emu.Lock()
	sp := srv.writes.byName["pge"].spec
	sp.Settings = cloneSettings(sp.Settings)
	sp.Settings["denyMaintenancePeriods"] = []any{map[string]any{"startDate": start.AddDate(0, 0, -1).Format("2006-01-02"),
		"endDate": start.AddDate(0, 0, 1).Format("2006-01-02"), "time": "00:00:00"}}
	srv.writes.byName["pge"].spec = sp
	srv.emu.Unlock()
	srv.runMaintenance("pge", start)
	if got, _ := svc.Instances.Get("proj", "pge").Do(); got == nil || got.MaintenanceVersion != mv1614 || got.ScheduledMaintenance != nil {
		t.Fatalf("after a denied event: %+v", got)
	}
	srv.emu.Lock()
	sp = srv.writes.byName["pge"].spec
	sp.Settings = cloneSettings(sp.Settings)
	delete(sp.Settings, "denyMaintenancePeriods")
	srv.writes.byName["pge"].spec = sp
	srv.emu.Unlock()
	srv.maintenanceTick(now)
	if sm = scheduled(t, svc, "pge"); sm == nil {
		t.Fatal("no new event after the skipped one")
	}
	start, _ = time.Parse(time.RFC3339Nano, sm.StartTime)

	// NEXT_AVAILABLE_WINDOW: the next Sunday 03:00.
	if _, err := svc.Projects.Instances.RescheduleMaintenance("proj", "pge", &sqladmin.SqlInstancesRescheduleMaintenanceRequestBody{
		Reschedule: &sqladmin.Reschedule{RescheduleType: "NEXT_AVAILABLE_WINDOW"}}).Do(); err != nil {
		t.Fatal(err)
	}
	sm = scheduled(t, svc, "pge")
	if moved, _ := time.Parse(time.RFC3339Nano, sm.StartTime); !moved.Equal(start.AddDate(0, 0, 7)) {
		t.Fatalf("NEXT_AVAILABLE_WINDOW moved %s to %s", start, sm.StartTime)
	}
	start = start.AddDate(0, 0, 7)

	// Not yet due: nothing runs.
	srv.runMaintenance("pge", start.Add(-time.Minute))
	if startedMV(prov, "pge") != mv1614 {
		t.Fatal("the event ran before its start time")
	}
	srv.runMaintenance("pge", start)
	for _, n := range []string{"pge-r", "pge"} {
		got, err := svc.Instances.Get("proj", n).Do()
		if err != nil || got.MaintenanceVersion != mv1615 || len(got.AvailableMaintenanceVersions) != 0 || got.State != "RUNNABLE" {
			t.Errorf("%s after the event: %+v %v", n, got, err)
		}
		if startedMV(prov, n) != mv1615 {
			t.Errorf("%s's server started on %q, want %s", n, startedMV(prov, n), mv1615)
		}
		ops, err := svc.Operations.List("proj").Instance(n).Do()
		found := false
		for _, o := range ops.Items {
			found = found || (o.OperationType == "MAINTENANCE" && o.Status == "DONE" && o.Error == nil)
		}
		if err != nil || !found {
			t.Errorf("%s: no finished MAINTENANCE operation (%v)", n, err)
		}
	}
	srv.maintenanceTick(start)
	if sm := scheduled(t, svc, "pge"); sm != nil {
		t.Errorf("an event after the instance reached its newest release: %+v", sm)
	}
}

// TestMaintenanceEventTarget2432: the release an event moves to.
func TestMaintenanceEventTarget2432(t *testing.T) {
	for _, tc := range []struct {
		spec Spec
		want string
	}{
		{Spec{DatabaseVersion: "POSTGRES_16", MaintenanceVersion: mv1614}, mv1615},
		{Spec{DatabaseVersion: "POSTGRES_16", MaintenanceVersion: mv1615}, mv1615},
		{Spec{DatabaseVersion: "POSTGRES_17", MaintenanceVersion: "POSTGRES_17_10.R20260707.00_00"}, "POSTGRES_17_11.R20260921.00_00"},
		{Spec{DatabaseVersion: "POSTGRES_18", MaintenanceVersion: "POSTGRES_18_4.R20260707.00_00"}, "POSTGRES_18_6.R20260920.00_00"},
		{Spec{DatabaseVersion: "MYSQL_8_4", MaintenanceVersion: "MYSQL_8_4_11.R20260912.00_00"}, "MYSQL_8_4_11.R20260921.00_00"},
		// SQL Server has no maintenance versions: its event only restarts.
		{Spec{DatabaseVersion: "SQLSERVER_2022_STANDARD"}, ""},
	} {
		if got := eventTarget(tc.spec); got != tc.want {
			t.Errorf("eventTarget(%s %s) = %q, want %q", tc.spec.DatabaseVersion, tc.spec.MaintenanceVersion, got, tc.want)
		}
	}
	// The current majors each have a release to move from (#2432).
	for _, v := range []string{"POSTGRES_16", "POSTGRES_17", "POSTGRES_18", "MYSQL_8_4"} {
		if n := len(components.CloudSQLMaintenanceReleases[v]); n < 2 {
			t.Errorf("%s has %d maintenance versions, want at least 2", v, n)
		}
	}
	if releaseEvent(Spec{DatabaseVersion: "SQLSERVER_2022_STANDARD"}, "RUNNABLE", time.Now()) != nil {
		t.Error("a SQL Server instance got a release event")
	}
	stopped := Spec{DatabaseVersion: "POSTGRES_16", MaintenanceVersion: mv1614, ActivationPolicy: "NEVER"}
	if releaseEvent(stopped, "RUNNABLE", time.Now()) != nil {
		t.Error("a stopped instance got a release event")
	}
}

// TestRestoreBackupIgnoreMaintenanceVersion2432: a backup records its
// source's maintenance version; restoring it into an instance on an older
// one is 400 unless ignoreMaintenanceVersion is set; into one on the same
// or a newer one it is taken.
func TestRestoreBackupIgnoreMaintenanceVersion2432(t *testing.T) {
	dir := t.TempDir()
	prov := newPoolProv()
	srv := NewServer("", newFake())
	srv.EnableInstanceWrites(prov, filepath.Join(dir, "instances.json"))
	if err := srv.EnableBackups(&fakeDumper{data: map[string]string{}}, filepath.Join(dir, "backups"), true); err != nil {
		t.Fatal(err)
	}
	ts := serve(t, srv)
	svc, err := sqladmin.NewService(context.Background(), option.WithEndpoint(ts.URL+"/"), apiauthtest.REST())
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"src", "dst"} {
		op, err := svc.Instances.Insert("proj", &sqladmin.DatabaseInstance{Name: n, DatabaseVersion: "POSTGRES_16",
			Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}}).Do()
		if err != nil {
			t.Fatal(err)
		}
		wait(t, svc, "proj", op)
	}
	setMaintVersion(t, ts.URL, "proj", "dst", mv1614)
	backup := func(n string) int64 {
		t.Helper()
		op, err := svc.BackupRuns.Insert("proj", n, &sqladmin.BackupRun{}).Do()
		if err != nil {
			t.Fatal(err)
		}
		if got := wait(t, svc, "proj", op); got.Error != nil {
			t.Fatalf("backup of %s: %+v", n, got.Error.Errors[0])
		}
		runs, err := svc.BackupRuns.List("proj", n).Do()
		if err != nil || len(runs.Items) == 0 {
			t.Fatalf("backup runs of %s: %v", n, err)
		}
		return runs.Items[0].Id
	}
	srcRun := backup("src")
	restore := func(target, source string, id int64, ignore bool) error {
		op, err := svc.Instances.RestoreBackup("proj", target, &sqladmin.InstancesRestoreBackupRequest{IgnoreMaintenanceVersion: ignore,
			RestoreBackupContext: &sqladmin.RestoreBackupContext{BackupRunId: id, InstanceId: source}}).Do()
		if err != nil {
			return err
		}
		if got := wait(t, svc, "proj", op); got.Error != nil {
			t.Fatalf("restore into %s: %+v", target, got.Error.Errors[0])
		}
		return nil
	}
	if err := restore("dst", "src", srcRun, false); err == nil || !strings.Contains(err.Error(), "400") ||
		!strings.Contains(err.Error(), "older than the source instance's") || !strings.Contains(err.Error(), "ignoreMaintenanceVersion") {
		t.Errorf("restore into an older maintenance version: %v, want 400", err)
	}
	if err := restore("dst", "src", srcRun, true); err != nil {
		t.Errorf("restore with ignoreMaintenanceVersion: %v", err)
	}
	// Older into newer, and the same into the same, are taken.
	dstRun := backup("dst")
	if err := restore("src", "dst", dstRun, false); err != nil {
		t.Errorf("restore into a newer maintenance version: %v", err)
	}
	if err := restore("src", "src", srcRun, false); err != nil {
		t.Errorf("restore into the source itself: %v", err)
	}
}

func scheduled(t *testing.T, svc *sqladmin.Service, name string) *sqladmin.SqlScheduledMaintenance {
	t.Helper()
	in, err := svc.Instances.Get("proj", name).Do()
	if err != nil {
		t.Fatal(err)
	}
	return in.ScheduledMaintenance
}
