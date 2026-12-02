package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/sqladmin"
	sqladminapi "google.golang.org/api/sqladmin/v1"
)

// A SQL Server instance's console actions (#1916): Export and Import
// offer BAK files with bakExportOptions and bakImportOptions, Create a
// clone offers databaseNames and the licence checkbox, Restore to a new
// instance the licence checkbox, and the acceptance header is sent only
// when it is checked.
func TestCloudSQLConsoleSQLServerActions(t *testing.T) {
	var got []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = append(got, r.URL.Path+" "+r.Header.Get(sqladmin.EULAHeader)+" "+string(b))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"name":"op","status":"DONE"}`)
	}))
	defer ts.Close()
	p := cloudSQLInstancesProvider{endpoint: strings.TrimPrefix(ts.URL, "http://")}

	acts := map[string]console.Action{}
	for _, a := range append(sqlServerBackupActions(p.backupActions([]string{"7"}, nil)), sqlServerTransferActions()...) {
		acts[a.ID] = a
	}
	fields := func(id string) map[string]console.Field {
		out := map[string]console.Field{}
		for _, f := range acts[id].Fields {
			out[f.Name] = f
		}
		return out
	}
	if f := fields("export")["fileType"]; strings.Join(f.Options, ",") != "BAK,TDE" {
		t.Errorf("Export's formats %v, want BAK and TDE", f.Options)
	}
	if f := fields("import")["pvkPassword"]; f.Type != "password" || f.VisibleWhen["encrypted"] != "true" {
		t.Errorf("Import's private key password %+v", f)
	}
	if _, ok := fields("import")["noRecovery"]; !ok {
		t.Error("Import has no NORECOVERY")
	}
	if f := fields("import")["fileType"]; strings.Join(f.Options, ",") != "BAK,SQL,TDE" {
		t.Errorf("Import's formats %v, want BAK, SQL and TDE", f.Options)
	}
	if f := fields("export")["bakType"]; strings.Join(f.Options, ",") != "FULL,DIFF,TLOG" {
		t.Errorf("Export's backup types %v", f.Options)
	}
	if f := fields("export")["exportLogStartTime"]; f.VisibleWhen["bakType"] != "TLOG" {
		t.Errorf("Export's start time %+v, want it on a transaction log export", f)
	}
	if f := fields("clone")["mssqlEula"]; f.Type != "checkbox" || len(f.Links) != 2 || f.Links[0].URL != sqladmin.MSSQLEULAURL {
		t.Errorf("Create a clone's licence checkbox %+v", f)
	}
	if _, ok := fields("clone")["databaseNames"]; !ok {
		t.Error("Create a clone has no Databases")
	}
	if f := fields("restore-backup")["mssqlEula"]; f.VisibleWhen["restoreTo"] != "new" {
		t.Errorf("Restore's licence checkbox %+v, want it on Restore to a new instance", f)
	}

	ctx := context.Background()
	path := []string{"ms"}
	for _, c := range []struct {
		action string
		v      map[string]string
		want   []string
	}{
		{"export", map[string]string{"uri": "gs://b/app.bak", "fileType": "BAK", "database": "app", "bakType": "FULL", "differentialBase": "true"},
			[]string{"/export  ", `"fileType":"BAK"`, `"bakExportOptions":{"bakType":"FULL","differentialBase":true}`, `"databases":["app"]`}},
		{"import", map[string]string{"uri": "gs://b/app.bak", "fileType": "BAK", "database": "copy", "bakType": "FULL", "noRecovery": "true"},
			[]string{"/import  ", `"bakImportOptions":{"bakType":"FULL","noRecovery":true}`, `"database":"copy"`}},
		{"clone", map[string]string{"destination": "c", "cloneFrom": "current", "databaseNames": "app, sales"},
			[]string{"/clone  ", `"databaseNames":["app","sales"]`}},
		{"clone", map[string]string{"destination": "c", "cloneFrom": "current", "mssqlEula": "true"}, []string{"/clone Y "}},
		{"restore-backup", map[string]string{"backup": "7", "restoreTo": "new", "newInstance": "n", "mssqlEula": "true"},
			[]string{"/instances/n/restoreBackup Y "}},
		{"export", map[string]string{"uri": "gs://b/logs", "fileType": "BAK", "database": "app", "bakType": "TLOG",
			"exportLogStartTime": "2026-11-28T10:00:00Z", "differentialBase": "true"},
			[]string{`"bakExportOptions":{"bakType":"TLOG","exportLogStartTime":"2026-11-28T10:00:00Z"}`}},
		{"import", map[string]string{"uri": "gs://b/f.sql", "fileType": "SQL", "database": "app"},
			[]string{"/import  ", `"fileType":"SQL"`, `"database":"app"`}},
		{"create-replica", map[string]string{"replica": "rep", "region": "europe-west1", "cascadable": "true", "mssqlEula": "true"},
			[]string{"/instances Y ", `"masterInstanceName":"ms"`, `"replicaConfiguration":{"cascadableReplica":true}`}},
		{"create-replica", map[string]string{"replica": "rep2"}, []string{"/instances  "}},
		{"export", map[string]string{"uri": "gs://b/set", "fileType": "BAK", "database": "app", "bakType": "FULL", "striped": "true", "stripeCount": "8"},
			[]string{`"bakExportOptions":{"bakType":"FULL","stripeCount":8,"striped":true}`}},
		{"export", map[string]string{"uri": "gs://b/c.cer", "fileType": "TDE", "database": "app", "tdeName": "gcloud_tde_user_c_1",
			"privateKeyPath": "gs://b/c.pvk", "privateKeyPassword": "pw"},
			[]string{`"fileType":"TDE"`, `"tdeExportOptions":{"certificatePath":"gs://b/c.cer","name":"gcloud_tde_user_c_1","privateKeyPassword":"pw","privateKeyPath":"gs://b/c.pvk"}`}},
		{"import", map[string]string{"uri": "gs://b/c.cer", "fileType": "TDE", "tdeName": "c", "privateKeyPath": "gs://b/c.pvk", "privateKeyPassword": "pw"},
			[]string{`"tdeImportOptions":{"certificatePath":"gs://b/c.cer","name":"c","privateKeyPassword":"pw","privateKeyPath":"gs://b/c.pvk"}`}},
		{"import", map[string]string{"uri": "gs://b/set", "fileType": "BAK", "database": "s", "bakType": "FULL", "striped": "true"},
			[]string{`"bakImportOptions":{"bakType":"FULL","striped":true}`}},
		{"import", map[string]string{"uri": "gs://b/e.bak", "fileType": "BAK", "database": "e", "bakType": "FULL", "encrypted": "true",
			"certPath": "gs://b/c.cer", "pvkPath": "gs://b/c.pvk", "pvkPassword": "pw", "keepEncrypted": "true"},
			[]string{`"encryptionOptions":{"certPath":"gs://b/c.cer","keepEncrypted":true,"pvkPassword":"pw","pvkPath":"gs://b/c.pvk"}`}},
	} {
		got = nil
		if err := p.ActAt(ctx, "proj", path, c.action, c.v); err != nil {
			t.Fatalf("%s: %v", c.action, err)
		}
		all := strings.Join(got, "\n")
		for _, w := range c.want {
			if !strings.Contains(all, w) {
				t.Errorf("%s sent %s; want %s", c.action, all, w)
			}
		}
	}
}

// Create read replica on SQL Server has the licence checkbox and
// Cascadable replica, and a replica offers it only when it is cascadable.
func TestCloudSQLConsoleSQLServerReplicaActions(t *testing.T) {
	has := func(acts []console.Action, id, field string) bool {
		for _, a := range acts {
			if a.ID != id {
				continue
			}
			if field == "" {
				return true
			}
			for _, f := range a.Fields {
				if f.Name == field {
					return true
				}
			}
		}
		return false
	}
	pri := &sqladminapi.DatabaseInstance{Name: "pri", DatabaseVersion: "SQLSERVER_2022_ENTERPRISE"}
	acts := sqlServerReplicaActions(pri, replicaActions(pri))
	if !has(acts, "create-replica", "mssqlEula") || !has(acts, "create-replica", "cascadable") {
		t.Errorf("a primary's Create read replica: %+v", acts)
	}
	rep := &sqladminapi.DatabaseInstance{Name: "rep", DatabaseVersion: "SQLSERVER_2022_ENTERPRISE", MasterInstanceName: "proj:pri",
		Settings: &sqladminapi.Settings{DatabaseReplicationEnabled: true}}
	acts = sqlServerReplicaActions(rep, replicaActions(rep))
	if has(acts, "create-replica", "") || !has(acts, "promote-replica", "") || !has(acts, "stop-replica", "") {
		t.Errorf("a replica that is not cascadable: %+v", acts)
	}
	rep.ReplicaConfiguration = &sqladminapi.ReplicaConfiguration{CascadableReplica: true}
	if acts = sqlServerReplicaActions(rep, replicaActions(rep)); !has(acts, "create-replica", "mssqlEula") {
		t.Errorf("a cascadable replica's actions: %+v", acts)
	}
}
