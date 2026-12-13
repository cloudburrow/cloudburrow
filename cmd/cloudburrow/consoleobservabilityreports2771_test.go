package main

import (
	"context"
	"strings"
	"testing"

	"cloud.google.com/go/monitoring/dashboard/apiv1/dashboardpb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/mailsink"
	"github.com/cloudburrow/cloudburrow/internal/service/logging"
)

// TestConsoleObservabilityReports2771: Dashboards' Reports tab creates a
// report of a dashboard, shows and edits it, Send now delivers the
// rendering to the local mail sink with the file attached, and Delete
// removes it.
func TestConsoleObservabilityReports2771(t *testing.T) {
	_, svc := loggingConsole(t)
	sink := mailsink.New()
	if err := sink.Listen("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sink.Close() })
	svc.admin.SetReportHooks(logging.ReportHooks{
		Dashboard: func(_ context.Context, name string) (*dashboardpb.Dashboard, error) {
			if name != "projects/proj-1/dashboards/ops" {
				return nil, apierror.NotFound("Requested entity was not found.")
			}
			return &dashboardpb.Dashboard{Name: name, DisplayName: "Ops", Layout: &dashboardpb.Dashboard_GridLayout{GridLayout: &dashboardpb.GridLayout{
				Widgets: []*dashboardpb.Widget{{Title: "Latency", Content: &dashboardpb.Widget_Text{Text: &dashboardpb.Text{Content: "p99 under 200 ms"}}}}}}}, nil
		},
		Mail: func(ctx context.Context, to []string, subject, text string, att mailsink.Attachment) error {
			return sink.SendWithAttachment(ctx, logging.ReportMailSource, logging.ReportSender, to, subject, text, att)
		},
	})
	ctx := context.Background()
	const project = "proj-1"
	p := monitoringReportsProvider{loggingAdminScreen{svc: svc}}
	if _, err := p.Create(ctx, project, map[string]string{"id": "weekly", "dashboard": "projects/proj-1/dashboards/missing"}); err == nil {
		t.Error("a report of a missing dashboard was created")
	}
	name, err := p.Create(ctx, project, map[string]string{"id": "weekly", "displayName": "Weekly", "dashboard": "projects/proj-1/dashboards/ops",
		"recipientEmails": "ops@example.com, lead@example.com", "reportType": "HTML", "timeWindow": "1d", "legendsIncluded": "true"})
	if err != nil || name != "projects/proj-1/locations/global/reports/weekly" {
		t.Fatalf("create = %q, %v", name, err)
	}
	l, err := p.List(ctx, project)
	if err != nil || len(l.Items) != 1 || l.Items[0].Fields["Format"] != "HTML" || l.Items[0].Fields["Time window"] != "1d" ||
		l.Items[0].Fields["Recipients"] != "ops@example.com, lead@example.com" || l.Items[0].Fields["Last sent"] != orDash("") {
		t.Fatalf("list = %+v, %v", l.Items, err)
	}
	d, err := p.Detail(ctx, project, strings.Split(name, "/"))
	if err != nil || d.Edit == nil || d.Unavailable != "" {
		t.Fatalf("detail = %+v, %v", d, err)
	}
	if err := p.Edit(ctx, project, strings.Split(name, "/"), map[string]string{"displayName": "Weekly ops", "dashboard": "projects/proj-1/dashboards/ops",
		"recipientEmails": "ops@example.com", "reportType": "PDF", "timeWindow": "7d"}); err != nil {
		t.Fatalf("edit: %v", err)
	}
	if acts := p.Actions(l.Items[0]); len(acts) != 1 || acts[0].Label != "Send now" {
		t.Errorf("actions = %+v", acts)
	}
	if err := p.Act(ctx, project, name, sendReportAction); err != nil {
		t.Fatalf("send now: %v", err)
	}
	msgs := sink.Messages()
	if len(msgs) != 1 || msgs[0].Source != "observability" || !strings.Contains(msgs[0].Subject, "Weekly ops") ||
		len(msgs[0].Attachments) != 1 || msgs[0].Attachments[0].Name != "weekly.pdf" || !strings.HasPrefix(string(msgs[0].Attachments[0].Data), "%PDF-") {
		t.Fatalf("mail = %+v", msgs)
	}
	if l, _ := p.List(ctx, project); l.Items[0].Fields["Last sent"] == orDash("") || l.Items[0].Fields["Format"] != "PDF" {
		t.Errorf("after send = %+v", l.Items[0].Fields)
	}
	if err := p.Delete(ctx, project, name); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if l, _ := p.List(ctx, project); len(l.Items) != 0 {
		t.Errorf("after delete = %+v", l.Items)
	}
}
