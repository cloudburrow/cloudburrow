package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"

	"github.com/cloudburrow/cloudburrow/internal/console"
	sqladminapi "google.golang.org/api/sqladmin/v1"
)

// Database Center integration (#2566): DatabaseInstance's
// databaseCenterIntegrationEnabled and databaseCenterIntegration, on the
// Create instance page, Edit instance and the Overview's Configuration
// card. Google's Cloud SQL and Database Center pages give no console
// label or placement for them (UNVERIFIED, re-read 2026-12-13: the Admin
// API reference gives the fields, gcloud's flags are hidden, and Database
// Center's overview lists the engines only), so the checkbox is
// "Enable Database Center integration", beside Vertex AI's, another
// integration, in Flags; TestCloudSQLDatabaseCenterIntegration2566 holds it.

const sqlDBCenterField = "databaseCenterIntegrationEnabled"

// sqlDBCenter is an instance's Database Center settings as the Admin API
// answers them: read raw, as the Go client's bool cannot tell false from
// never set.
type sqlDBCenter struct {
	Enabled *bool  `json:"databaseCenterIntegrationEnabled"`
	State   string `json:"databaseCenterIntegration"`
}

// on is whether metadata goes to Database Center: the enum when it says
// ENABLED or DISABLED, else the boolean when set, else Cloud SQL's
// default, enabled ("When unspecified, Database Center integration is
// enabled by default"). The enum winning over the boolean is UNVERIFIED
// (re-read 2026-12-13): Google does not say which wins when they disagree.
func (c sqlDBCenter) on() bool {
	switch c.State {
	case "ENABLED":
		return true
	case "DISABLED":
		return false
	}
	return c.Enabled == nil || *c.Enabled
}

// dbCenterOf reads the instance's Database Center settings; an error
// leaves Cloud SQL's default.
func (p cloudSQLInstancesProvider) dbCenterOf(ctx context.Context, project, name string) sqlDBCenter {
	var c sqlDBCenter
	u := "http://" + p.endpoint + "/v1/projects/" + url.PathEscape(project) + "/instances/" + url.PathEscape(name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return c
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return c
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		_ = json.NewDecoder(resp.Body).Decode(&c)
	}
	return c
}

// sqlDBCenterLabel is the Overview's value.
func sqlDBCenterLabel(on bool) string {
	if on {
		return "Enabled"
	}
	return "Disabled"
}

// sqlDBCenterFormField is the checkbox, checked when on.
func sqlDBCenterFormField(section string, on bool) console.Field {
	d := "false"
	if on {
		d = "true"
	}
	return console.Field{Name: sqlDBCenterField, Label: "Enable Database Center integration", Type: "checkbox", Section: section, Default: d,
		Help: "databaseCenterIntegrationEnabled: whether the instance's metadata is sent to Database Center, Google's fleet view " +
			"(on by default). CloudBurrow serves no Database Center: the setting is recorded and reported, and nothing is sent."}
}

// sqlDBCenterCreate sets a create's databaseCenterIntegrationEnabled false
// when the box was cleared; checked leaves it unset, Cloud SQL's default.
func sqlDBCenterCreate(in *sqladminapi.DatabaseInstance, v map[string]string) {
	if s, ok := v[sqlDBCenterField]; ok && s != "true" {
		in.DatabaseCenterIntegrationEnabled = false
		in.ForceSendFields = append(in.ForceSendFields, "DatabaseCenterIntegrationEnabled")
	}
}

// sqlDBCenterEdit sets an edit's patch when the box changed: the boolean,
// and the enum too when the instance has one, so it does not contradict.
func sqlDBCenterEdit(in *sqladminapi.DatabaseInstance, cur sqlDBCenter, v map[string]string) {
	s, ok := v[sqlDBCenterField]
	if !ok {
		return
	}
	want := s == "true"
	if want == cur.on() {
		return
	}
	in.DatabaseCenterIntegrationEnabled = want
	in.ForceSendFields = append(in.ForceSendFields, "DatabaseCenterIntegrationEnabled")
	if cur.State == "ENABLED" || cur.State == "DISABLED" {
		in.DatabaseCenterIntegration = "DISABLED"
		if want {
			in.DatabaseCenterIntegration = "ENABLED"
		}
	}
}
