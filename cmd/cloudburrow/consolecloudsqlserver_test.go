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
	if f := fields("export")["fileType"]; len(f.Options) != 1 || f.Options[0] != "BAK" {
		t.Errorf("Export's formats %v, want BAK", f.Options)
	}
	if _, ok := fields("import")["noRecovery"]; !ok {
		t.Error("Import has no NORECOVERY")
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
