package main

// The Observability API's reports (#2771), as a Reports tab of Monitoring's
// Dashboards: a report renders a dashboard (snapshotted when the report is
// made) as PDF, PNG or HTML over a time window and is emailed to its
// recipients. The page lists the project's reports (Dashboard, Format,
// Recipients, Time window, Last sent); Create report picks a dashboard of
// the project; a report's page shows its settings with Edit report, Send
// now and Delete. Send now delivers the rendering to the local mail sink,
// which the Mail page shows with the file attached. Google's console
// layout for reports is UNVERIFIED (re-read 2026-12-13: no Google page
// documents a reports screen).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/logging"
)

type monitoringReportsProvider struct{ loggingAdminScreen }

func (monitoringReportsProvider) ID() string    { return "monitoring-reports" }
func (monitoringReportsProvider) Title() string { return "Reports" }

const monitoringReportsNote = "A report emails a rendering of a dashboard, as it was when the report was made, to its recipients. " +
	"Send now delivers it to this instance's local mail sink: open Mail to see it, with the file attached."

const sendReportAction = "send"

var reportWindows = []string{"1h", "6h", "1d", "7d", "14d", "30d"}

func reportWindowSeconds(v string) (string, error) {
	if v == "" {
		return "", nil
	}
	d, err := console.ParseAdvance(v)
	if err != nil {
		return "", err
	}
	return strconv.FormatInt(int64(d/time.Second), 10) + "s", nil
}

func reportWindowLabel(v string) string {
	if v == "" {
		return "7d (default)"
	}
	n, err := strconv.ParseInt(strings.TrimSuffix(v, "s"), 10, 64)
	if err != nil {
		return v
	}
	switch {
	case n%86400 == 0:
		return strconv.FormatInt(n/86400, 10) + "d"
	case n%3600 == 0:
		return strconv.FormatInt(n/3600, 10) + "h"
	}
	return v
}

func reportFormat(t string) string {
	if t == "" || t == "REPORT_TYPE_UNSPECIFIED" {
		return logging.ReportTypePDF
	}
	return t
}

func (p monitoringReportsProvider) own(project, name string) error {
	if !strings.HasPrefix(name, "projects/"+project+"/locations/") || !strings.Contains(name, "/reports/") {
		return fmt.Errorf("%s is not a report of project %s", name, project)
	}
	return nil
}

// callReports calls the reports JSON API in process; out, when not nil, is
// the report (an operation's response for a done operation).
func callReports(a *logging.Admin, method, path string, body any, out *logging.Report) error {
	var raw []byte
	if body != nil {
		var err error
		if raw, err = json.Marshal(body); err != nil {
			return err
		}
	}
	code, resp := a.CallObservability(method, path, raw)
	if code != http.StatusOK {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(resp, &e) == nil && e.Error.Message != "" {
			return errors.New(e.Error.Message)
		}
		return fmt.Errorf("HTTP %d", code)
	}
	if out == nil {
		return nil
	}
	var op struct {
		Done     bool            `json:"done"`
		Response json.RawMessage `json:"response"`
	}
	if json.Unmarshal(resp, &op) == nil && op.Done && op.Response != nil {
		resp = op.Response
	}
	var r struct {
		Type string `json:"@type"`
		logging.Report
	}
	if err := json.Unmarshal(resp, &r); err != nil {
		return err
	}
	*out = r.Report
	return nil
}

func reportsPath(project string) string {
	return "/v1/projects/" + url.PathEscape(project) + "/locations/global/reports"
}

func (p monitoringReportsProvider) List(_ context.Context, project string) (console.Listing, error) {
	out := console.Listing{Columns: []string{"Display name", "Dashboard", "Format", "Recipients", "Time window", "Last sent"}, NameColumn: "Report",
		Noun: "reports", Note: monitoringReportsNote}
	a, err := p.admin()
	if err != nil {
		return console.Listing{}, err
	}
	if project == "" {
		out.Prompt = "Reports are kept per project. Choose one in the toolbar."
		return out, nil
	}
	token := ""
	for {
		code, body := a.CallObservability(http.MethodGet, reportsPath(project)+"?pageSize=100&pageToken="+url.QueryEscape(token), nil)
		var resp struct {
			Reports       []logging.Report `json:"reports"`
			NextPageToken string           `json:"nextPageToken"`
		}
		if code != http.StatusOK || json.Unmarshal(body, &resp) != nil {
			return console.Listing{}, fmt.Errorf("listing reports: HTTP %d", code)
		}
		for _, r := range resp.Reports {
			out.Items = append(out.Items, console.Resource{Name: r.Name, Fields: map[string]string{
				"Display name": orDash(r.DisplayName), "Dashboard": dashboardOfReport(r.Dashboard), "Format": reportFormat(r.ReportType),
				"Recipients": orDash(strings.Join(r.RecipientEmails, ", ")), "Time window": reportWindowLabel(r.TimeWindow),
				"Last sent": orDash(r.LatestRunTime)}})
		}
		if token = resp.NextPageToken; token == "" {
			break
		}
	}
	out.Total, out.RowsOpenable = len(out.Items), true
	return out, nil
}

