package main

// The console's SQL Server instance actions (#1916): Export and Import of
// BAK files, and the licence checkbox on the actions that make a new SQL
// Server instance (Create a clone, Restore to a new instance), whose user
// accepts Microsoft's licence for it as on Create instance.

import (
	"strings"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
	sqladminapi "google.golang.org/api/sqladmin/v1"
)

// mssqlEULAField is the licence checkbox, shown when vis holds.
func mssqlEULAField(vis map[string]string) console.Field {
	return console.Field{Name: "mssqlEula", Label: "I accept Microsoft's licence terms for SQL Server", Type: "checkbox",
		VisibleWhen: vis,
		Help: "The new instance runs Microsoft's SQL Server image, which starts only once its End-User Licensing Agreement is " +
			"accepted, and CloudBurrow never accepts it for you. Checking this accepts it for the new instance; it is recorded " +
			"on the instance and shown by cloudburrow status. Not needed when cloudburrow up was started with --accept-mssql-eula.",
		Links: []console.Link{{Label: "Microsoft SQL Server End-User Licensing Agreement", URL: sqladmin.MSSQLEULAURL},
			{Label: "SQL Server licensing terms, by edition", URL: sqladmin.MSSQLLicensesURL}}}
}

// sqlServerBackupActions adds SQL Server's fields to Create a clone (the
// licence, and cloneContext.databaseNames) and Restore (the licence, for
// Restore to a new instance).
func sqlServerBackupActions(acts []console.Action) []console.Action {
	for i := range acts {
		switch acts[i].ID {
		case "clone":
			acts[i].Fields = append(acts[i].Fields,
				console.Field{Name: "databaseNames", Label: "Databases", Type: "text", VisibleWhen: map[string]string{"cloneFrom": "current"},
					Help: "SQL Server only: clone only these databases, separated by commas. Empty clones every database."},
				mssqlEULAField(nil))
		case "restore-backup":
			acts[i].Fields = append(acts[i].Fields, mssqlEULAField(map[string]string{"restoreTo": "new"}))
		}
	}
	return acts
}

// sqlServerTransferActions are a SQL Server instance's Export and Import:
// one database to or from a BAK file (.bak, or .bak.gz).
func sqlServerTransferActions() []console.Action {
	uri := console.Field{Name: "uri", Label: "Cloud Storage file", Type: "text", Required: true, Pattern: "^gs://[^\\/]+/.+$",
		Help: "gs://bucket/file.bak in this instance's Cloud Storage; a name ending in .gz is gzip."}
	fileType := console.Field{Name: "fileType", Label: "Format", Type: "select", Required: true, Options: []string{"BAK"}, Default: "BAK"}
	db := console.Field{Name: "database", Label: "Database", Type: "text", Required: true}
	return []console.Action{
		{ID: "export", Label: "Export", Fields: []console.Field{uri, fileType, db,
			{Name: "bakType", Label: "Backup type", Type: "select", Options: []string{"FULL", "DIFF"}, Default: "FULL",
				OptionLabels: map[string]string{"FULL": "Full", "DIFF": "Differential"}},
			{Name: "differentialBase", Label: "Use as a differential base", Type: "checkbox", Default: "false",
				VisibleWhen: map[string]string{"bakType": "FULL"},
				Help:        "A full backup a later differential export builds on; without it the export is copy-only."}}},
		{ID: "import", Label: "Import", Confirm: "The BAK file is restored as a new database of the instance.",
			Fields: []console.Field{uri, fileType, {Name: "database", Label: "Database", Type: "text", Required: true,
				Help: "The database the file is restored as; for a full backup it must not exist yet."},
				{Name: "bakType", Label: "Backup type", Type: "select", Options: []string{"FULL", "DIFF", "TLOG"}, Default: "FULL",
					OptionLabels: map[string]string{"FULL": "Full", "DIFF": "Differential", "TLOG": "Transaction log"}},
				{Name: "noRecovery", Label: "Leave the database restoring (NORECOVERY)", Type: "checkbox", Default: "false",
					Help: "To import a differential or transaction log backup on top of it next."},
				{Name: "recoveryOnly", Label: "Only bring the database online (RECOVERY)", Type: "checkbox", Default: "false",
					Help: "Recover a database an earlier import left restoring; the file is not read."}}},
	}
}

// sqlServerExport is the console's BAK export.
func sqlServerExport(x *sqladminapi.ExportContext, v map[string]string) {
	o := &sqladminapi.ExportContextBakExportOptions{BakType: v["bakType"]}
	if o.BakType != "DIFF" {
		o.DifferentialBase = v["differentialBase"] == "true"
	}
	x.BakExportOptions = o
}

// sqlServerImport is the console's BAK import.
func sqlServerImport(x *sqladminapi.ImportContext, v map[string]string) {
	x.BakImportOptions = &sqladminapi.ImportContextBakImportOptions{BakType: v["bakType"],
		NoRecovery: v["noRecovery"] == "true", RecoveryOnly: v["recoveryOnly"] == "true"}
}

// consoleDatabaseNames is Create a clone's Databases, split.
func consoleDatabaseNames(s string) []string {
	var out []string
	for _, n := range strings.Split(s, ",") {
		if n = strings.TrimSpace(n); n != "" {
			out = append(out, n)
		}
	}
	return out
}
