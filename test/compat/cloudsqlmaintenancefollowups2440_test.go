//go:build compat

package compat

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// sqlControl posts body to CloudBurrow's Cloud SQL control path (not a
// Cloud SQL API) and decodes the answer into out.
func sqlControl(t *testing.T, h *Harness, path, body string, out any) {
	t.Helper()
	res, err := instanceHTTP.Post("http://"+h.Endpoint(EnvSQLAdmin)+path, "application/json", bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("POST %s = %d: %s", path, res.StatusCode, b)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
	}
}

// TestCloudSQLDenyPeriodOnOldMaintenanceVersion2440 (#2440), in the sql
// shard. A POSTGRES_17 instance put on its older release
// POSTGRES_17_10.R20260707.00_00 (CloudBurrow's control endpoint) takes a
// deny maintenance period through the official Go client while that
// release is under 12 months old. With Cloud SQL's retention clock moved
// past the release's first anniversary (clock:advance, a CloudBurrow
// extension), `gcloud sql instances patch --deny-maintenance-period-*`
// is refused ("you can't set a deny maintenance period for an instance
// if its maintenance version is older than 12 months"), and so is the Go
// client's patch; after self-service maintenance to
// POSTGRES_17_11.R20260921.00_00, its newest release, gcloud sets one.
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete, sql.operations.get
func TestCloudSQLDenyPeriodOnOldMaintenanceVersion2440(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	const old, cur = "POSTGRES_17_10.R20260707.00_00", "POSTGRES_17_11.R20260921.00_00"
	svc := sqlAdminService(t, h)
	project := h.Project()
	name := fmt.Sprintf("dmp-%d", time.Now().UnixNano()%1e6)
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "POSTGRES_17", RootPassword: "Root-pass1",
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
	sqlControl(t, h, "/cloudburrow/v1/projects/"+project+"/instances/"+name+":setMaintenanceVersion", `{"maintenanceVersion":"`+old+`"}`, nil)

	var clock struct {
		Now time.Time `json:"now"`
	}
	sqlControl(t, h, "/cloudburrow/v1/clock:advance", `{"duration":"0s"}`, &clock)
	period := func(from time.Time) *sqladmin.DenyMaintenancePeriod {
		return &sqladmin.DenyMaintenancePeriod{StartDate: from.AddDate(0, 2, 0).Format("2006-01-02"),
			EndDate: from.AddDate(0, 2, 10).Format("2006-01-02"), Time: "00:00:00"}
	}
	released := time.Date(2026, 7, 7, 0, 0, 0, 0, time.UTC)
	if clock.Now.Before(released.AddDate(1, 0, 0)) {
		op, err := svc.Instances.Patch(project, name, &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{
			DenyMaintenancePeriods: []*sqladmin.DenyMaintenancePeriod{period(clock.Now)}}}).Do()
		if err != nil {
			t.Fatalf("a deny period on %s, under 12 months old: %v", old, err)
		}
		if op = waitSQLOpDone(t, svc, project, op); op.Error != nil {
			t.Fatalf("deny period: %+v", op.Error.Errors[0])
		}
		// Past the release's first anniversary. Later tests in the shard
		// read the retention clock relative to it, as after any advance.
		d := released.AddDate(1, 0, 2).Sub(clock.Now)
		sqlControl(t, h, "/cloudburrow/v1/clock:advance", fmt.Sprintf(`{"duration":"%ds"}`, int64(d.Seconds())), &clock)
	}

	g := newGcloudSession(t, h)
	p := period(clock.Now)
	deny := []string{"sql", "instances", "patch", name, "--project", project, "--deny-maintenance-period-start-date=" + p.StartDate,
		"--deny-maintenance-period-end-date=" + p.EndDate, "--deny-maintenance-period-time=00:00:00", "--quiet"}
	out, err := g.run(nil, deny...)
	if err == nil || !strings.Contains(out, "older than 12 months") {
		t.Errorf("gcloud deny period on a maintenance version over 12 months old: %v %q", err, out)
	}
	_, err = svc.Instances.Patch(project, name, &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{
		DenyMaintenancePeriods: []*sqladmin.DenyMaintenancePeriod{p}}}).Do()
	wantHTTP(t, "Go client deny period on an old maintenance version", err, http.StatusBadRequest)

	g.must("sql", "instances", "patch", name, "--project", project, "--maintenance-version="+cur, "--quiet")
	g.must(deny...)
	in, err := svc.Instances.Get(project, name).Do()
	if err != nil || in.MaintenanceVersion != cur || in.Settings == nil || len(in.Settings.DenyMaintenancePeriods) != 1 ||
		in.Settings.DenyMaintenancePeriods[0].StartDate != p.StartDate || in.Settings.DenyMaintenancePeriods[0].EndDate != p.EndDate {
		t.Fatalf("after the update and the deny period: %+v %v", in, err)
	}
}