// dashboardOfReport is a report's dashboard's project-relative name.
func dashboardOfReport(full string) string {
	return strings.TrimPrefix(full, "//monitoring.googleapis.com/")
}

func (monitoringReportsProvider) CreateOnPage() bool   { return true }
func (monitoringReportsProvider) CreateLayout() string { return console.CreateLayoutPage }
func (monitoringReportsProvider) CreateSubmit() string { return "Create report" }

func reportFields(r logging.Report) []console.Field {
	window := reportWindowLabel(r.TimeWindow)
	if r.TimeWindow == "" {
		window = "7d"
	}
	return []console.Field{
		{Name: "displayName", Label: "Display name", Type: "text", Default: r.DisplayName, Help: "Up to 63 characters."},
		{Name: "description", Label: "Description", Type: "textarea", Default: r.Description},
		{Name: "dashboard", Label: "Dashboard", Type: "text", Required: true, Default: dashboardOfReport(r.Dashboard),
			Help: "projects/PROJECT/dashboards/DASHBOARD: the dashboard is copied when the report is saved, so later changes to it are not in the report."},
		{Name: "recipientEmails", Label: "Recipients", Type: "text", Default: strings.Join(r.RecipientEmails, ", "),
			Help: "Email addresses, separated by commas."},
		{Name: "reportType", Label: "Format", Type: "select", Default: reportFormat(r.ReportType),
			Options: []string{logging.ReportTypePDF, logging.ReportTypePNG, logging.ReportTypeHTML}},
		{Name: "timeWindow", Label: "Time window", Type: "select", Default: window, Options: reportWindows,
			Help: "The data shown ends when the report is sent."},
		{Name: "legendsIncluded", Label: "Include legends", Type: "checkbox", Default: strconv.FormatBool(r.RenderingOptions != nil && r.RenderingOptions.LegendsIncluded)},
		{Name: "collapsibleGroupsExpanded", Label: "Expand collapsible groups", Type: "checkbox",
			Default: strconv.FormatBool(r.RenderingOptions != nil && r.RenderingOptions.CollapsibleGroupsExpanded)},
	}
}

func (monitoringReportsProvider) CreateForm() (string, []console.Field) {
	fields := append([]console.Field{{Name: "id", Label: "Report ID", Type: "text", Required: true,
		Help: "Up to 63 characters: letters, digits and -._~%!$&'()*+,;=@"}}, reportFields(logging.Report{})...)
	return "Create report", fields
}

// reportBody is the report the form's values describe.
func reportBody(values map[string]string) (map[string]any, error) {
	dash := strings.TrimSpace(values["dashboard"])
	if dash != "" && !strings.HasPrefix(dash, "//") {
		dash = "//monitoring.googleapis.com/" + dash
	}
	var to []string
	for _, e := range strings.Split(values["recipientEmails"], ",") {
		if e = strings.TrimSpace(e); e != "" {
			to = append(to, e)
		}
	}
	window, err := reportWindowSeconds(strings.TrimSpace(values["timeWindow"]))
	if err != nil {
		return nil, err
	}
	return map[string]any{"displayName": values["displayName"], "description": values["description"], "dashboard": dash,
		"recipientEmails": to, "reportType": values["reportType"], "timeWindow": window,
		"renderingOptions": map[string]bool{"legendsIncluded": values["legendsIncluded"] == "true",
			"collapsibleGroupsExpanded": values["collapsibleGroupsExpanded"] == "true"}}, nil
}

