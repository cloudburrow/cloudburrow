package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
	sqladminapi "google.golang.org/api/sqladmin/v1"
)

// The Cloud SQL page's maintenance (#1524): a created instance's
// Scheduled maintenance and its schedule deadline in the summary;
// Reschedule maintenance (instances.rescheduleMaintenance) while one is
// scheduled; and CloudBurrow's own Schedule maintenance and Cancel
// maintenance, which stand in for Google scheduling an update, through
// the control endpoint sqladmin.MaintenanceControlPrefix.

// maintenanceSummary is the instance's maintenance version, window and
// event: the Overview's Maintenance card. The maintenance version is
// "the Maintenance section of the Instance overview page" (Google's
// maintenance page, read 2026-12-03); where a newer one is available it
// carries an Update link to self-service maintenance (#2431).
func maintenanceSummary(in *sqladminapi.DatabaseInstance) []console.Property {
	var out []console.Property
	if in.MaintenanceVersion != "" {
		pr := console.Property{Label: "Maintenance version", Value: in.MaintenanceVersion}
		if selfServiceMaintenanceAction(in) != nil {
			pr.Action, pr.ActionText = selfServiceMaintenanceID, "Update"
		}
		out = append(out, pr)
	}
	if len(in.AvailableMaintenanceVersions) > 0 {
		out = append(out, console.Property{Label: "Available maintenance versions", Value: strings.Join(in.AvailableMaintenanceVersions, ", ")})
	}
	if st := in.Settings; st != nil && st.MaintenanceWindow != nil && (st.MaintenanceWindow.Day != 0 || st.MaintenanceWindow.Hour != 0) {
		day := "Any day"
		if d := st.MaintenanceWindow.Day; d >= 1 && d <= 7 {
			day = time.Weekday(d % 7).String()
		}
		out = append(out, console.Property{Label: "Maintenance window (UTC)", Value: fmt.Sprintf("%s, %02d:00", day, st.MaintenanceWindow.Hour)})
	}
	if m := in.ScheduledMaintenance; m != nil {
		out = append(out, console.Property{Label: "Scheduled maintenance", Value: m.StartTime},
			console.Property{Label: "Reschedule deadline", Value: m.ScheduleDeadlineTime})
	}
	return out
}

// selfServiceMaintenanceID is the Update beside the maintenance version.
const selfServiceMaintenanceID = "self-service-maintenance"

// selfServiceMaintenanceAction is self-service maintenance (#2431): a
// patch of maintenanceVersion to one of availableMaintenanceVersions, a
// SELF_SERVICE_MAINTENANCE operation that restarts the read replicas, then
// the instance, on that release (#2416). Offered only where a newer version
// is available, on a created instance that is not stopped, as Cloud SQL
// refuses one on a stopped instance; nil otherwise.
func selfServiceMaintenanceAction(in *sqladminapi.DatabaseInstance) *console.Action {
	if len(in.AvailableMaintenanceVersions) == 0 || upSQLInstance(in.Name) || in.InstanceType == "ON_PREMISES_INSTANCE" {
		return nil
	}
	if in.Settings != nil && in.Settings.ActivationPolicy == "NEVER" {
		return nil
	}
	newest := in.AvailableMaintenanceVersions[len(in.AvailableMaintenanceVersions)-1]
	for _, v := range in.AvailableMaintenanceVersions {
		if v > newest {
			newest = v
		}
	}
	scope := "The instance restarts on it, so it is unavailable for a few minutes."
	if len(in.ReplicaNames) > 0 {
		scope = "Its read replicas (" + strings.Join(in.ReplicaNames, ", ") + ") are updated first, then the instance; each restarts on it, so it is unavailable for a few minutes."
	}
	return &console.Action{ID: selfServiceMaintenanceID, Label: "Update maintenance version", Title: "Self-service maintenance", Submit: "Update", Linked: true,
		Fields: []console.Field{{Name: "maintenanceVersion", Label: "Maintenance version", Type: "select", Required: true,
			Options: in.AvailableMaintenanceVersions, Default: newest,
			Help: "Current: " + in.MaintenanceVersion + ". Maintenance updates are cumulative: the newest includes every earlier one. " +
				"Self-service maintenance installs it now. " + scope}}}
}

