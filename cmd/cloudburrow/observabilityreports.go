package main

import (
	"context"

	"cloud.google.com/go/monitoring/dashboard/apiv1/dashboardpb"

	"github.com/cloudburrow/cloudburrow/internal/apierror"
	"github.com/cloudburrow/cloudburrow/internal/mailsink"
	"github.com/cloudburrow/cloudburrow/internal/service/logging"
)

// wireObservabilityReports connects the Observability API's reports
// (#2771), served on the Logging port, to the dashboards of this
// instance's Cloud Monitoring, which a report snapshots, and to the local
// mail sink, which send delivers the rendering to. Either is left unset
// when the instance does not run it, and the report methods say so.
func wireObservabilityReports(l *loggingService, m *monitoringService, sink *mailsink.Sink) {
	if l == nil {
		return
	}
	var h logging.ReportHooks
	if m != nil {
		h.Dashboard = func(ctx context.Context, name string) (*dashboardpb.Dashboard, error) {
			srv := m.API()
			if srv == nil {
				return nil, apierror.FailedPrecondition("Cloud Monitoring has not started")
			}
			return srv.GetDashboard(ctx, &dashboardpb.GetDashboardRequest{Name: name})
		}
	}
	if sink != nil && sink.Addr() != "" {
		h.Mail = func(ctx context.Context, to []string, subject, text string, att mailsink.Attachment) error {
			return sink.SendWithAttachment(ctx, logging.ReportMailSource, logging.ReportSender, to, subject, text, att)
		}
	}
	l.reports = h
}
