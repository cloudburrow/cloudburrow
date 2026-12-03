package alloydb

import (
	"strings"
	"testing"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestSystemManagedFlags2311: shared_preload_libraries is system-managed
// ("Requests to set system-managed flags are rejected"), so it is not a
// supported flag and setting it is INVALID_ARGUMENT on every version;
// pg_prewarm.autoprewarm, which the extensions page says can't be
// configured, is not a flag either.
func TestSystemManagedFlags2311(t *testing.T) {
	if _, ok := flagByName("shared_preload_libraries"); ok {
		t.Error("shared_preload_libraries is a supported flag")
	}
	for _, v := range []alloydbpb.DatabaseVersion{alloydbpb.DatabaseVersion_POSTGRES_14, alloydbpb.DatabaseVersion_POSTGRES_18} {
		err := checkFlags(map[string]string{"shared_preload_libraries": "pg_prewarm"}, v)
		if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "system-managed") {
			t.Errorf("%s: shared_preload_libraries: %v, want INVALID_ARGUMENT, system-managed", v, err)
		}
		if err := checkFlags(map[string]string{"pg_prewarm.autoprewarm": "on"}, v); status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: pg_prewarm.autoprewarm: %v, want INVALID_ARGUMENT", v, err)
		}
	}
}

// TestAutoExplainFlags2311: the flags page's twelve auto_explain flags
// are supported on every version without a restart, within
// PostgreSQL's bounds, and alloydb.enable_auto_explain restarts (#2311
// round 5).
func TestAutoExplainFlags2311(t *testing.T) {
	names := []string{"log_analyze", "log_buffers", "log_format", "log_level", "log_min_duration", "log_nested_statements",
		"log_settings", "log_timing", "log_triggers", "log_verbose", "log_wal", "sample_rate"}
	for _, n := range names {
		f, ok := flagByName("auto_explain." + n)
		if !ok || f.restart || f.since != 0 {
			t.Errorf("auto_explain.%s: %+v %v", n, f, ok)
		}
	}
	if f, ok := flagByName("alloydb.enable_auto_explain"); !ok || !f.restart {
		t.Errorf("alloydb.enable_auto_explain: %+v %v", f, ok)
	}
	for _, v := range []alloydbpb.DatabaseVersion{alloydbpb.DatabaseVersion_POSTGRES_14, alloydbpb.DatabaseVersion_POSTGRES_18} {
		good := map[string]string{"alloydb.enable_auto_explain": "on", "auto_explain.log_min_duration": "0", "auto_explain.log_format": "text",
			"auto_explain.log_level": "notice", "auto_explain.sample_rate": "0.5", "auto_explain.log_analyze": "on", "auto_explain.log_wal": "off"}
		if err := checkFlags(good, v); err != nil {
			t.Errorf("%s: %v", v, err)
		}
		for k, bad := range map[string]string{"auto_explain.log_min_duration": "-2", "auto_explain.log_format": "csv",
			"auto_explain.log_level": "error", "auto_explain.sample_rate": "1.5", "auto_explain.log_parameter_max_length": "10"} {
			if err := checkFlags(map[string]string{k: bad}, v); status.Code(err) != codes.InvalidArgument {
				t.Errorf("%s: %s=%s: %v, want INVALID_ARGUMENT", v, k, bad, err)
			}
		}
	}
}