// maintenanceActions are the maintenance actions a created instance's
// page offers.
func maintenanceActions(in *sqladminapi.DatabaseInstance) []console.Action {
	if upSQLInstance(in.Name) || in.InstanceType == "ON_PREMISES_INSTANCE" {
		return nil
	}
	var ssm []console.Action
	if a := selfServiceMaintenanceAction(in); a != nil {
		ssm = append(ssm, *a)
	}
	acts := append(ssm, console.Action{ID: "schedule-maintenance", Label: "Schedule maintenance (CloudBurrow)", Fields: []console.Field{
		{Name: "startTime", Label: "Start time (UTC, RFC 3339)", Type: "text",
			Help: "CloudBurrow only, standing in for an update Google schedules: empty for the first maintenance window a week away. At this time the instance restarts in a MAINTENANCE operation, unless a deny maintenance period holds it or the instance is stopped."}}})
	if m := in.ScheduledMaintenance; m != nil {
		help := "Until " + m.ScheduleDeadlineTime + "."
		if !m.CanReschedule {
			help = "It starts within 24 hours, so Cloud SQL no longer reschedules it."
		}
		acts = append(acts,
			console.Action{ID: "reschedule-maintenance", Label: "Reschedule maintenance", Fields: []console.Field{
				{Name: "rescheduleType", Label: "Reschedule", Type: "select", Required: true, Default: "NEXT_AVAILABLE_WINDOW",
					Options: []string{"IMMEDIATE", "NEXT_AVAILABLE_WINDOW", "SPECIFIC_TIME"},
					Help:    "IMMEDIATE applies the update now; NEXT_AVAILABLE_WINDOW moves it to the next maintenance window; SPECIFIC_TIME to the time below. " + help},
				{Name: "scheduleTime", Label: "Specific time (UTC, RFC 3339)", Type: "text", Help: "With SPECIFIC_TIME only."}}},
			console.Action{ID: "cancel-maintenance", Label: "Cancel maintenance (CloudBurrow)",
				Confirm: "The scheduled maintenance event is removed, as if Google had not scheduled it."})
	}
	return acts
}

// maintenanceAct performs the maintenance actions; ok is false for any
// other action.
func (p cloudSQLInstancesProvider) maintenanceAct(ctx context.Context, svc *sqladminapi.Service, project, name, action string, v map[string]string) (bool, error) {
	switch action {
	case selfServiceMaintenanceID:
		mv := strings.TrimSpace(v["maintenanceVersion"])
		if mv == "" {
			return true, fmt.Errorf("choose a maintenance version")
		}
		if _, err := svc.Instances.Patch(project, name, &sqladminapi.DatabaseInstance{MaintenanceVersion: mv}).Context(ctx).Do(); err != nil {
			return true, sqlAPIError(err)
		}
		return true, nil
	case "reschedule-maintenance":
		_, err := svc.Projects.Instances.RescheduleMaintenance(project, name, &sqladminapi.SqlInstancesRescheduleMaintenanceRequestBody{
			Reschedule: &sqladminapi.Reschedule{RescheduleType: v["rescheduleType"], ScheduleTime: strings.TrimSpace(v["scheduleTime"])}}).Context(ctx).Do()
		if err != nil {
			return true, sqlAPIError(err)
		}
		return true, nil
	case "schedule-maintenance", "cancel-maintenance":
		verb := "scheduleMaintenance"
		body := map[string]string{}
		if action == "cancel-maintenance" {
			verb = "cancelMaintenance"
		} else if s := strings.TrimSpace(v["startTime"]); s != "" {
			body["startTime"] = s
		}
		b, _ := json.Marshal(body)
		url := "http://" + p.endpoint + sqladmin.MaintenanceControlPrefix + project + "/instances/" + name + ":" + verb
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
		if err != nil {
			return true, err
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return true, err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			var e struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			_ = json.NewDecoder(res.Body).Decode(&e)
			return true, fmt.Errorf("%s: %s", verb, e.Error.Message)
		}
		return true, nil
	}
	return false, nil
}
