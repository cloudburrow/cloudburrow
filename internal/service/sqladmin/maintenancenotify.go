package sqladmin

// Two maintenance follow-ups of #2432.
//
// Deny periods on an old maintenance version (#2440). "Starting on August
// 15, 2025, you can't set a deny maintenance period for an instance if its
// maintenance version is older than 12 months", "Any instance that uses a
// maintenance version older than 12 months must receive an update", and
// "After you update the instance, you can set a deny maintenance period"
// (postgres/maintenance and postgres/set-maintenance-window, read
// 2026-12-03); "To determine its release date, check the name of the
// maintenance version". A version's age is its R date's, on the retention
// clock (Clock, which ClockPath advances). CloudBurrow's release dates are
// its pinned images' build dates, and a version past its end of life
// (POSTGRES_9_6, MYSQL_5_6, ...) has one release only, years old: an
// instance on it has no update to receive, where Google's have. So the
// refusal is for an instance that has one: a maintenance version older
// than 12 months with a newer release its maintenance would move it to
// (eventTarget). UNVERIFIED (re-read 2026-12-03, the pages above give
// none): the refusal's status and wording.
//
// Maintenance notifications (#2441). "Notifications for maintenance aren't
// sent out by default"; a user opts in on the console's Communication page
// ("Cloud SQL, Maintenance window", Email ON), "for all Cloud SQL instances
// that have maintenance windows in a given project", "Each user that needs
// to receive notifications must opt in separately", and "Before you can
// receive notifications, you must also select a maintenance window". The
// email goes "at least one week before maintenance is scheduled", to "the
// email address associated with your Google Account", "one notification
// per instance", titled "Upcoming maintenance for your Cloud SQL instance
// instancename"; "You receive a new notification of upcoming maintenance
// when the maintenance event is rescheduled"; "Upcoming maintenance
// notifications are not sent out for read replicas"; and "Maintenance
// window notifications aren't sent when the planned maintenance time falls
// within the deny maintenance period" (the same pages). Here the opted-in
// users of a project are kept by CloudBurrow's control endpoint
// (NotificationsControlPath, the console's Communication page calls it),
// and the email goes to the instance's local mail sink (internal/mailsink,
// the console's Mail page), never anywhere else. UNVERIFIED (re-read
// 2026-12-03, Google documents the title only): the sender and the body.
//
// The other notifications (#2480): opted-in users are notified of
// "Upcoming scheduled maintenance", "Started maintenance", "Completed
// maintenance" and "Canceled maintenance" (postgres/maintenance, read
// 2026-12-03). "If Cloud SQL cancels a maintenance event, you receive a
// notification that maintenance is canceled in advance, when possible",
// and "If you change the deny maintenance period settings to prevent
// maintenance at a previously scheduled time, then the Cloud SQL instance
// skips maintenance and sends a notification about canceling the
// maintenance" (set-maintenance-window, read 2026-12-03). So the started
// email goes when a primary's event starts, the completed one when its
// restart is done (none when it fails), and the canceled one when a patch
// puts the scheduled event in a deny period or the event is cancelled
// (CloudBurrow's :cancelMaintenance, standing in for Google). Each goes
// under the same conditions as the upcoming one (a primary with a
// maintenance window), one per instance. UNVERIFIED (re-read 2026-12-03,
// Google gives only the upcoming title): their subjects and bodies.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"
)

// checkDenyPeriodVersion refuses a patch or update that sets a deny
// maintenance period (settings raw, as sent) on cur when its maintenance
// version is older than 12 months at now and it has a newer one to move
// to (#2440). A request that keeps the instance's period as it is, or
// clears it, is taken.
func checkDenyPeriodVersion(raw map[string]any, cur Spec, now time.Time) error {
	ps, _ := raw["denyMaintenancePeriods"].([]any)
	if len(ps) == 0 {
		return nil
	}
	if have, ok := cur.Settings["denyMaintenancePeriods"]; ok && reflect.DeepEqual(have, raw["denyMaintenancePeriods"]) {
		return nil
	}
	mv := cur.maintenanceVersion()
	if !maintenanceStale(cur, now) {
		return nil
	}
	return Errorf(http.StatusBadRequest, "Invalid request: you can't set a deny maintenance period for an instance whose maintenance version, %s, "+
		"is older than 12 months. Update the instance to maintenance version %s first, with self-service maintenance, then set the deny maintenance period.",
		mv, eventTarget(cur))
}