// waitMailWith returns the message to addr whose subject has subject and
// whose text has text, from the console's Mail page (the local mail sink).
func waitMailWith(t *testing.T, console, addr, subject, text string, d time.Duration) mailMessage {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		code, body := consoleDo(t, console, http.MethodGet, "/api/mail", "")
		if code != http.StatusOK {
			t.Fatalf("GET /api/mail = %d: %s", code, body)
		}
		var list struct {
			Messages []mailMessage `json:"messages"`
		}
		if err := json.Unmarshal([]byte(body), &list); err != nil {
			t.Fatalf("GET /api/mail: %v", err)
		}
		for _, m := range list.Messages {
			if !strings.Contains(m.Subject, subject) || !strings.Contains(strings.Join(m.To, ","), addr) {
				continue
			}
			code, body := consoleDo(t, console, http.MethodGet, "/api/mail/"+m.ID, "")
			if code != http.StatusOK || json.Unmarshal([]byte(body), &m) != nil {
				t.Fatalf("GET /api/mail/%s = %d: %s", m.ID, code, body)
			}
			if strings.Contains(m.Text, text) {
				return m
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no mail to %s with %q in its subject and %q in its text in %s; the sink holds %d messages", addr, subject, text, d, len(list.Messages))
		}
		time.Sleep(time.Second)
	}
}

