package sqladmin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/api/option"
	sqladmin "google.golang.org/api/sqladmin/v1"

	"github.com/cloudburrow/cloudburrow/internal/apiauth/apiauthtest"
)

// newMaintServer is a server with instance writes on a fake provisioner,
// and the official client on it.
func newMaintServer(t *testing.T) (*Server, string, *sqladmin.Service) {
	t.Helper()
	srv := NewServer("", newFake())
	srv.EnableInstanceWrites(newPoolProv(), "")
	ts := serve(t, srv)
	svc, err := sqladmin.NewService(context.Background(), option.WithEndpoint(ts.URL+"/"), apiauthtest.REST())
	if err != nil {
		t.Fatal(err)
	}
	return srv, ts.URL, svc
}

func insertWait(t *testing.T, svc *sqladmin.Service, in *sqladmin.DatabaseInstance) {
	t.Helper()
	op, err := svc.Instances.Insert("proj", in).Do()
	if err != nil {
		t.Fatal(err)
	}
	wait(t, svc, "proj", op)
}

// denyPatch patches name's deny maintenance period.
func denyPatch(svc *sqladmin.Service, name string, start time.Time) error {
	op, err := svc.Instances.Patch("proj", name, &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{
		DenyMaintenancePeriods: []*sqladmin.DenyMaintenancePeriod{{StartDate: start.Format("2006-01-02"),
			EndDate: start.AddDate(0, 0, 10).Format("2006-01-02"), Time: "00:00:00"}}}}).Do()
	if err == nil && op.Error != nil {
		return &opError{op.Error.Errors[0].Message}
	}
	return err
}

type opError struct{ msg string }

func (e *opError) Error() string { return e.msg }

// TestDenyPeriodOnOldMaintenanceVersion2440 (#2440): a deny maintenance
// period is refused on an instance whose maintenance version is older
// than 12 months on the retention clock while a newer one is there for
// it, and taken once it is updated; an instance on its version's only
// release, however old (POSTGRES_9_6's, 2022), is not refused.
func TestDenyPeriodOnOldMaintenanceVersion2440(t *testing.T) {
	srv, url, svc := newMaintServer(t)
	insertWait(t, svc, &sqladmin.DatabaseInstance{Name: "dp", DatabaseVersion: "POSTGRES_16", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}})
	insertWait(t, svc, &sqladmin.DatabaseInstance{Name: "dp96", DatabaseVersion: "POSTGRES_9_6", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}})
	setMaintVersion(t, url, "proj", "dp", mv1614)

	// R20260708 is under 12 months old on 2026-12-03: taken.
	if d, _ := releaseDay(mv1614); srv.Clock().Before(d.AddDate(1, 0, 0)) {
		if err := denyPatch(svc, "dp", srv.Clock().AddDate(0, 1, 0)); err != nil {
			t.Fatalf("deny period on a %s instance, under 12 months old: %v", mv1614, err)
		}
	}
	// Thirteen months on: refused, and the instance keeps its settings.
	d, _ := releaseDay(mv1614)
	if _, err := srv.Advance(d.AddDate(1, 1, 0).Sub(srv.Clock())); err != nil {
		t.Fatal(err)
	}
	err := denyPatch(svc, "dp", srv.Clock().AddDate(0, 2, 0))
	if err == nil || !strings.Contains(err.Error(), "older than 12 months") || !strings.Contains(err.Error(), mv1615) {
		t.Fatalf("deny period on a 13-month-old maintenance version = %v, want a 400 naming %s", err, mv1615)
	}
	// The same period again, unchanged, is not "set": an update that keeps
	// it is taken.
	srv.emu.RLock()
	have := srv.writes.byName["dp"].spec.Settings["denyMaintenancePeriods"]
	srv.emu.RUnlock()
	if err := checkDenyPeriodVersion(map[string]any{"denyMaintenancePeriods": have}, srv.writes.byName["dp"].spec, srv.Clock()); have != nil && err != nil {
		t.Errorf("keeping the instance's own deny period: %v", err)
	}
	// An EOL version's only release, from 2022: taken.
	if err := denyPatch(svc, "dp96", srv.Clock().AddDate(0, 2, 0)); err != nil {
		t.Errorf("deny period on POSTGRES_9_6's only release: %v", err)
	}
	// Self-service maintenance to the newest release, then it is taken
	// ("After you update the instance, you can set a deny maintenance
	// period"), R20260921 being the newest though old by now.
	op, err := svc.Instances.Patch("proj", "dp", &sqladmin.DatabaseInstance{MaintenanceVersion: mv1615}).Do()
	if err != nil {
		t.Fatal(err)
	}
	wait(t, svc, "proj", op)
	if err := denyPatch(svc, "dp", srv.Clock().AddDate(0, 2, 0)); err != nil {
		t.Errorf("deny period after the update: %v", err)
	}
}

