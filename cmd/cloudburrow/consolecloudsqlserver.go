package main

// The console's SQL Server instance actions (#1916): Export of BAK files
// (one file or striped), transaction logs and TDE certificates, Import of
// BAK files (striped or encrypted ones too), SQL files and TDE
// certificates, and the licence
// checkbox on the actions that make a new SQL Server instance (Create a
// clone, Restore to a new instance, Create read replica), whose user
// accepts Microsoft's licence for it as on Create instance.

import (
	"strconv"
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

// sqlServerReplicaActions adds SQL Server's fields to Create read replica
// (the licence, and replicaConfiguration.cascadableReplica), offered on a
// replica only when it is cascadable: "you can create a cascading replica
// only from a cascadable replica" (sqlserver/replication/cross-region-replicas).
func sqlServerReplicaActions(in *sqladminapi.DatabaseInstance, acts []console.Action) []console.Action {
	cascadable := in.ReplicaConfiguration != nil && in.ReplicaConfiguration.CascadableReplica
	var out []console.Action
	for _, a := range acts {
		if a.ID == "create-replica" {
			if in.MasterInstanceName != "" && !cascadable {
				continue
			}
			a.Fields = append(a.Fields,
				console.Field{Name: "cascadable", Label: "Cascadable replica", Type: "checkbox", Default: "false",
					Help: "A replica in another region that can have replicas of its own, and becomes a disaster recovery " +
						"replica (replicaConfiguration.cascadableReplica): Enterprise Plus primaries only."},
				mssqlEULAField(nil))
		}
		out = append(out, a)
	}
	return out
}

// tdeFields are a TDE certificate's fields, on Export and Import when
// Format is TDE (tdeExportOptions and tdeImportOptions).
func tdeFields(export bool) []console.Field {
	tde := map[string]string{"fileType": "TDE"}
	name := console.Field{Name: "tdeName", Label: "Certificate name", Type: "text", VisibleWhen: tde,
		Help: "The name the certificate is imported as: it becomes gcloud_tde_user_NAME_GUID in master."}
	password := "The password the private key file is encrypted with."
	if export {
		name.Help = "The certificate's full name, with its prefix and suffix, as SELECT name FROM sys.certificates lists it."
		password = "The password the exported private key file is encrypted with."
	}
	return []console.Field{name,
		{Name: "privateKeyPath", Label: "Private key file", Type: "text", VisibleWhen: tde, Pattern: "^gs://[^\\/]+/.+$",
			Help: "gs://bucket/file.pvk in this instance's Cloud Storage. The Cloud Storage file above is the certificate (.cer)."},
		{Name: "privateKeyPassword", Label: "Private key password", Type: "password", VisibleWhen: tde, Help: password}}
}

// sqlServerTransferActions are a SQL Server instance's Export (one
// database to a BAK file or a striped set, its transaction logs to a
// folder, or a TDE certificate) and Import (a BAK file, striped or
// encrypted, a SQL file into an existing database, or a TDE certificate).
func sqlServerTransferActions() []console.Action {
	uri := console.Field{Name: "uri", Label: "Cloud Storage file", Type: "text", Required: true, Pattern: "^gs://[^\\/]+/.+$",
		Help: "gs://bucket/file.bak in this instance's Cloud Storage; a name ending in .gz is gzip. For transaction logs, the folder they are written to."}
	db := console.Field{Name: "database", Label: "Database", Type: "text", Required: true}
	importURI := uri
	importURI.Help = "gs://bucket/file.bak or .sql in this instance's Cloud Storage; a name ending in .gz is gzip."
	bak := map[string]string{"fileType": "BAK"}
	encrypted := map[string]string{"fileType": "BAK", "encrypted": "true"}
	db.VisibleWhen = bak
	return []console.Action{
		{ID: "export", Label: "Export", Fields: append([]console.Field{uri,
			{Name: "fileType", Label: "Format", Type: "select", Required: true, Options: []string{"BAK", "TDE"}, Default: "BAK",
				OptionLabels: map[string]string{"BAK": "BAK", "TDE": "TDE certificate"},
				Help:         "SQL Server exports BAK files, or a TDE certificate and its private key; exporting to a SQL dump file isn't supported for SQL Server."}, db,
			{Name: "bakType", Label: "Backup type", Type: "select", Options: []string{"FULL", "DIFF", "TLOG"}, Default: "FULL",
				OptionLabels: map[string]string{"FULL": "Full", "DIFF": "Differential", "TLOG": "Transaction log"}},
			{Name: "differentialBase", Label: "Use as a differential base", Type: "checkbox", Default: "false",
				VisibleWhen: map[string]string{"bakType": "FULL"},
				Help:        "A full backup a later differential export builds on; without it the export is copy-only."},
			{Name: "exportLogStartTime", Label: "Start time (UTC)", Type: "text", VisibleWhen: map[string]string{"bakType": "TLOG"},
				Pattern: "^\\d{4}-\\d{2}-\\d{2}T\\d{2}:\\d{2}:\\d{2}(\\.\\d+)?Z$",
				Help:    "The logs from this time, such as 2026-11-28T10:00:00Z; empty is the start of the log retention. Needs point-in-time recovery."},
			{Name: "exportLogEndTime", Label: "End time (UTC)", Type: "text", VisibleWhen: map[string]string{"bakType": "TLOG"},
				Pattern: "^\\d{4}-\\d{2}-\\d{2}T\\d{2}:\\d{2}:\\d{2}(\\.\\d+)?Z$",
				Help:    "The logs up to this time; empty is now. Log files already in the folder are not exported again."},
			{Name: "striped", Label: "Striped export", Type: "checkbox", Default: "false", VisibleWhen: bak,
				Help: "Write the backup across several files in an empty folder (the Cloud Storage file above is the folder)."},
			{Name: "stripeCount", Label: "Number of stripes", Type: "text", Pattern: "^([1-9]|[1-5][0-9]|6[0-4])?$",
				VisibleWhen: map[string]string{"fileType": "BAK", "striped": "true"},
				Help:        "From 1 to 64; empty sets an optimal number automatically."}}, tdeFields(true)...)},
		{ID: "import", Label: "Import", Confirm: "A BAK file is restored as a new database of the instance; a SQL file is run in an existing one; " +
			"a TDE certificate is added to the instance.",
			Fields: append([]console.Field{importURI,
				{Name: "fileType", Label: "Format", Type: "select", Required: true, Options: []string{"BAK", "SQL", "TDE"}, Default: "BAK",
					OptionLabels: map[string]string{"BAK": "BAK", "SQL": "SQL", "TDE": "TDE certificate"}},
				{Name: "database", Label: "Database", Type: "text",
					Help: "For a BAK file, the database it is restored as (for a full backup it must not exist yet); for a SQL file, the " +
						"existing database it runs in, unless the file has its own USE statement. Not used for a TDE certificate."},
				{Name: "bakType", Label: "Backup type", Type: "select", Options: []string{"FULL", "DIFF", "TLOG"}, Default: "FULL",
					VisibleWhen: bak, OptionLabels: map[string]string{"FULL": "Full", "DIFF": "Differential", "TLOG": "Transaction log"}},
				{Name: "noRecovery", Label: "Leave the database restoring (NORECOVERY)", Type: "checkbox", Default: "false", VisibleWhen: bak,
					Help: "To import a differential or transaction log backup on top of it next; not on an instance with point-in-time recovery."},
				{Name: "recoveryOnly", Label: "Only bring the database online (RECOVERY)", Type: "checkbox", Default: "false", VisibleWhen: bak,
					Help: "Recover a database an earlier import left restoring; the file is not read."},
				{Name: "striped", Label: "Striped import", Type: "checkbox", Default: "false", VisibleWhen: bak,
					Help: "The Cloud Storage file above is a folder holding one striped backup's files, and nothing else."},
				{Name: "encrypted", Label: "The backup is encrypted", Type: "checkbox", Default: "false", VisibleWhen: bak,
					Help: "A backup encrypted with a certificate: give the certificate and its private key."},
				{Name: "certPath", Label: "Certificate file", Type: "text", VisibleWhen: encrypted, Pattern: "^gs://[^\\/]+/.+$",
					Help: "gs://bucket/file.cer in this instance's Cloud Storage."},
				{Name: "pvkPath", Label: "Private key file", Type: "text", VisibleWhen: encrypted, Pattern: "^gs://[^\\/]+/.+$",
					Help: "gs://bucket/file.pvk in this instance's Cloud Storage."},
				{Name: "pvkPassword", Label: "Private key password", Type: "password", VisibleWhen: encrypted},
				{Name: "keepEncrypted", Label: "Keep the database encrypted", Type: "checkbox", Default: "false", VisibleWhen: encrypted,
					Help: "Keep the certificate on the instance and the database encrypted; otherwise the database is decrypted and the certificate isn't saved."}},
				tdeFields(false)...)},
	}
}

// sqlServerExport is the console's BAK or TDE export.
func sqlServerExport(x *sqladminapi.ExportContext, v map[string]string) {
	if x.FileType == "TDE" {
		x.Databases = nil
		x.TdeExportOptions = &sqladminapi.ExportContextTdeExportOptions{Name: strings.TrimSpace(v["tdeName"]),
			CertificatePath: x.Uri, PrivateKeyPath: strings.TrimSpace(v["privateKeyPath"]), PrivateKeyPassword: v["privateKeyPassword"]}
		return
	}
	o := &sqladminapi.ExportContextBakExportOptions{BakType: v["bakType"]}
	switch o.BakType {
	case "TLOG":
		o.ExportLogStartTime = strings.TrimSpace(v["exportLogStartTime"])
		o.ExportLogEndTime = strings.TrimSpace(v["exportLogEndTime"])
	case "DIFF":
	default:
		o.DifferentialBase = v["differentialBase"] == "true"
	}
	if o.BakType != "TLOG" && v["striped"] == "true" {
		o.Striped = true
		o.StripeCount, _ = strconv.ParseInt(strings.TrimSpace(v["stripeCount"]), 10, 64)
	}
	x.BakExportOptions = o
}

// sqlServerImport is the console's BAK or TDE import.
func sqlServerImport(x *sqladminapi.ImportContext, v map[string]string) {
	if x.FileType == "TDE" {
		x.Database = ""
		x.TdeImportOptions = &sqladminapi.ImportContextTdeImportOptions{Name: strings.TrimSpace(v["tdeName"]),
			CertificatePath: x.Uri, PrivateKeyPath: strings.TrimSpace(v["privateKeyPath"]), PrivateKeyPassword: v["privateKeyPassword"]}
		return
	}
	o := &sqladminapi.ImportContextBakImportOptions{BakType: v["bakType"],
		NoRecovery: v["noRecovery"] == "true", RecoveryOnly: v["recoveryOnly"] == "true", Striped: v["striped"] == "true"}
	if v["encrypted"] == "true" {
		o.EncryptionOptions = &sqladminapi.ImportContextBakImportOptionsEncryptionOptions{CertPath: strings.TrimSpace(v["certPath"]),
			PvkPath: strings.TrimSpace(v["pvkPath"]), PvkPassword: v["pvkPassword"], KeepEncrypted: v["keepEncrypted"] == "true"}
	}
	x.BakImportOptions = o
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
