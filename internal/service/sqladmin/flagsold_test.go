package sqladmin

import "testing"

func flagNames(t *testing.T, version string) map[string]map[string]any {
	t.Helper()
	got, err := listFlags(version)
	if err != nil {
		t.Fatalf("flags.list %s: %v", version, err)
	}
	out := map[string]map[string]any{}
	for _, it := range got.(map[string]any)["items"].([]any) {
		m := it.(map[string]any)
		out[m["name"].(string)] = m
	}
	return out
}

// TestFlagsListOldPostgreSQL1524 checks flags.list for PostgreSQL 9.6 to 12
// against Google's notes and the versions' own server parameters.
func TestFlagsListOldPostgreSQL1524(t *testing.T) {
	cases := []struct {
		version  string
		count    int
		has, not []string
	}{
		{"POSTGRES_9_6", 175, []string{"min_parallel_relation_size", "replacement_sort_tuples", "pgaudit.log", "anon.algorithm", "autovacuum", "auto_explain.sample_rate"},
			[]string{"cron.database_name", "cloudsql.enable_pg_cron", "max_parallel_workers", "enable_parallel_hash", "plan_cache_mode", "hash_mem_multiplier", "auto_explain.log_level", "pg_stat_statements.track_planning"}},
		{"POSTGRES_10", 186, []string{"cron.database_name", "cloudsql.enable_pg_cron", "max_parallel_workers", "max_logical_replication_workers", "enable_gathermerge"},
			[]string{"min_parallel_relation_size", "replacement_sort_tuples", "enable_parallel_hash", "max_parallel_maintenance_workers", "cloudsql.enable_pg_squeeze"}},
		{"POSTGRES_11", 193, []string{"enable_parallel_hash", "max_parallel_maintenance_workers", "cloudsql.enable_pg_squeeze"},
			[]string{"plan_cache_mode", "ssl_min_protocol_version", "auto_explain.log_settings", "google_ml_integration.enable_model_support", "cloudsql.enable_google_ml_integration"}},
		{"POSTGRES_12", 198, []string{"plan_cache_mode", "ssl_min_protocol_version", "auto_explain.log_level"},
			[]string{"auto_explain.log_wal", "logical_decoding_work_mem", "max_slot_wal_keep_size", "log_parameter_max_length", "pg_stat_statements.track_planning"}},
	}
	for _, c := range cases {
		got := flagNames(t, c.version)
		if len(got) != c.count {
			t.Errorf("%s: %d flags, want %d", c.version, len(got), c.count)
		}
		for _, n := range c.has {
			if got[n] == nil {
				t.Errorf("%s: no %s", c.version, n)
			} else if a := got[n]["appliesTo"].([]string); len(a) != 1 || a[0] != c.version {
				t.Errorf("%s: %s appliesTo %v", c.version, n, a)
			}
		}
		for _, n := range c.not {
			if got[n] != nil {
				t.Errorf("%s: %s listed", c.version, n)
			}
		}
	}
	// The unfiltered list names the old versions first, ascending.
	all := flagNames(t, "")
	if a := all["autovacuum"]["appliesTo"].([]string); len(a) < 5 || a[0] != "POSTGRES_9_6" || a[3] != "POSTGRES_12" || a[4] != "POSTGRES_13" {
		t.Errorf("autovacuum appliesTo %v", a)
	}
	if a := all["max_parallel_workers"]["appliesTo"].([]string); a[0] != "POSTGRES_10" {
		t.Errorf("max_parallel_workers appliesTo %v", a)
	}
	if a := all["replacement_sort_tuples"]["appliesTo"].([]string); len(a) != 1 || a[0] != "POSTGRES_9_6" {
		t.Errorf("replacement_sort_tuples appliesTo %v", a)
	}
	// 13's 206, with #2420's two Vertex AI integration flags (12 and
	// later).
	if n := len(flagNames(t, "POSTGRES_13")); n != 208 {
		t.Errorf("POSTGRES_13: %d flags, want 208", n)
	}
}
