//go:build compat

package compat

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	dashboard "cloud.google.com/go/monitoring/dashboard/apiv1"
	"cloud.google.com/go/monitoring/dashboard/apiv1/dashboardpb"
	"google.golang.org/api/googleapi"
	observability "google.golang.org/api/observability/v1"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
)

// covers: observability.projects.locations.reports.create, observability.projects.locations.reports.get, observability.projects.locations.reports.list, observability.projects.locations.reports.patch, observability.projects.locations.reports.send, observability.projects.locations.reports.delete
//
// TestObservabilityReports2771 (#2771), through Google's generated
// Observability v1 JSON client (google.golang.org/api/observability/v1
// v0.317.0) on the Logging port, and the official Cloud Monitoring
// dashboards client: a report of a dashboard is created (a missing
// dashboard is NOT_FOUND, a missing reportId and an unknown type
// INVALID_ARGUMENT, a second create ALREADY_EXISTS), read, listed, patched
// (a stale etag ABORTED) and sent; the rendering, attached to an email to
// each recipient, is on the console's Mail page (the local mail sink), and
// is of the dashboard as it was when the report was made; a report with no
// recipients cannot be sent; and delete removes it.
func TestObservabilityReports2771(t *testing.T) {
	h := New(t)
	logging := h.Endpoint(EnvLogging)
	h.Endpoint(EnvMonitoring)
	console := consoleAddr(t, h)
	ctx := h.Context()
	svc, err := observability.NewService(ctx, option.WithEndpoint("http://"+logging+"/"), option.WithoutAuthentication())
	if err != nil {
		t.Fatalf("observability.NewService: %v", err)
	}
	dc, err := dashboard.NewDashboardsClient(ctx, monitoringOpts(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dc.Close() })
	project := h.Project()
	sfx := fmt.Sprintf("%d", time.Now().UnixNano()%1e9)
	d, err := dc.CreateDashboard(ctx, &dashboardpb.CreateDashboardRequest{Parent: "projects/" + project, Dashboard: &dashboardpb.Dashboard{
		DisplayName: "Checkout " + sfx,
		Layout: &dashboardpb.Dashboard_GridLayout{GridLayout: &dashboardpb.GridLayout{Columns: 2, Widgets: []*dashboardpb.Widget{
			{Title: "Requests", Content: &dashboardpb.Widget_XyChart{XyChart: &dashboardpb.XyChart{DataSets: []*dashboardpb.XyChart_DataSet{{
				TimeSeriesQuery: &dashboardpb.TimeSeriesQuery{Source: &dashboardpb.TimeSeriesQuery_TimeSeriesFilter{TimeSeriesFilter: &dashboardpb.TimeSeriesFilter{
					Filter: `metric.type = "serviceruntime.googleapis.com/api/request_count"`}}}}}}}},
			{Title: "Runbook", Content: &dashboardpb.Widget_Text{Text: &dashboardpb.Text{Content: "Page the checkout on-call " + sfx}}},
		}}}}})
	if err != nil {
		t.Fatalf("CreateDashboard: %v", err)
	}
	t.Cleanup(func() { _ = dc.DeleteDashboard(ctx, &dashboardpb.DeleteDashboardRequest{Name: d.GetName()}) })

	parent := "projects/" + project + "/locations/global"
	reports := svc.Projects.Locations.Reports
	to := "reports-" + sfx + "@example.com"
	in := &observability.Report{DisplayName: "Weekly checkout " + sfx, Description: "For the checkout team",
		Dashboard: "//monitoring.googleapis.com/" + d.GetName(), RecipientEmails: []string{to}, ReportType: "PDF", TimeWindow: "86400s",
		RenderingOptions: &observability.RenderingOptions{LegendsIncluded: true}}
	id := "weekly-" + sfx

	wantCode := func(what string, err error, want codes.Code) {
		t.Helper()
		if got := obsCode(err); got != want {
			t.Errorf("%s: %v (code %v), want %v", what, err, got, want)
		}
	}
	_, err = reports.Create(parent, in).Context(ctx).Do()
	wantCode("create without reportId", err, codes.InvalidArgument)
	missing := *in
	missing.Dashboard = "//monitoring.googleapis.com/projects/" + project + "/dashboards/missing-" + sfx
	_, err = reports.Create(parent, &missing).ReportId(id).Context(ctx).Do()
	wantCode("create of a missing dashboard", err, codes.NotFound)
	gif := *in
	gif.ReportType = "GIF"
	_, err = reports.Create(parent, &gif).ReportId(id).Context(ctx).Do()
	wantCode("create with reportType GIF", err, codes.InvalidArgument)

	op, err := reports.Create(parent, in).ReportId(id).Context(ctx).Do()
	if err != nil || !op.Done || op.Error != nil {
		t.Fatalf("create = %+v, %v", op, err)
	}
	var created observability.Report
	if err := json.Unmarshal(op.Response, &created); err != nil || created.Name != parent+"/reports/"+id || created.Etag == "" || created.CreateTime == "" {
		t.Fatalf("create response %s: %v", op.Response, err)
	}
	t.Cleanup(func() { _, _ = reports.Delete(parent + "/reports/" + id).Context(ctx).Do() })
	_, err = reports.Create(parent, in).ReportId(id).Context(ctx).Do()
	wantCode("a second create", err, codes.AlreadyExists)

	// The dashboard is snapshotted: renaming it now is not in the report.
	d.DisplayName = "Renamed " + sfx
	if _, err := dc.UpdateDashboard(ctx, &dashboardpb.UpdateDashboardRequest{Dashboard: d}); err != nil {
		t.Fatalf("UpdateDashboard: %v", err)
	}

	got, err := reports.Get(created.Name).Context(ctx).Do()
	if err != nil || got.DisplayName != in.DisplayName || got.Dashboard != in.Dashboard || got.ReportType != "PDF" || got.TimeWindow != "86400s" ||
		got.RenderingOptions == nil || !got.RenderingOptions.LegendsIncluded || len(got.RecipientEmails) != 1 || got.LatestRunTime != "" {
		t.Fatalf("get = %+v, %v", got, err)
	}
	_, err = reports.Get(parent + "/reports/missing-" + sfx).Context(ctx).Do()
	wantCode("get of a missing report", err, codes.NotFound)

	quiet := *in
	quiet.RecipientEmails = nil
	if _, err := reports.Create(parent, &quiet).ReportId(id + "-quiet").Context(ctx).Do(); err != nil {
		t.Fatalf("create without recipients: %v", err)
	}
	t.Cleanup(func() { _, _ = reports.Delete(parent + "/reports/" + id + "-quiet").Context(ctx).Do() })
	_, err = reports.Send(parent+"/reports/"+id+"-quiet", &observability.SendReportRequest{}).Context(ctx).Do()
	wantCode("send without recipients", err, codes.FailedPrecondition)

	var names []string
	pages := 0
	if err := reports.List(parent).PageSize(1).Pages(ctx, func(r *observability.ListReportsResponse) error {
		pages++
		for _, x := range r.Reports {
			names = append(names, x.Name)
		}
		return nil
	}); err != nil {
		t.Fatalf("list: %v", err)
	}
	if !slices.Contains(names, created.Name) || !slices.Contains(names, created.Name+"-quiet") || pages < 2 {
		t.Errorf("list = %v in %d pages", names, pages)
	}

	stale := &observability.Report{ReportType: "HTML", Etag: "stale"}
	_, err = reports.Patch(created.Name, stale).UpdateMask("reportType").Context(ctx).Do()
	wantCode("patch with a stale etag", err, codes.Aborted)
	op, err = reports.Patch(created.Name, &observability.Report{ReportType: "HTML", Etag: got.Etag, DisplayName: "Daily checkout " + sfx}).
		UpdateMask("reportType,displayName").Context(ctx).Do()
	var patched observability.Report
	if err != nil || !op.Done || json.Unmarshal(op.Response, &patched) != nil || patched.ReportType != "HTML" || patched.Etag == got.Etag ||
		patched.Description != in.Description {
		t.Fatalf("patch = %+v %s, %v", op, op.Response, err)
	}

	op, err = reports.Send(created.Name, &observability.SendReportRequest{}).Context(ctx).Do()
	if err != nil || !op.Done || op.Error != nil {
		t.Fatalf("send = %+v, %v", op, err)
	}
	if got, err := reports.Get(created.Name).Context(ctx).Do(); err != nil || got.LatestRunTime == "" {
		t.Errorf("latestRunTime after send = %+v, %v", got, err)
	}
	m := waitMailWith(t, console, to, "Daily checkout "+sfx, "Checkout "+sfx, 30*time.Second)
	code, body := consoleDo(t, console, http.MethodGet, "/api/mail/"+m.ID, "")
	var full struct {
		Source      string `json:"source"`
		Attachments []struct {
			Name, ContentType, Href string
		} `json:"attachments"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &full) != nil || full.Source != "observability" || len(full.Attachments) != 1 ||
		full.Attachments[0].Name != id+".html" || !strings.HasPrefix(full.Attachments[0].ContentType, "text/html") {
		t.Fatalf("mail %d: %s", code, body)
	}
	code, page := consoleDo(t, console, http.MethodGet, full.Attachments[0].Href, "")
	if code != http.StatusOK {
		t.Fatalf("attachment = %d", code)
	}
	for _, want := range []string{"Daily checkout " + sfx, "Requests", "request_count", "Page the checkout on-call " + sfx, "Checkout " + sfx} {
		if !strings.Contains(page, want) {
			t.Errorf("the rendering lacks %q", want)
		}
	}
	if strings.Contains(page, "Renamed "+sfx) {
		t.Error("the rendering is of the dashboard as changed after the report was made")
	}

	op, err = reports.Delete(created.Name).Context(ctx).Do()
	if err != nil || !op.Done {
		t.Fatalf("delete = %+v, %v", op, err)
	}
	_, err = reports.Get(created.Name).Context(ctx).Do()
	var ge *googleapi.Error
	if !errors.As(err, &ge) || ge.Code != http.StatusNotFound {
		t.Errorf("get after delete: %v", err)
	}
}