// TestCloudSQLMySQLMaintenanceAndNotifications2441 (#2441), in the sql
// shard. A MYSQL_8_4 instance put on its earlier 8.4.11 build,
// MYSQL_8_4_11.R20260912.00_00 (CloudBurrow's control endpoint):
//   - `gcloud sql instances describe` shows it and the newer
//     MYSQL_8_4_11.R20260921.00_00, and `gcloud sql instances patch
//     --maintenance-version` performs self-service maintenance (a finished
//     SELF_SERVICE_MAINTENANCE operation), the minor version kept;
//   - back on the earlier build, with a user opted in to maintenance
//     notifications (the control endpoint the console's Communication page
//     calls) and a maintenance window set by `gcloud sql instances patch
//     --maintenance-window-day/-hour`, Cloud SQL schedules an event and the
//     email "Upcoming maintenance for your Cloud SQL instance <name>"
//     arrives in the local mail sink (the console's Mail page), naming the
//     event's start and the version it applies;
//   - `gcloud sql reschedule-maintenance` NEXT_AVAILABLE_WINDOW sends a new
//     one ("rescheduled"), and IMMEDIATE moves the instance to
//     R20260921 in a MAINTENANCE operation, with the emails "Maintenance
//     started for your Cloud SQL instance <name>" (naming R20260912) and
//     "Maintenance completed ..." (naming R20260921) in the sink (#2480);
//   - a new event that `gcloud sql instances patch
//     --deny-maintenance-period-*` then covers is mailed as "Maintenance
//     canceled for your Cloud SQL instance <name>" (#2480).
//
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete, sql.projects.instances.rescheduleMaintenance, sql.operations.get, sql.operations.list
func TestCloudSQLMySQLMaintenanceAndNotifications2441(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql-mysql")
	}
	console := consoleAddr(t, h)
	const old, cur = "MYSQL_8_4_11.R20260912.00_00", "MYSQL_8_4_11.R20260921.00_00"
	svc := sqlAdminService(t, h)
	project := h.Project()
	name := fmt.Sprintf("mym-%d", time.Now().UnixNano()%1e6)
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "MYSQL_8_4", RootPassword: "Root-pass1",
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
	setOld := func() {
		sqlControl(t, h, "/cloudburrow/v1/projects/"+project+"/instances/"+name+":setMaintenanceVersion", `{"maintenanceVersion":"`+old+`"}`, nil)
	}
	setOld()
	in, err := svc.Instances.Get(project, name).Do()
	if err != nil || in.MaintenanceVersion != old || in.DatabaseInstalledVersion != "MYSQL_8_4_11" ||
		len(in.AvailableMaintenanceVersions) != 1 || in.AvailableMaintenanceVersions[0] != cur {
		t.Fatalf("on the earlier build: %+v %v", in, err)
	}

	// Self-service maintenance through gcloud.
	g := newGcloudSession(t, h)
	out := g.must("sql", "instances", "describe", name, "--project", project, "--format=value(maintenanceVersion,availableMaintenanceVersions)")
	if !strings.Contains(out, old) || !strings.Contains(out, cur) {
		t.Errorf("gcloud describe: %q", out)
	}
	g.must("sql", "instances", "patch", name, "--project", project, "--maintenance-version="+cur, "--quiet")
	in, err = svc.Instances.Get(project, name).Do()
	if err != nil || in.MaintenanceVersion != cur || in.DatabaseInstalledVersion != "MYSQL_8_4_11" || len(in.AvailableMaintenanceVersions) != 0 || in.State != "RUNNABLE" {
		t.Fatalf("after self-service maintenance: %+v %v", in, err)
	}
	hasOp := func(typ string) bool {
		ops, err := svc.Operations.List(project).Instance(name).Do()
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range ops.Items {
			if o.OperationType == typ && o.Status == "DONE" && o.Error == nil {
				return true
			}
		}
		return false
	}
	if !hasOp("SELF_SERVICE_MAINTENANCE") {
		t.Error("no finished SELF_SERVICE_MAINTENANCE operation")
	}

	// The notification: a window, opted in, and the event. An event the
	// first setOld got (no window then) is cancelled, so Cloud SQL
	// schedules a new one in the window.
	g.must("sql", "instances", "patch", name, "--project", project, "--maintenance-window-day=SUN", "--maintenance-window-hour=3", "--quiet")
	sqlControl(t, h, "/cloudburrow/v1/projects/"+project+"/instances/"+name+":cancelMaintenance", `{}`, nil)
	addr := name + "@example.com"
	var pref struct {
		Emails []string `json:"emails"`
	}
	sqlControl(t, h, "/cloudburrow/v1/projects/"+project+"/maintenanceNotifications", `{"email":"`+addr+`","enabled":true}`, &pref)
	t.Cleanup(func() {
		sqlControl(t, h, "/cloudburrow/v1/projects/"+project+"/maintenanceNotifications", `{"email":"`+addr+`","enabled":false}`, nil)
	})
	if !strings.Contains(strings.Join(pref.Emails, ","), addr) {
		t.Fatalf("opted in: %v", pref.Emails)
	}
	setOld()
	var sm *sqladmin.SqlScheduledMaintenance
	for i := 0; i < 30 && sm == nil; i++ {
		if in, err = svc.Instances.Get(project, name).Do(); err != nil {
			t.Fatal(err)
		}
		if sm = in.ScheduledMaintenance; sm == nil {
			time.Sleep(time.Second)
		}
	}
	if sm == nil {
		t.Fatal("no maintenance event was scheduled for the newer build")
	}
	subject := "Upcoming maintenance for your Cloud SQL instance " + name
	start, _ := time.Parse(time.RFC3339Nano, sm.StartTime)
	m := waitMailWith(t, console, addr, subject, start.UTC().Format(time.RFC3339), time.Minute)
	if m.Subject != subject || !strings.Contains(m.Text, cur) || !strings.Contains(m.Text, project) || m.Source != "cloudsql" {
		t.Errorf("the notification: %+v", m)
	}

	g.must("sql", "reschedule-maintenance", name, "--project", project, "--reschedule-type=NEXT_AVAILABLE_WINDOW", "--quiet")
	moved := start.AddDate(0, 0, 7).UTC().Format(time.RFC3339)
	if m := waitMailWith(t, console, addr, subject, moved, time.Minute); !strings.Contains(m.Text, "rescheduled") {
		t.Errorf("the rescheduled notification: %q", m.Text)
	}

	g.must("sql", "reschedule-maintenance", name, "--project", project, "--reschedule-type=IMMEDIATE", "--quiet")
	deadline := time.Now().Add(4 * time.Minute)
	for {
		in, err = svc.Instances.Get(project, name).Do()
		if err == nil && in.MaintenanceVersion == cur && in.State == "RUNNABLE" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the event did not move the instance to %s: %+v %v", cur, in, err)
		}
		time.Sleep(2 * time.Second)
	}
	if in.DatabaseInstalledVersion != "MYSQL_8_4_11" || len(in.AvailableMaintenanceVersions) != 0 || in.ScheduledMaintenance != nil {
		t.Errorf("after the event: %q %v %+v", in.DatabaseInstalledVersion, in.AvailableMaintenanceVersions, in.ScheduledMaintenance)
	}
	if !hasOp("MAINTENANCE") {
		t.Error("no finished MAINTENANCE operation")
	}
	// "Started maintenance" and "Completed maintenance" (#2480).
	if m := waitMailWith(t, console, addr, "Maintenance started for your Cloud SQL instance "+name, old, time.Minute); m.Source != "cloudsql" {
		t.Errorf("the started notification: %+v", m)
	}
	waitMailWith(t, console, addr, "Maintenance completed for your Cloud SQL instance "+name, cur, time.Minute)

	// "Canceled maintenance" (#2480): a new event (CloudBurrow's
	// :scheduleMaintenance, standing in for Google scheduling one) that a
	// deny maintenance period set by `gcloud sql instances patch
	// --deny-maintenance-period-*` then covers is skipped, and its
	// cancellation mailed. On the newest release the deny period is taken.
	var ev struct {
		ScheduledMaintenance struct {
			StartTime string `json:"startTime"`
		} `json:"scheduledMaintenance"`
	}
	sqlControl(t, h, "/cloudburrow/v1/projects/"+project+"/instances/"+name+":scheduleMaintenance", `{}`, &ev)
	at, err := time.Parse(time.RFC3339Nano, ev.ScheduledMaintenance.StartTime)
	if err != nil {
		t.Fatalf("the new event's start %q: %v", ev.ScheduledMaintenance.StartTime, err)
	}
	at = at.UTC()
	waitMailWith(t, console, addr, subject, at.Format(time.RFC3339), time.Minute)
	g.must("sql", "instances", "patch", name, "--project", project, "--deny-maintenance-period-start-date="+at.AddDate(0, 0, -1).Format("2006-01-02"),
		"--deny-maintenance-period-end-date="+at.AddDate(0, 0, 1).Format("2006-01-02"), "--deny-maintenance-period-time=00:00:00", "--quiet")
	if m := waitMailWith(t, console, addr, "Maintenance canceled for your Cloud SQL instance "+name, at.Format(time.RFC3339), time.Minute); !strings.Contains(m.Text, "deny maintenance period") {
		t.Errorf("the canceled notification: %q", m.Text)
	}
}