// maintenanceStale is whether spec's maintenance version is older than 12
// months at now while a newer one is there for it.
func maintenanceStale(spec Spec, now time.Time) bool {
	mv := spec.maintenanceVersion()
	t := eventTarget(spec)
	if mv == "" || t == "" || t == mv {
		return false
	}
	d, ok := releaseDay(mv)
	return ok && d.AddDate(1, 0, 0).Before(now)
}

// releaseDay is a maintenance version's release date, its R part:
// 2026-09-21 for POSTGRES_16_15.R20260921.00_00.
func releaseDay(mv string) (time.Time, bool) {
	_, rest, ok := strings.Cut(mv, ".R")
	if !ok || len(rest) < 8 {
		return time.Time{}, false
	}
	d, err := time.Parse("20060102", rest[:8])
	return d, err == nil
}

// Mailer hands one plain-text email to the local mail sink
// (internal/mailsink's Sink): source is its X-CloudBurrow-Source.
type Mailer interface {
	Send(ctx context.Context, source, from string, to []string, subject, text string) error
}

// MaintenanceSender is the From address of the maintenance notifications.
// UNVERIFIED (re-read 2026-12-03): Google's own sender is not documented.
const MaintenanceSender = "cloudsql-noreply@cloudburrow.localhost"

// MaintenanceMailSource is the notifications' X-CloudBurrow-Source.
const MaintenanceMailSource = "cloudsql"

// NotificationsControlPath is CloudBurrow's control endpoint for the
// maintenance notification preference, not a Cloud SQL API: GET
// /cloudburrow/v1/projects/{project}/maintenanceNotifications answers
// {"emails": [...]}, the users opted in; POST with {"email", "enabled"}
// opts one in or out, as the console's Communication page does for its
// user.
const NotificationsControlPath = "maintenanceNotifications"

// notifier is the maintenance notification state.
type notifier struct {
	mu     sync.Mutex
	mailer Mailer
	// optIn is each project's opted-in users.
	optIn map[string]map[string]bool
	// path keeps optIn across `up` for a persistent instance, "" for none.
	path string
	// sent are the notifications delivered (or refused), for tests.
	sent []sentNotice
}

// sentNotice is one notification sent.
type sentNotice struct {
	To, Subject, Text string
	Err               error
}

// SetMailer sets the local mail sink the maintenance notifications go to;
// without one they are not sent.
func (s *Server) SetMailer(m Mailer) {
	s.notify.mu.Lock()
	s.notify.mailer = m
	s.notify.mu.Unlock()
}

// loadNotifications reads the opted-in users kept beside the instances'
// state (statePath), when there is one.
func (s *Server) loadNotifications(statePath string) {
	if statePath == "" {
		return
	}
	n := &s.notify
	n.mu.Lock()
	defer n.mu.Unlock()
	n.path = filepath.Join(filepath.Dir(statePath), "sql-maintenance-notifications.json")
	b, err := os.ReadFile(n.path)
	if err != nil {
		return
	}
	var m map[string][]string
	if json.Unmarshal(b, &m) != nil {
		return
	}
	n.optIn = map[string]map[string]bool{}
	for p, es := range m {
		n.optIn[p] = map[string]bool{}
		for _, e := range es {
			n.optIn[p][e] = true
		}
	}
}

// optedInLocked is project's opted-in users, sorted; the caller holds
// notify.mu.
func (n *notifier) optedInLocked(project string) []string {
	out := []string{}
	for e := range n.optIn[project] {
		out = append(out, e)
	}
	sort.Strings(out)
	return out
}