// TestMaintenanceStale2440: the rule itself.
func TestMaintenanceStale2440(t *testing.T) {
	at := func(s string) time.Time { v, _ := time.Parse("2006-01-02", s); return v }
	for _, tc := range []struct {
		version, mv string
		now         time.Time
		want        bool
	}{
		{"POSTGRES_16", mv1614, at("2027-07-08"), false},
		{"POSTGRES_16", mv1614, at("2027-07-09"), true},
		{"POSTGRES_16", mv1615, at("2030-01-01"), false},
		{"POSTGRES_9_6", "POSTGRES_9_6_24.R20220104.00_00", at("2026-12-03"), false},
		{"MYSQL_8_4", "MYSQL_8_4_11.R20260912.00_00", at("2027-10-01"), true},
		{"MYSQL_8_4", "MYSQL_8_4_11.R20260912.00_00", at("2027-09-01"), false},
		{"SQLSERVER_2022_STANDARD", "", at("2030-01-01"), false},
	} {
		got := maintenanceStale(Spec{DatabaseVersion: tc.version, MaintenanceVersion: tc.mv}, tc.now)
		if got != tc.want {
			t.Errorf("%s %s at %s: stale %v, want %v", tc.version, tc.mv, tc.now.Format(time.DateOnly), got, tc.want)
		}
	}
	if d, ok := releaseDay("POSTGRES_16_15.R20260921.00_00"); !ok || !d.Equal(time.Date(2026, 9, 21, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("releaseDay = %v %v", d, ok)
	}
}

// fakeMailer records what it is given.
type fakeMailer struct {
	mu   sync.Mutex
	sent []sentNotice
}

func (m *fakeMailer) Send(_ context.Context, source, from string, to []string, subject, text string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if source != MaintenanceMailSource || from != MaintenanceSender {
		return &opError{"bad source or sender " + source + " " + from}
	}
	for _, a := range to {
		m.sent = append(m.sent, sentNotice{To: a, Subject: subject, Text: text})
	}
	return nil
}

func (m *fakeMailer) take() []sentNotice {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.sent
	m.sent = nil
	return out
}

// optIn posts the notification preference.
func optIn(t *testing.T, url, email string, on bool) []string {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"email": email, "enabled": on})
	res, err := apiauthtest.Client().Post(url+MaintenanceControlPrefix+"proj/"+NotificationsControlPath, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var out struct {
		Emails []string `json:"emails"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&out) != nil {
		t.Fatalf("POST %s = %d", NotificationsControlPath, res.StatusCode)
	}
	return out.Emails
}

// TestMaintenanceNotifications2441 (#2441): with no one opted in, no
// email; an opted-in user is mailed "Upcoming maintenance for your Cloud
// SQL instance <name>" when Cloud SQL schedules an event on a primary with
// a maintenance window, and again when it is rescheduled, never for its
// read replica, an instance with no window, or an event in a deny period;
// opted out, nothing more.
func TestMaintenanceNotifications2441(t *testing.T) {
	srv, url, svc := newMaintServer(t)
	mail := &fakeMailer{}
	srv.SetMailer(mail)
	win := &sqladmin.MaintenanceWindow{Day: 7, Hour: 3, UpdateTrack: "stable"}
	insertWait(t, svc, &sqladmin.DatabaseInstance{Name: "nw", DatabaseVersion: "POSTGRES_16", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", MaintenanceWindow: win}})
	insertWait(t, svc, &sqladmin.DatabaseInstance{Name: "nw-r", MasterInstanceName: "nw", DatabaseVersion: "POSTGRES_16", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}})
	insertWait(t, svc, &sqladmin.DatabaseInstance{Name: "nowin", DatabaseVersion: "POSTGRES_16", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}})
	for _, n := range []string{"nw-r", "nw", "nowin"} {
		setMaintVersion(t, url, "proj", n, mv1614)
	}
	now := time.Now().UTC()

	// Not opted in: no email, though events are scheduled.
	srv.maintenanceTick(now)
	if sm := scheduled(t, svc, "nw"); sm == nil {
		t.Fatal("no event")
	}
	if got := mail.take(); len(got) != 0 {
		t.Fatalf("mailed with no one opted in: %+v", got)
	}

	// Opted in: the next event is mailed once, for the primary only.
	if got := optIn(t, url, "ops@example.com", true); len(got) != 1 || got[0] != "ops@example.com" {
		t.Fatalf("opted in = %v", got)
	}
	for _, n := range []string{"nw", "nowin"} {
		cancelEvent(t, url, n)
	}
	// Cancelling nw's event tells its opted-in user (#2480); nowin has no
	// window, so nothing for it.
	if got := mail.take(); len(got) != 1 || got[0].Subject != "Maintenance canceled for your Cloud SQL instance nw" {
		t.Fatalf("on cancelling: %+v, want nw's canceled notification", got)
	}
	srv.maintenanceTick(now)
	sent := mail.take()
	if len(sent) != 1 || sent[0].To != "ops@example.com" || sent[0].Subject != "Upcoming maintenance for your Cloud SQL instance nw" ||
		!strings.Contains(sent[0].Text, mv1615) || !strings.Contains(sent[0].Text, scheduled(t, svc, "nw").StartTime[:16]) {
		t.Fatalf("notifications = %+v, want one to ops@example.com for nw naming %s and its start", sent, mv1615)
	}

	// Rescheduled: a new notification.
	if _, err := svc.Projects.Instances.RescheduleMaintenance("proj", "nw", &sqladmin.SqlInstancesRescheduleMaintenanceRequestBody{
		Reschedule: &sqladmin.Reschedule{RescheduleType: "NEXT_AVAILABLE_WINDOW"}}).Do(); err != nil {
		t.Fatal(err)
	}
	sent = mail.take()
	if len(sent) != 1 || !strings.Contains(sent[0].Text, "rescheduled") || !strings.Contains(sent[0].Text, scheduled(t, svc, "nw").StartTime[:16]) {
		t.Fatalf("after rescheduling: %+v", sent)
	}

	// An event in a deny period is skipped: no notification.
	cancelEvent(t, url, "nw")
	if got := mail.take(); len(got) != 1 || !strings.HasPrefix(got[0].Subject, "Maintenance canceled") {
		t.Fatalf("on cancelling: %+v", got)
	}
	start := nextWindow(srv.writes.byName["nw"].spec, now.Add(7*24*time.Hour))
	srv.emu.Lock()
	sp := srv.writes.byName["nw"].spec
	sp.Settings = cloneSettings(sp.Settings)
	sp.Settings["denyMaintenancePeriods"] = []any{map[string]any{"startDate": start.AddDate(0, 0, -1).Format("2006-01-02"),
		"endDate": start.AddDate(0, 0, 1).Format("2006-01-02"), "time": "00:00:00"}}
	srv.writes.byName["nw"].spec = sp
	srv.emu.Unlock()
	srv.maintenanceTick(now)
	if got := mail.take(); len(got) != 0 {
		t.Fatalf("mailed an event in a deny period: %+v", got)
	}

	// Opted out: nothing.
	if got := optIn(t, url, "ops@example.com", false); len(got) != 0 {
		t.Fatalf("after opting out: %v", got)
	}
	cancelEvent(t, url, "nw")
	srv.emu.Lock()
	sp = srv.writes.byName["nw"].spec
	sp.Settings = cloneSettings(sp.Settings)
	delete(sp.Settings, "denyMaintenancePeriods")
	srv.writes.byName["nw"].spec = sp
	srv.emu.Unlock()
	srv.maintenanceTick(now)
	if scheduled(t, svc, "nw") == nil {
		t.Fatal("no event after the deny period went")
	}
	if got := mail.take(); len(got) != 0 {
		t.Fatalf("mailed after opting out: %+v", got)
	}
}

// cancelEvent removes name's event through the control endpoint.
func cancelEvent(t *testing.T, url, name string) {
	t.Helper()
	res, err := apiauthtest.Client().Post(url+MaintenanceControlPrefix+"proj/instances/"+name+":cancelMaintenance", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("cancelMaintenance %s = %d", name, res.StatusCode)
	}
}

// TestMaintenanceStartedCompletedCanceled2480 (#2480): an opted-in user
// is mailed "Started maintenance" and "Completed maintenance" for a
// primary's event (once, though its read replica is maintained with it),
// and "Canceled maintenance" when a patch puts the scheduled event in a
// deny maintenance period, which skips it; never for an instance with no
// maintenance window.
func TestMaintenanceStartedCompletedCanceled2480(t *testing.T) {
	srv, url, svc := newMaintServer(t)
	mail := &fakeMailer{}
	srv.SetMailer(mail)
	win := &sqladmin.MaintenanceWindow{Day: 7, Hour: 3, UpdateTrack: "stable"}
	insertWait(t, svc, &sqladmin.DatabaseInstance{Name: "ev", DatabaseVersion: "POSTGRES_16", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840", MaintenanceWindow: win}})
	insertWait(t, svc, &sqladmin.DatabaseInstance{Name: "ev-r", MasterInstanceName: "ev", DatabaseVersion: "POSTGRES_16", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}})
	insertWait(t, svc, &sqladmin.DatabaseInstance{Name: "nowin", DatabaseVersion: "POSTGRES_16", Settings: &sqladmin.Settings{Tier: "db-custom-1-3840"}})
	for _, n := range []string{"ev-r", "ev", "nowin"} {
		setMaintVersion(t, url, "proj", n, mv1614)
	}
	optIn(t, url, "dba@example.com", true)
	now := time.Now().UTC()
	srv.maintenanceTick(now)
	if got := mail.take(); len(got) != 1 || !strings.HasPrefix(got[0].Subject, "Upcoming maintenance") {
		t.Fatalf("scheduled: %+v", got)
	}

	// The event starts and completes.
	start := srv.writes.byName["ev"].spec.Maintenance.Start
	srv.runMaintenance("nowin", srv.writes.byName["nowin"].spec.Maintenance.Start)
	srv.runMaintenance("ev", start)
	got := mail.take()
	if len(got) != 2 || got[0].Subject != "Maintenance started for your Cloud SQL instance ev" ||
		got[1].Subject != "Maintenance completed for your Cloud SQL instance ev" {
		t.Fatalf("the event: %+v, want ev's started then completed", got)
	}
	if !strings.Contains(got[0].Text, mv1614) || !strings.Contains(got[1].Text, mv1615) || !strings.Contains(got[0].Text, start.Format(time.RFC3339)) {
		t.Errorf("their texts: %q, %q", got[0].Text, got[1].Text)
	}
	if mv := srv.writes.byName["ev"].spec.maintenanceVersion(); mv != mv1615 {
		t.Errorf("maintained onto %s, want %s", mv, mv1615)
	}

	// A deny period over a scheduled event: canceled, and skipped.
	setMaintVersion(t, url, "proj", "ev", mv1614)
	srv.maintenanceTick(now)
	mail.take()
	m := *srv.writes.byName["ev"].spec.Maintenance
	if err := denyPatch(svc, "ev", m.Start.AddDate(0, 0, -1)); err != nil {
		t.Fatal(err)
	}
	got = mail.take()
	if len(got) != 1 || got[0].Subject != "Maintenance canceled for your Cloud SQL instance ev" ||
		!strings.Contains(got[0].Text, "deny maintenance period") || !strings.Contains(got[0].Text, m.Start.Format(time.RFC3339)) {
		t.Fatalf("deny period over the event: %+v", got)
	}
	// The same period again: no second notice.
	if err := denyPatch(svc, "ev", m.Start.AddDate(0, 0, -1)); err != nil {
		t.Fatal(err)
	}
	srv.runMaintenance("ev", m.Start)
	if got := mail.take(); len(got) != 0 {
		t.Fatalf("after the skipped event: %+v", got)
	}
}
