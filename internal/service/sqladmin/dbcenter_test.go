package sqladmin

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestSQLDatabaseCenterIntegration2566: databaseCenterIntegrationEnabled
// and databaseCenterIntegration are taken on insert and patch on every
// engine, answered as set (false and UNSPECIFIED included, as their
// BoolValue and optional enum keep presence), left out when never given,
// kept by a patch that does not name them, cleared by null, changed with
// no restart, and refused with 400 naming the field for a value of the
// wrong type or outside the enum.
func TestSQLDatabaseCenterIntegration2566(t *testing.T) {
	srv := NewServer("", newFake(), namedFake{fake: newFake(), name: "my", version: "MYSQL_8_0"})
	srv.EnableInstanceWrites(newFakeProv(), "")
	ts := serve(t, srv)
	base := ts.URL + "/v1/projects/proj/instances"

	insert := func(name, version, extra string) {
		t.Helper()
		body := `{"name":"` + name + `","databaseVersion":"` + version + `","settings":{"tier":"db-custom-1-3840"}` + extra + `}`
		if code, resp := call(t, "POST", base, body); code != 200 {
			t.Fatalf("insert %s%s = %d %s", name, extra, code, resp)
		}
	}
	want := func(what, name string, enabled any, state any) {
		t.Helper()
		in := getRunnable(t, base+"/"+name)
		if got, ok := in[dbCenterEnabledField]; enabled == nil && ok || enabled != nil && got != enabled {
			t.Errorf("%s: %s = %v (present %v), want %v", what, dbCenterEnabledField, got, ok, enabled)
		}
		if got, ok := in[dbCenterStateField]; state == nil && ok || state != nil && got != state {
			t.Errorf("%s: %s = %v (present %v), want %v", what, dbCenterStateField, got, ok, state)
		}
	}
	patch := func(name, body string) {
		t.Helper()
		code, resp := call(t, "PATCH", base+"/"+name, body)
		if code != 200 {
			t.Fatalf("patch %s %s = %d %s", name, body, code, resp)
		}
		var op map[string]any
		_ = json.Unmarshal([]byte(resp), &op)
		if op["status"] != "DONE" {
			t.Errorf("patch %s: operation %v, want DONE at once (no restart)", body, op["status"])
		}
	}

	// Never given: neither is answered.
	insert("dc-none", "POSTGRES_17", "")
	want("an instance never given them", "dc-none", nil, nil)

	// Every engine takes them; false and UNSPECIFIED are answered.
	insert("dc-pg", "POSTGRES_17", `,"databaseCenterIntegrationEnabled":true,"databaseCenterIntegration":"ENABLED"`)
	want("PostgreSQL created with true and ENABLED", "dc-pg", true, "ENABLED")
	insert("dc-my", "MYSQL_8_0", `,"databaseCenterIntegrationEnabled":false,"databaseCenterIntegration":"DISABLED"`)
	want("MySQL created with false and DISABLED", "dc-my", false, "DISABLED")
	insert("dc-un", "POSTGRES_16", `,"databaseCenterIntegration":"DATABASE_CENTER_INTEGRATION_UNSPECIFIED"`)
	want("created with UNSPECIFIED", "dc-un", nil, "DATABASE_CENTER_INTEGRATION_UNSPECIFIED")

	// A patch changes them with no restart; one that does not name them
	// keeps them; null clears.
	patch("dc-pg", `{"databaseCenterIntegrationEnabled":false}`)
	want("patched to false", "dc-pg", false, "ENABLED")
	patch("dc-pg", `{"settings":{"userLabels":{"a":"b"}}}`)
	want("after a patch naming neither", "dc-pg", false, "ENABLED")
	patch("dc-pg", `{"databaseCenterIntegration":"DISABLED"}`)
	want("patched to DISABLED", "dc-pg", false, "DISABLED")
	patch("dc-pg", `{"databaseCenterIntegration":null}`)
	want("after --clear-database-center-integration", "dc-pg", false, nil)
	patch("dc-none", `{"databaseCenterIntegrationEnabled":true}`)
	want("patched to true", "dc-none", true, nil)

	// Wrong values are 400, naming the field.
	for _, c := range []struct{ body, field string }{
		{`{"databaseCenterIntegrationEnabled":"yes"}`, "database_center_integration_enabled"},
		{`{"databaseCenterIntegrationEnabled":1}`, "database_center_integration_enabled"},
		{`{"databaseCenterIntegration":"ON"}`, "database_center_integration"},
		{`{"databaseCenterIntegration":true}`, "database_center_integration"},
	} {
		code, resp := call(t, "PATCH", base+"/dc-my", c.body)
		if code != 400 || !strings.Contains(resp, c.field) {
			t.Errorf("patch %s = %d %s; want 400 naming %s", c.body, code, resp, c.field)
		}
		code, resp = call(t, "POST", base, `{"name":"dc-bad","databaseVersion":"POSTGRES_17","settings":{"tier":"t"},`+c.body[1:])
		if code != 400 || !strings.Contains(resp, c.field) {
			t.Errorf("insert with %s = %d %s; want 400 naming %s", c.body, code, resp, c.field)
		}
	}
	want("after the refused patches", "dc-my", false, "DISABLED")
}

// The settings are kept with the instance's record, so a restart of the
// server keeps them.
func TestSQLDatabaseCenterIntegrationRecorded2566(t *testing.T) {
	on := true
	b, err := json.Marshal(Spec{Name: "x", DBCenterEnabled: &on, DBCenterState: "DISABLED"})
	if err != nil {
		t.Fatal(err)
	}
	var back Spec
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.DBCenterEnabled == nil || !*back.DBCenterEnabled || back.DBCenterState != "DISABLED" {
		t.Errorf("record %s read back as %v %q", b, back.DBCenterEnabled, back.DBCenterState)
	}
	off := false
	b, _ = json.Marshal(Spec{Name: "x", DBCenterEnabled: &off})
	back = Spec{}
	_ = json.Unmarshal(b, &back)
	if back.DBCenterEnabled == nil || *back.DBCenterEnabled {
		t.Errorf("a false setting was not kept: %s", b)
	}
}