// saveLocked keeps optIn; the caller holds notify.mu.
func (n *notifier) saveLocked() error {
	if n.path == "" {
		return nil
	}
	m := map[string][]string{}
	for p := range n.optIn {
		if es := n.optedInLocked(p); len(es) > 0 {
			m[p] = es
		}
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	tmp := n.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, n.path)
}

// MaintenanceNotificationEmails is project's users opted in to the
// maintenance notifications, sorted: the console's Communication page
// (#2480) reads it.
func (s *Server) MaintenanceNotificationEmails(project string) []string {
	n := &s.notify
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.optedInLocked(project)
}

// SetMaintenanceNotification opts email in or out of project's
// maintenance notifications, kept with the instances' state, and returns
// its opted-in users: the control endpoint and the console's
// Communication page (#2480) call it.
func (s *Server) SetMaintenanceNotification(project, email string, enabled bool) ([]string, error) {
	e := strings.TrimSpace(email)
	if project == "" || e == "" || strings.ContainsAny(e, " \r\n<>,") || !strings.Contains(e, "@") {
		return nil, Errorf(http.StatusBadRequest, "Invalid request: give {\"email\": an email address, \"enabled\": true or false}, not %q.", email)
	}
	n := &s.notify
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.optIn == nil {
		n.optIn = map[string]map[string]bool{}
	}
	if enabled {
		if n.optIn[project] == nil {
			n.optIn[project] = map[string]bool{}
		}
		n.optIn[project][e] = true
	} else {
		delete(n.optIn[project], e)
	}
	if err := n.saveLocked(); err != nil {
		return nil, err
	}
	return n.optedInLocked(project), nil
}

