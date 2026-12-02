package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	dmspb "cloud.google.com/go/clouddms/apiv1/clouddmspb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/datamigration"
)

// SQL Server migrations in the console (#2257): Google's "Create a
// migration job" for a SQL Server source, its Databases tab and its
// Promote (sqlserver/create-migration-job, finalize-migration and
// migration-job-actions, read 2026-12-02).

// dmsSQLServerPattern is the backup file pattern gcloud sends by default
// (gcloud 594's --sqlserver-backup-file-pattern).
const dmsSQLServerPattern = `.*(\.|_)(<epoch>\d*)\.(trn|bak|trn\.final)`

// dmsSQLServerJob fills a SQL Server job's configuration from the form.
func dmsSQLServerJob(j *dmspb.MigrationJob, v map[string]string) error {
	j.Type = dmspb.MigrationJob_CONTINUOUS
	enc := map[string]map[string]any{}
	if t := strings.TrimSpace(v["ssEncrypted"]); t != "" {
		var list []struct {
			Database          string         `json:"database"`
			EncryptionOptions map[string]any `json:"encryptionOptions"`
		}
		if err := json.Unmarshal([]byte(t), &list); err != nil {
			return fmt.Errorf("encrypted databases: %v", err)
		}
		for _, e := range list {
			enc[e.Database] = e.EncryptionOptions
		}
	}
	var backups []any
	for _, d := range splitList(v["ssDatabases"]) {
		b := map[string]any{"database": d}
		if o, ok := enc[d]; ok {
			b["encryptionOptions"] = o
			delete(enc, d)
		}
		backups = append(backups, b)
	}
	for d := range enc {
		return fmt.Errorf("the encrypted database %s is not one of the databases to migrate", d)
	}
	cfg := map[string]any{"backupFilePattern": dmsSQLServerPattern, "databaseBackups": backups}
	if dmsChecked(v["ssDiff"]) {
		cfg["useDiffBackup"] = true
	}
	if dmsChecked(v["ssPromoteWhenReady"]) {
		cfg["promoteWhenReady"] = true
	}
	return datamigration.SetSQLServerConfig(j, cfg)
}

// dmsSQLServerDetail is a SQL Server job's page: its configuration and its
// Databases tab, a database's state, phase, last backup restored and
// error.
func dmsSQLServerDetail(ctx context.Context, s *datamigration.Server, j *dmspb.MigrationJob, ss datamigration.SQLServerJob) console.Detail {
	errText := "-"
	if e := j.GetError(); e != nil {
		errText = e.GetMessage()
	}
	yes := func(b bool) string {
		if b {
			return "Yes"
		}
		return "No"
	}
	objects := console.Listing{Columns: []string{"Status", "Phase", "Last backup restored", "Error"}, NameColumn: "Database",
		Noun: "databases", SelectActions: dmsSQLServerSelectActions()}
	for _, r := range s.SQLServerDatabases(j.GetName()) {
		objects.Items = append(objects.Items, console.Resource{Name: r.Database, Selectable: r.State != "COMPLETED",
			Fields: map[string]string{"Database": r.Database, "Status": r.State, "Phase": kmsOrDash(r.Phase),
				"Last backup restored": kmsOrDash(r.LastBackup), "Error": kmsOrDash(r.Error)}})
	}
	objects.Total = len(objects.Items)
	return console.Detail{
		Summary: []console.Property{{Label: "Status", Value: dmsStatus(j)}, {Label: "Type", Value: dmsType(j.GetType())}, {Label: "Region", Value: kmsLocation(j.GetName())}},
		Sections: []console.Section{{ID: "details", Label: "Details", Kind: console.KindProperties, Groups: []console.PropertyGroup{
			{Heading: "Migration job", Properties: []console.Property{
				{Label: "Migration job ID", Value: lastSegment(j.GetName())}, {Label: "Migration job name", Value: kmsOrDash(j.GetDisplayName())},
				{Label: "Status", Value: dmsStatus(j)}, {Label: "Type", Value: dmsType(j.GetType())}, {Label: "Error", Value: errText},
				{Label: "Duration", Value: dmsDuration(j)}, {Label: "Created", Value: kmsTime(j.GetCreateTime())}, {Label: "Ended", Value: kmsTime(j.GetEndTime())}}},
			{Heading: "Source", Properties: []console.Property{{Label: "Connection profile", Value: j.GetSource()},
				{Label: "Database engine", Value: "SQL Server"}, {Label: "Databases to migrate", Value: strings.Join(ss.Databases, ", ")},
				{Label: "Encrypted databases", Value: kmsOrDash(strings.Join(ss.Encrypted, ", "))},
				{Label: "Backup file pattern", Value: ss.Pattern}, {Label: "Use differential backups", Value: yes(ss.UseDiffBackup)},
				{Label: "Promote databases when ready", Value: yes(ss.PromoteWhenReady)}}},
			{Heading: "Destination", Properties: []console.Property{{Label: "Connection profile", Value: j.GetDestination()},
				{Label: "Database engine", Value: "Cloud SQL for SQL Server"}}},
		}}, {ID: "objects", Label: "Databases", Listing: objects}},
	}
}

