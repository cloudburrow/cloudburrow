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

// TestCloudSQLMaintenanceScheduleAndRestore2432 (#2432), in the sql
// shard. Two POSTGRES_17 instances; the target is put on the older
// release POSTGRES_17_10.R20260707.00_00 (CloudBurrow's control
// endpoint), after `gcloud sql instances patch
// --maintenance-window-day/-hour` has set its window. Through the official
// Go client (google.golang.org/api/sqladmin/v1) and gcloud:
//   - `gcloud sql backups restore` of the source's backup into the target
//     is refused (the target's maintenance version is older); the Go
//     client's restoreBackup with ignoreMaintenanceVersion is taken;
//   - Cloud SQL schedules an event in the target's window at least a week
//     away (scheduledMaintenance), the newer release being due;
//   - `gcloud sql reschedule-maintenance` with NEXT_AVAILABLE_WINDOW moves
//     it a week, SPECIFIC_TIME to a given time, and IMMEDIATE runs it: the
//     target is then on POSTGRES_17_11.R20260921.00_00, its server 17.11,
//     with a finished MAINTENANCE operation and no version left.
//
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete, sql.instances.restoreBackup, sql.projects.instances.rescheduleMaintenance, sql.backupRuns.insert, sql.backupRuns.list, sql.operations.get, sql.operations.list
func TestCloudSQLMaintenanceScheduleAndRestore2432(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	const old, cur = "POSTGRES_17_10.R20260707.00_00", "POSTGRES_17_11.R20260921.00_00"
	svc := sqlAdminService(t, h)
	project := h.Project()
	base := fmt.Sprintf("mev-%d", time.Now().UnixNano()%1e6)
	src, dst := base+"-s", base+"-d"
	for _, n := range []string{src, dst} {
		op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: n, DatabaseVersion: "POSTGRES_17", RootPassword: "Root-pass1",
			Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}}).Do()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if d, err := svc.Instances.Delete(project, n).Do(); err == nil {
				waitSQLOpDone(t, svc, project, d)
			}
		})
		if op = waitSQLOpDone(t, svc, project, op); op.Error != nil {
			t.Fatalf("create %s: %+v", n, op.Error.Errors[0])
		}
	}
	// The window is set before the target falls behind: Cloud SQL may
	// schedule the event as soon as a newer release is due, and "If you
	// make changes to your maintenance window setting while the instance
	// is already undergoing maintenance or is scheduled for maintenance,
	// then the changes don't take effect immediately. These changes are
	// reflected in future maintenance events"
	// (https://docs.cloud.google.com/sql/docs/postgres/set-maintenance-window).
	g := newGcloudSession(t, h)
	g.must("sql", "instances", "patch", dst, "--project", project, "--maintenance-window-day=SUN", "--maintenance-window-hour=3", "--quiet")
	behind := time.Now()
	url := "http://" + h.Endpoint(EnvSQLAdmin) + "/cloudburrow/v1/projects/" + project + "/instances/" + dst + ":setMaintenanceVersion"
	res, err := instanceHTTP.Post(url, "application/json", bytes.NewBufferString(`{"maintenanceVersion":"`+old+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("setMaintenanceVersion: %d", res.StatusCode)
	}
	in, err := svc.Instances.Get(project, dst).Do()
	if err != nil || in.MaintenanceVersion != old || in.DatabaseInstalledVersion != "POSTGRES_17_10" ||
		len(in.AvailableMaintenanceVersions) != 1 || in.AvailableMaintenanceVersions[0] != cur {
		t.Fatalf("target on the old release: %+v %v", in, err)
	}

	// restoreBackup across maintenance versions.
	op, err := svc.BackupRuns.Insert(project, src, &sqladmin.BackupRun{}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if op = waitSQLOpDone(t, svc, project, op); op.Error != nil {
		t.Fatalf("backup: %+v", op.Error.Errors[0])
	}
	runs, err := svc.BackupRuns.List(project, src).Do()
	if err != nil || len(runs.Items) == 0 {
		t.Fatalf("backup runs: %v", err)
	}
	id := runs.Items[0].Id
	out, err := g.run(nil, "sql", "backups", "restore", fmt.Sprint(id), "--restore-instance="+dst, "--backup-instance="+src,
		"--project", project, "--quiet")
	if err == nil || !strings.Contains(out, "older than the source instance's") {
		t.Errorf("gcloud backups restore into an older maintenance version: %v %q", err, out)
	}
	op, err = svc.Instances.RestoreBackup(project, dst, &sqladmin.InstancesRestoreBackupRequest{IgnoreMaintenanceVersion: true,
		RestoreBackupContext: &sqladmin.RestoreBackupContext{BackupRunId: id, InstanceId: src}}).Do()
	if err != nil {
		t.Fatalf("restoreBackup with ignoreMaintenanceVersion: %v", err)
	}
	if op = waitSQLOpDone(t, svc, project, op); op.Error != nil {
		t.Fatalf("restore: %+v", op.Error.Errors[0])
	}

	// The event Cloud SQL schedules in the maintenance window.
	var sm *sqladmin.SqlScheduledMaintenance
	for i := 0; i < 30 && sm == nil; i++ {
		if in, err = svc.Instances.Get(project, dst).Do(); err != nil {
			t.Fatal(err)
		}
		if sm = in.ScheduledMaintenance; sm == nil {
			time.Sleep(time.Second)
		}
	}
	if sm == nil {
		t.Fatal("no maintenance event was scheduled for the newer release")
	}
	start, _ := time.Parse(time.RFC3339Nano, sm.StartTime)
	// Scheduled after the target fell behind, at least a week ahead.
	if start.Before(behind.Add(7*24*time.Hour)) || start.Weekday() != time.Sunday || start.Hour() != 3 || !sm.CanReschedule {
		t.Errorf("event %+v: want a Sunday 03:00 UTC window at least a week away", sm)
	}
	describe := func() string {
		return strings.TrimSpace(g.must("sql", "instances", "describe", dst, "--project", project, "--format=value(scheduledMaintenance.startTime)"))
	}
	if got, _ := time.Parse(time.RFC3339Nano, describe()); !got.Equal(start) {
		t.Errorf("gcloud describe's scheduledMaintenance.startTime %v, want %v", got, start)
	}
	g.must("sql", "reschedule-maintenance", dst, "--project", project, "--reschedule-type=NEXT_AVAILABLE_WINDOW", "--quiet")
	if got, _ := time.Parse(time.RFC3339Nano, describe()); !got.Equal(start.AddDate(0, 0, 7)) {
		t.Errorf("NEXT_AVAILABLE_WINDOW: %v, want %v", got, start.AddDate(0, 0, 7))
	}
	at := start.AddDate(0, 0, 9).Add(90 * time.Minute)
	g.must("sql", "reschedule-maintenance", dst, "--project", project, "--reschedule-type=SPECIFIC_TIME",
		"--schedule-time="+at.Format(time.RFC3339), "--quiet")
	if got, _ := time.Parse(time.RFC3339Nano, describe()); !got.Equal(at) {
		t.Errorf("SPECIFIC_TIME: %v, want %v", got, at)
	}
	g.must("sql", "reschedule-maintenance", dst, "--project", project, "--reschedule-type=IMMEDIATE", "--quiet")
	deadline := time.Now().Add(4 * time.Minute)
	for {
		in, err = svc.Instances.Get(project, dst).Do()
		if err == nil && in.MaintenanceVersion == cur && in.State == "RUNNABLE" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the event did not move the instance to %s: %+v %v", cur, in, err)
		}
		time.Sleep(2 * time.Second)
	}
	if in.DatabaseInstalledVersion != "POSTGRES_17_11" || len(in.AvailableMaintenanceVersions) != 0 || in.ScheduledMaintenance != nil {
		t.Errorf("after the event: %q %v %+v", in.DatabaseInstalledVersion, in.AvailableMaintenanceVersions, in.ScheduledMaintenance)
	}
	ops, err := svc.Operations.List(project).Instance(dst).Do()
	found := false
	for _, o := range ops.Items {
		found = found || (o.OperationType == "MAINTENANCE" && o.Status == "DONE" && o.Error == nil)
	}
	if err != nil || !found {
		t.Errorf("no finished MAINTENANCE operation: %v", err)
	}
}
