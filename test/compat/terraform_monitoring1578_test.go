//go:build compat

package compat

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	monitoring "cloud.google.com/go/monitoring/apiv3/v2"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
)

// TestTerraformMonitoringServicesSLOsAndSnoozes (#1578, round 9): Cloud
// Monitoring's service monitoring through `cloudburrow terraform` with
// hashicorp/google (the pin): a custom service
// (google_monitoring_custom_service) with telemetry, a basic service
// (google_monitoring_service, a Cloud Run service's), a request-based SLO
// (good/total ratio) and a windows-based SLO (a good/bad metric filter) on
// the custom service (google_monitoring_slo), and a snooze of an alert
// policy (google_monitoring_snooze). The official client reads each; the
// plan is clean; display names, labels, goals and the snooze's end change
// in place; each imports with the provider's ignore lists; destroy removes
// the services and SLOs, and leaves the snooze, which Google keeps (the
// provider only forgets it, as snoozes cannot be deleted).
// covers: google.monitoring.v3.ServiceMonitoringService/CreateService, google.monitoring.v3.ServiceMonitoringService/GetService, google.monitoring.v3.ServiceMonitoringService/UpdateService, google.monitoring.v3.ServiceMonitoringService/DeleteService, google.monitoring.v3.ServiceMonitoringService/CreateServiceLevelObjective, google.monitoring.v3.ServiceMonitoringService/GetServiceLevelObjective, google.monitoring.v3.ServiceMonitoringService/UpdateServiceLevelObjective, google.monitoring.v3.ServiceMonitoringService/DeleteServiceLevelObjective, google.monitoring.v3.SnoozeService/CreateSnooze, google.monitoring.v3.SnoozeService/GetSnooze, google.monitoring.v3.SnoozeService/UpdateSnooze
func TestTerraformMonitoringServicesSLOsAndSnoozes(t *testing.T) {
	h := New(t)
	_ = monitoringClient(t, h) // skips without CLOUDBURROW_TEST_MONITORING
	// Its own deadline: h.Context()'s ran out over the Terraform phases.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	t.Cleanup(cancel)
	sc, err := monitoring.NewServiceMonitoringClient(ctx, monitoringOpts(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sc.Close() })
	snc, err := monitoring.NewSnoozeClient(ctx, monitoringOpts(h)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = snc.Close() })
	m := newTFModule(t)
	p := m.project
	id := tfID("tfslo", 14)
	start := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	end1, end2 := start.Add(time.Hour), start.Add(2*time.Hour)
	module := func(name, team string, goal float64, end time.Time) string {
		return fmt.Sprintf(`
resource "google_monitoring_custom_service" "c" {
  service_id   = "%[1]s-c"
  display_name = %[2]q
  telemetry {
    resource_name = "//container.googleapis.com/projects/%[6]s/locations/us-central1/clusters/checkout"
  }
  user_labels = {
    team = %[3]q
  }
}
resource "google_monitoring_service" "b" {
  service_id   = "%[1]s-b"
  display_name = %[2]q
  basic_service {
    service_type = "CLOUD_RUN"
    service_labels = {
      service_name = "checkout"
      location     = "us-central1"
    }
  }
  user_labels = {
    team = %[3]q
  }
}
resource "google_monitoring_slo" "req" {
  service             = google_monitoring_custom_service.c.service_id
  slo_id              = "%[1]s-req"
  display_name        = %[2]q
  goal                = %[4]g
  rolling_period_days = 28
  request_based_sli {
    good_total_ratio {
      good_service_filter  = "metric.type=\"serviceruntime.googleapis.com/api/request_count\" resource.type=\"consumed_api\" metric.labels.response_code_class=\"2xx\""
      total_service_filter = "metric.type=\"serviceruntime.googleapis.com/api/request_count\" resource.type=\"consumed_api\""
    }
  }
  user_labels = {
    team = %[3]q
  }
}
resource "google_monitoring_slo" "win" {
  service         = google_monitoring_custom_service.c.service_id
  slo_id          = "%[1]s-win"
  display_name    = "uptime windows"
  goal            = 0.95
  calendar_period = "FORTNIGHT"
  windows_based_sli {
    window_period          = "400s"
    good_bad_metric_filter = "metric.type=\"monitoring.googleapis.com/uptime_check/check_passed\" AND resource.type=\"uptime_url\""
  }
}
resource "google_monitoring_alert_policy" "a" {
  display_name = "%[1]s disk writes"
  combiner     = "OR"
  conditions {
    display_name = "writes"
    condition_threshold {
      filter     = "metric.type=\"compute.googleapis.com/instance/disk/write_bytes_count\" AND resource.type=\"gce_instance\""
      duration   = "60s"
      comparison = "COMPARISON_GT"
      aggregations {
        alignment_period   = "60s"
        per_series_aligner = "ALIGN_RATE"
      }
    }
  }
}
resource "google_monitoring_snooze" "s" {
  display_name = %[2]q
  interval {
    start_time = %[7]q
    end_time   = %[5]q
  }
  criteria {
    policies = [google_monitoring_alert_policy.a.name]
  }
}
output "snooze" { value = google_monitoring_snooze.s.name }
`, id, name, team, goal, end.Format(time.RFC3339), p, start.Format(time.RFC3339))
	}
	m.write(module("Checkout", "one", 0.999, end1))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	snooze := tfOutputString(m.tfOutputs(), "snooze")

	svcName := func(s string) string { return "projects/" + p + "/services/" + id + "-" + s }
	read := func(name, team string, goal float64, end time.Time) {
		t.Helper()
		c, err := sc.GetService(ctx, &monitoringpb.GetServiceRequest{Name: svcName("c")})
		if err != nil || c.GetDisplayName() != name || c.GetUserLabels()["team"] != team || c.GetCustom() == nil ||
			!strings.HasSuffix(c.GetTelemetry().GetResourceName(), "/clusters/checkout") {
			t.Errorf("custom service = %v, %v; want %q, team %s", c, err, name, team)
		}
		b, err := sc.GetService(ctx, &monitoringpb.GetServiceRequest{Name: svcName("b")})
		if err != nil || b.GetDisplayName() != name || b.GetBasicService().GetServiceType() != "CLOUD_RUN" ||
			b.GetBasicService().GetServiceLabels()["service_name"] != "checkout" || b.GetUserLabels()["team"] != team {
			t.Errorf("basic service = %v, %v", b, err)
		}
		r, err := sc.GetServiceLevelObjective(ctx, &monitoringpb.GetServiceLevelObjectiveRequest{Name: svcName("c") + "/serviceLevelObjectives/" + id + "-req"})
		if err != nil || r.GetDisplayName() != name || r.GetGoal() != goal || r.GetRollingPeriod().AsDuration() != 28*24*time.Hour ||
			r.GetServiceLevelIndicator().GetRequestBased().GetGoodTotalRatio().GetTotalServiceFilter() == "" || r.GetUserLabels()["team"] != team {
			t.Errorf("request-based SLO = %v, %v; want goal %g", r, err, goal)
		}
		w, err := sc.GetServiceLevelObjective(ctx, &monitoringpb.GetServiceLevelObjectiveRequest{Name: svcName("c") + "/serviceLevelObjectives/" + id + "-win"})
		if err != nil || w.GetCalendarPeriod().String() != "FORTNIGHT" || w.GetServiceLevelIndicator().GetWindowsBased().GetWindowPeriod().AsDuration() != 400*time.Second ||
			w.GetServiceLevelIndicator().GetWindowsBased().GetGoodBadMetricFilter() == "" {
			t.Errorf("windows-based SLO = %v, %v", w, err)
		}
		s, err := snc.GetSnooze(ctx, &monitoringpb.GetSnoozeRequest{Name: snooze})
		if err != nil || s.GetDisplayName() != name || !s.GetInterval().GetEndTime().AsTime().Equal(end) ||
			len(s.GetCriteria().GetPolicies()) != 1 || !strings.Contains(s.GetCriteria().GetPolicies()[0], "/alertPolicies/") {
			t.Errorf("snooze = %v, %v; want %q ending %s", s, err, name, end)
		}
	}
	read("Checkout", "one", 0.999, end1)
	m.planClean()

	m.write(module("Checkout API", "two", 0.99, end2))
	if out := m.must("apply", "-auto-approve", "-input=false", "-no-color"); !tfInPlaceOnly(out) {
		t.Errorf("the services', SLO's and snooze's change was not in place:\n%s", lastLines(out, 40))
	}
	read("Checkout API", "two", 0.99, end2)
	m.planClean()

	m.importVerify("google_monitoring_custom_service.c", svcName("c"))
	m.importVerify("google_monitoring_service.b", svcName("b"))
	m.importVerify("google_monitoring_slo.req", svcName("c")+"/serviceLevelObjectives/"+id+"-req", "service")
	m.importVerify("google_monitoring_slo.win", svcName("c")+"/serviceLevelObjectives/"+id+"-win", "service")
	m.importVerify("google_monitoring_snooze.s", snooze)
	m.apply()
	m.planClean()

	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
	for _, s := range []string{"c", "b"} {
		if _, err := sc.GetService(ctx, &monitoringpb.GetServiceRequest{Name: svcName(s)}); err == nil {
			t.Errorf("service %s is still there after destroy", svcName(s))
		}
	}
	if _, err := snc.GetSnooze(ctx, &monitoringpb.GetSnoozeRequest{Name: snooze}); err != nil {
		t.Errorf("the snooze after destroy: %v; Google keeps snoozes, the provider only forgets them", err)
	}
}
