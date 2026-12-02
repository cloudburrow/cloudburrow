package alloydb

import (
	"testing"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The columnar engine's, the index advisor's and ScaNN's flags (#2317
// round 3): their restarts, bounds and schedule values.
func TestGoogleExtensionFlags2317(t *testing.T) {
	pg := alloydbpb.DatabaseVersion_POSTGRES_16
	for name, restart := range map[string]bool{
		"google_columnar_engine.enable_iceberg_reads": true, "google_columnar_engine.enable_virtual_columns_scan": false,
		"google_db_advisor.enable_auto_advisor": false, "google_db_advisor.auto_advisor_schedule": false,
		"scann.enable_preview_features": true, "scann.enable_index_maintenance": true, "scann.max_background_workers": true,
		"scann.maintenance_background_naptime_s": true, "scann.enable_index_with_insufficient_data": false,
		"scann.max_allowed_num_levels": false, "google_job_scheduler.maintenance_cpu_percentage": false,
	} {
		f, ok := flagByName(name)
		if !ok {
			t.Errorf("%s is not supported", name)
			continue
		}
		if f.restart != restart {
			t.Errorf("%s restarts = %v, want %v", name, f.restart, restart)
		}
	}
	for name, v := range map[string]string{
		"google_db_advisor.auto_advisor_schedule": "EVERY 12 HOURS", "google_columnar_engine.auto_columnarization_schedule": "'EVERY 2 DAYS'",
		"scann.max_allowed_num_levels": "3", "google_db_advisor.enable_vector_index_advisor": "off", "google_db_advisor.auto_advisor_max_time_in_seconds_per_day": "60",
	} {
		if err := checkFlags(map[string]string{name: v}, pg); err != nil {
			t.Errorf("%s=%s: %v", name, v, err)
		}
	}
	for name, v := range map[string]string{
		"google_db_advisor.auto_advisor_schedule": "EVERY 0 HOURS", "google_columnar_engine.auto_columnarization_schedule": "EVERY 5 MINUTES",
		"scann.max_allowed_num_levels": "4", "google_columnar_engine.refresh_threshold_percentage": "0", "scann.made_up": "on",
	} {
		if err := checkFlags(map[string]string{name: v}, pg); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s=%s: %v, want INVALID_ARGUMENT", name, v, err)
		}
	}
}

// vector_assist.enabled (#2317 round 4): no restart, PostgreSQL 17 and
// later, as vector_assist is.
func TestVectorAssistFlag2317(t *testing.T) {
	f, ok := flagByName("vector_assist.enabled")
	if !ok || f.restart {
		t.Fatalf("vector_assist.enabled: %v, restart %v", ok, f.restart)
	}
	for _, pg := range []alloydbpb.DatabaseVersion{alloydbpb.DatabaseVersion_POSTGRES_17, alloydbpb.DatabaseVersion_POSTGRES_18} {
		if err := checkFlags(map[string]string{"vector_assist.enabled": "off"}, pg); err != nil {
			t.Errorf("%s: %v", pg, err)
		}
	}
	if err := checkFlags(map[string]string{"vector_assist.enabled": "off"}, alloydbpb.DatabaseVersion_POSTGRES_16); status.Code(err) != codes.InvalidArgument {
		t.Errorf("POSTGRES_16: %v, want INVALID_ARGUMENT", err)
	}
	if err := checkFlags(map[string]string{"vector_assist.enabled": "maybe"}, alloydbpb.DatabaseVersion_POSTGRES_17); status.Code(err) != codes.InvalidArgument {
		t.Errorf("maybe: %v, want INVALID_ARGUMENT", err)
	}
}