func (p monitoringReportsProvider) Create(_ context.Context, project string, values map[string]string) (string, error) {
	a, err := p.admin()
	if err != nil {
		return "", err
	}
	if project == "" {
		return "", errors.New("choose a project before creating a report")
	}
	body, err := reportBody(values)
	if err != nil {
		return "", err
	}
	var r logging.Report
	if err := callReports(a, http.MethodPost, reportsPath(project)+"?reportId="+url.QueryEscape(strings.TrimSpace(values["id"])), body, &r); err != nil {
		return "", err
	}
	return r.Name, nil
}

func (p monitoringReportsProvider) Detail(_ context.Context, project string, path []string) (console.Detail, error) {
	name := strings.Join(path, "/")
	if err := p.own(project, name); err != nil {
		return console.Detail{Unavailable: err.Error()}, nil
	}
	a, err := p.admin()
	if err != nil {
		return console.Detail{}, err
	}
	var r logging.Report
	if err := callReports(a, http.MethodGet, "/v1/"+name, nil, &r); err != nil {
		return console.Detail{Unavailable: consoleErr(err)}, nil
	}
	yes := func(b bool) string {
		if b {
			return "Yes"
		}
		return "No"
	}
	ro := logging.RenderingOptions{}
	if r.RenderingOptions != nil {
		ro = *r.RenderingOptions
	}
	props := []console.Property{
		{Label: "Name", Value: r.Name}, {Label: "Display name", Value: orDash(r.DisplayName)},
		{Label: "Description", Value: orDash(r.Description)}, {Label: "Dashboard", Value: dashboardOfReport(r.Dashboard)},
		{Label: "Format", Value: reportFormat(r.ReportType)}, {Label: "Time window", Value: reportWindowLabel(r.TimeWindow)},
		{Label: "Recipients", Value: orDash(strings.Join(r.RecipientEmails, ", "))},
		{Label: "Include legends", Value: yes(ro.LegendsIncluded)}, {Label: "Expand collapsible groups", Value: yes(ro.CollapsibleGroupsExpanded)},
		{Label: "Scheduling job", Value: orDash(r.SchedulingJob)},
		{Label: "Created", Value: r.CreateTime}, {Label: "Updated", Value: r.UpdateTime}, {Label: "Last sent", Value: orDash(r.LatestRunTime)},
	}
	return console.Detail{Title: name, Sections: []console.Section{{ID: "overview", Label: "Details", Note: monitoringReportsNote,
		Groups: []console.PropertyGroup{{Heading: "Report", Properties: props}}}},
		Edit: &console.EditForm{Label: "Edit report", Submit: "Save", Fields: reportFields(r)}}, nil
}

func (p monitoringReportsProvider) Edit(_ context.Context, project string, path []string, values map[string]string) error {
	name := strings.Join(path, "/")
	if err := p.own(project, name); err != nil {
		return err
	}
	a, err := p.admin()
	if err != nil {
		return err
	}
	body, err := reportBody(values)
	if err != nil {
		return err
	}
	return callReports(a, http.MethodPatch, "/v1/"+name+"?updateMask=displayName,description,dashboard,recipientEmails,reportType,timeWindow,renderingOptions", body, nil)
}

func (p monitoringReportsProvider) Delete(_ context.Context, project, name string) error {
	if err := p.own(project, name); err != nil {
		return err
	}
	a, err := p.admin()
	if err != nil {
		return err
	}
	return callReports(a, http.MethodDelete, "/v1/"+name, nil, nil)
}

func (monitoringReportsProvider) Actions(console.Resource) []console.Action {
	return []console.Action{{ID: sendReportAction, Label: "Send now"}}
}

// Act performs Send now: the report is rendered and mailed to its
// recipients, through the local mail sink.
func (p monitoringReportsProvider) Act(_ context.Context, project, name, action string) error {
	if action != sendReportAction {
		return fmt.Errorf("unknown action %q", action)
	}
	if err := p.own(project, name); err != nil {
		return err
	}
	a, err := p.admin()
	if err != nil {
		return err
	}
	return callReports(a, http.MethodPost, "/v1/"+name+":send", map[string]string{}, nil)
}

var (
	_ console.Driller         = monitoringReportsProvider{}
	_ console.Actor           = monitoringReportsProvider{}
	_ console.Editor          = monitoringReportsProvider{}
	_ console.Deleter         = monitoringReportsProvider{}
	_ console.CreateSubmitter = monitoringReportsProvider{}
)