// dmsSQLServerSelectActions are the Databases tab's Promote and Restart of
// the checked databases: "To promote a subset of databases, select them,
// then click Promote" (sqlserver/finalize-migration, read 2026-12-02).
func dmsSQLServerSelectActions() []console.Action {
	sel := []console.Field{{Name: dmsDatabasesField, Type: "hidden"}}
	return []console.Action{
		{ID: "promotedbs", Label: "Promote", Destructive: true, SelectionField: dmsDatabasesField, Fields: sel, Submit: "Promote",
			ConfirmStyle: console.DeleteConfirmClick, ConfirmTitle: "Promote the selected databases?",
			Confirm: "The checked databases, ready to promote, are brought online in the destination; no backups are restored into them after."},
		{ID: "restartdbs", Label: "Restart", SelectionField: dmsDatabasesField, Fields: sel, Submit: "Restart",
			ConfirmStyle: console.DeleteConfirmClick, ConfirmTitle: "Restart the selected databases?",
			Confirm: "The checked databases are dropped from the destination and restored again from their backups."},
	}
}

// dmsSQLServerActions are a SQL Server job's actions.
func dmsSQLServerActions(j *dmspb.MigrationJob) []console.Action {
	st, ph := j.GetState(), j.GetPhase()
	unavail := func(ok bool, why string) string {
		if ok {
			return ""
		}
		return why
	}
	notStarted := st == dmspb.MigrationJob_NOT_STARTED || st == dmspb.MigrationJob_DRAFT
	return append(dmsSQLServerSelectActions(), []console.Action{
		{ID: "verify", Label: "Test job"},
		{ID: "start", Label: "Start", Unavailable: unavail(notStarted, "Only a job not started yet is started.")},
		{ID: "stop", Label: "Stop", Unavailable: unavail(st == dmspb.MigrationJob_RUNNING, "Only a running job is stopped."),
			Confirm: "No more backups are restored until the job is resumed.", ConfirmWord: lastSegment(j.GetName())},
		{ID: "resume", Label: "Resume", Unavailable: unavail(st == dmspb.MigrationJob_STOPPED, "Only a stopped job is resumed.")},
		{ID: "promote", Label: "Promote", Destructive: true,
			Unavailable: unavail(st == dmspb.MigrationJob_RUNNING && datamigration.PhaseName(ph) == "READY_FOR_PROMOTE",
				"A job is promoted once its databases are ready to promote (their final transaction log backup restored)."),
			Confirm: "Every database ready to promote is brought online in the destination.", ConfirmStyle: console.DeleteConfirmClick,
			ConfirmTitle: "Promote migration job?"},
		{ID: "restart", Label: "Restart", Unavailable: unavail(st == dmspb.MigrationJob_STOPPED || st == dmspb.MigrationJob_FAILED || st == dmspb.MigrationJob_RUNNING,
			"A stopped, failed or running job is restarted."), Confirm: "The job's databases are dropped from the destination and restored again from their backups.",
			ConfirmWord: lastSegment(j.GetName())},
		{ID: "edit", Label: "Edit", Fields: []console.Field{{Name: "displayName", Label: "Migration job name", Type: "text", Default: j.GetDisplayName()}}},
		{ID: "delete", Label: "Delete", Destructive: true, Leaves: true,
			Confirm: "The destination instance and its databases stay.", ConfirmWord: lastSegment(j.GetName())},
	}...)
}