// TestCloudSQLMaintenanceNotification2441 (#2441), in the sql shard: a
// POSTGRES_17 instance on its older release POSTGRES_17_10.R20260707.00_00,
// a user opted in to maintenance notifications (the control endpoint),
// and a maintenance window set by `gcloud sql instances patch
// --maintenance-window-day/-hour`: Cloud SQL schedules the event, and the
// email "Upcoming maintenance for your Cloud SQL instance <name>" arrives
// in the local mail sink (the console's Mail page) naming its start and
// the version it applies; `gcloud sql reschedule-maintenance`
// NEXT_AVAILABLE_WINDOW sends a new one. Opted out, a reschedule sends
// none. Opted in again, the event's cancellation (CloudBurrow's
// :cancelMaintenance, standing in for Google cancelling it) sends
// "Maintenance canceled for your Cloud SQL instance <name>" naming the
// event's start (#2480).
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete, sql.projects.instances.rescheduleMaintenance, sql.operations.get
func TestCloudSQLMaintenanceNotification2441(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" {
		t.Skip("needs --services cloudsql")
	}
	console := consoleAddr(t, h)
	const old, cur = "POSTGRES_17_10.R20260707.00_00", "POSTGRES_17_11.R20260921.00_00"
	svc := sqlAdminService(t, h)
	project := h.Project()
	name := fmt.Sprintf("mnt-%d", time.Now().UnixNano()%1e6)
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "POSTGRES_17", RootPassword: "Root-pass1",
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
	// The window and the opt-in first ("Before you can receive
	// notifications, you must also select a maintenance window"), then the
	// older release, so the event Cloud SQL schedules is mailed.
	g := newGcloudSession(t, h)
	g.must("sql", "instances", "patch", name, "--project", project, "--maintenance-window-day=SUN", "--maintenance-window-hour=3", "--quiet")
	addr := name + "@example.com"
	pref := "/cloudburrow/v1/projects/" + project + "/maintenanceNotifications"
	var got struct {
		Emails []string `json:"emails"`
	}
	sqlControl(t, h, pref, `{"email":"`+addr+`","enabled":true}`, &got)
	t.Cleanup(func() { sqlControl(t, h, pref, `{"email":"`+addr+`","enabled":false}`, nil) })
	if !strings.Contains(strings.Join(got.Emails, ","), addr) {
		t.Fatalf("opted in: %v", got.Emails)
	}
	sqlControl(t, h, "/cloudburrow/v1/projects/"+project+"/instances/"+name+":setMaintenanceVersion", `{"maintenanceVersion":"`+old+`"}`, nil)
	var sm *sqladmin.SqlScheduledMaintenance
	for i := 0; i < 30 && sm == nil; i++ {
		in, err := svc.Instances.Get(project, name).Do()
		if err != nil {
			t.Fatal(err)
		}
		if sm = in.ScheduledMaintenance; sm == nil {
			time.Sleep(time.Second)
		}
	}
	if sm == nil {
		t.Fatal("no maintenance event was scheduled for the newer release")
	}
	subject := "Upcoming maintenance for your Cloud SQL instance " + name
	start, _ := time.Parse(time.RFC3339Nano, sm.StartTime)
	m := waitMailWith(t, console, addr, subject, start.UTC().Format(time.RFC3339), time.Minute)
	if m.Subject != subject || !strings.Contains(m.Text, cur) || !strings.Contains(m.Text, project) || m.Source != "cloudsql" ||
		!strings.Contains(m.From, "cloudsql-noreply@") {
		t.Errorf("the notification: %+v", m)
	}
	g.must("sql", "reschedule-maintenance", name, "--project", project, "--reschedule-type=NEXT_AVAILABLE_WINDOW", "--quiet")
	moved := start.AddDate(0, 0, 7).UTC().Format(time.RFC3339)
	if m := waitMailWith(t, console, addr, subject, moved, time.Minute); !strings.Contains(m.Text, "rescheduled") {
		t.Errorf("the rescheduled notification: %q", m.Text)
	}
	// Opted out: the next reschedule is not mailed.
	sqlControl(t, h, pref, `{"email":"`+addr+`","enabled":false}`, &got)
	g.must("sql", "reschedule-maintenance", name, "--project", project, "--reschedule-type=NEXT_AVAILABLE_WINDOW", "--quiet")
	time.Sleep(3 * time.Second)
	code, body := consoleDo(t, console, http.MethodGet, "/api/mail", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/mail = %d", code)
	}
	if n := strings.Count(body, subject); n != 2 {
		t.Errorf("%d notifications for %s in the sink after opting out, want the 2 sent before", n, name)
	}
	// Opted in again: the event is canceled (#2480).
	sqlControl(t, h, pref, `{"email":"`+addr+`","enabled":true}`, &got)
	in, err := svc.Instances.Get(project, name).Do()
	if err != nil || in.ScheduledMaintenance == nil {
		t.Fatalf("the event before cancelling it: %+v %v", in, err)
	}
	at, _ := time.Parse(time.RFC3339Nano, in.ScheduledMaintenance.StartTime)
	sqlControl(t, h, "/cloudburrow/v1/projects/"+project+"/instances/"+name+":cancelMaintenance", `{}`, nil)
	waitMailWith(t, console, addr, "Maintenance canceled for your Cloud SQL instance "+name, at.UTC().Format(time.RFC3339), time.Minute)
}