// serveNotificationsControl serves NotificationsControlPath for project.
func (s *Server) serveNotificationsControl(r *http.Request, project string) (any, error) {
	switch r.Method {
	case http.MethodGet:
		return map[string]any{"emails": s.MaintenanceNotificationEmails(project)}, nil
	case http.MethodPost:
		var body struct {
			Email   string `json:"email"`
			Enabled *bool  `json:"enabled"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, Errorf(http.StatusBadRequest, "Invalid request: %v.", err)
		}
		if body.Enabled == nil {
			return nil, Errorf(http.StatusBadRequest, "Invalid request: give {\"email\": an email address, \"enabled\": true or false}, not %q.", body.Email)
		}
		es, err := s.SetMaintenanceNotification(project, body.Email, *body.Enabled)
		if err != nil {
			return nil, err
		}
		return map[string]any{"emails": es}, nil
	}
	return nil, Errorf(http.StatusNotFound, "method %s is not served on %s", r.Method, r.URL.Path)
}

// noticeKind is a maintenance notification's kind (#2441, #2480).
type noticeKind int

const (
	noticeUpcoming noticeKind = iota
	noticeRescheduled
	noticeStarted
	noticeCompleted
	noticeCanceled
)

// notifyUpcoming sends the upcoming-maintenance email of spec's event m
// to the users opted in on its project, a new one when rescheduled.
func (s *Server) notifyUpcoming(spec Spec, m Maintenance, rescheduled bool) {
	k := noticeUpcoming
	if rescheduled {
		k = noticeRescheduled
	}
	s.notifyMaintenance(spec, m, k)
}

// notifyMaintenance sends the notification k of spec's event m to the
// users opted in on its project: none for a read replica or read pool, or
// an instance with no maintenance window; an upcoming one, none for an
// event that starts in a deny maintenance period, which skips it. It runs
// without the instances' lock.
func (s *Server) notifyMaintenance(spec Spec, m Maintenance, k noticeKind) {
	if spec.MasterInstanceName != "" {
		return
	}
	if _, _, _, set := window(spec); !set {
		return
	}
	if (k == noticeUpcoming || k == noticeRescheduled) && denied(spec, m.Start) {
		return
	}
	n := &s.notify
	n.mu.Lock()
	mailer, to := n.mailer, n.optedInLocked(spec.Project)
	n.mu.Unlock()
	if mailer == nil || len(to) == 0 {
		return
	}
	subject, text := maintenanceMail(spec, m, k)
	for _, e := range to {
		ctx, cancel := context.WithTimeout(s.lifetime(), 30*time.Second)
		err := mailer.Send(ctx, MaintenanceMailSource, MaintenanceSender, []string{e}, subject, text)
		cancel()
		n.mu.Lock()
		n.sent = append(n.sent, sentNotice{To: e, Subject: subject, Text: text, Err: err})
		n.mu.Unlock()
	}
}

// maintenanceMail is notification k's subject and text: the upcoming
// one's subject is Google's title.
func maintenanceMail(spec Spec, m Maintenance, k noticeKind) (string, string) {
	if k == noticeUpcoming || k == noticeRescheduled {
		return upcomingMail(spec, m, k == noticeRescheduled)
	}
	var subject, lead string
	switch k {
	case noticeStarted:
		subject = "Maintenance started for your Cloud SQL instance " + spec.Name
		lead = "Maintenance has started on your Cloud SQL instance %s. The instance restarts, so it is unavailable for a few minutes.\n\n"
	case noticeCompleted:
		subject = "Maintenance completed for your Cloud SQL instance " + spec.Name
		lead = "Maintenance has completed on your Cloud SQL instance %s.\n\n"
	default:
		subject = "Maintenance canceled for your Cloud SQL instance " + spec.Name
		lead = "The scheduled maintenance of your Cloud SQL instance %s has been canceled.\n\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, lead, spec.Name)
	fmt.Fprintf(&b, "Project: %s\nInstance: %s\nDatabase version: %s\n", spec.Project, spec.Name, spec.DatabaseVersion)
	if mv := spec.maintenanceVersion(); mv != "" {
		fmt.Fprintf(&b, "Maintenance version: %s\n", mv)
	}
	if k == noticeCanceled {
		fmt.Fprintf(&b, "Canceled maintenance start time: %s\n", m.Start.UTC().Format(time.RFC3339))
		if denied(spec, m.Start) {
			b.WriteString("Reason: the scheduled time falls within a deny maintenance period of the instance.\n")
		}
	} else {
		fmt.Fprintf(&b, "Maintenance start time: %s\n", m.Start.UTC().Format(time.RFC3339))
	}
	b.WriteString("\nYou receive this email because you opted in to Cloud SQL maintenance window notifications for this project.\n")
	return subject, b.String()
}

// upcomingMail is the upcoming-maintenance email's subject, Google's
// title, and text.
func upcomingMail(spec Spec, m Maintenance, rescheduled bool) (string, string) {
	subject := "Upcoming maintenance for your Cloud SQL instance " + spec.Name
	var b strings.Builder
	if rescheduled {
		fmt.Fprintf(&b, "The maintenance of your Cloud SQL instance %s has been rescheduled.\n\n", spec.Name)
	} else {
		fmt.Fprintf(&b, "A maintenance update is available for your Cloud SQL instance %s.\n\n", spec.Name)
	}
	fmt.Fprintf(&b, "Project: %s\nInstance: %s\nDatabase version: %s\n", spec.Project, spec.Name, spec.DatabaseVersion)
	if t := eventTarget(spec); t != "" {
		fmt.Fprintf(&b, "Current maintenance version: %s\n", spec.maintenanceVersion())
		if t != spec.maintenanceVersion() {
			fmt.Fprintf(&b, "Maintenance version to be applied: %s\n", t)
		}
	}
	fmt.Fprintf(&b, "Scheduled start time (approximate): %s\n", m.Start.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "Reschedule deadline: %s\n\n", m.Deadline.UTC().Format(time.RFC3339))
	b.WriteString("The time given in this notification is approximate. You can reschedule the maintenance, at least 24 hours before it starts, " +
		"with instances.rescheduleMaintenance or `gcloud sql reschedule-maintenance`, or apply it now with self-service maintenance.\n\n" +
		"You receive this email because you opted in to Cloud SQL maintenance window notifications for this project.\n")
	return subject, b.String()
}
