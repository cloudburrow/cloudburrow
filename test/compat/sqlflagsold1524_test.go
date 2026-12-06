//go:build compat

package compat

import (
	"strings"
	"testing"
)

// TestSQLAdminFlagsOldPostgreSQL1524 (#1524 round 5): flags.list for
// PostgreSQL 9.6 to 12 answers Google's flag table for those versions (its
// notes, and the server parameters each version has), through the official
// Go client and gcloud sql flags list.
// covers: sql.flags.list
func TestSQLAdminFlagsOldPostgreSQL1524(t *testing.T) {
	h := New(t)
	svc := sqlAdminService(t, h)
	for _, c := range []struct {
		version  string
		count    int
		has, not []string
	}{
		{"POSTGRES_9_6", 175, []string{"replacement_sort_tuples", "min_parallel_relation_size", "pgaudit.log", "max_connections"},
			[]string{"cron.database_name", "max_parallel_workers", "plan_cache_mode", "hash_mem_multiplier"}},
		{"POSTGRES_10", 186, []string{"cron.database_name", "max_parallel_workers"}, []string{"replacement_sort_tuples", "enable_parallel_hash"}},
		{"POSTGRES_11", 193, []string{"enable_parallel_hash", "max_parallel_maintenance_workers"},
			[]string{"plan_cache_mode", "cloudsql.enable_google_ml_integration", "google_ml_integration.enable_model_support"}},
		// 198: PostgreSQL 12 also takes the Vertex AI integration's two
		// flags (#2420), cloudsql.enable_google_ml_integration and
		// google_ml_integration.enable_model_support: the integration is
		// for "a Cloud SQL for PostgreSQL database, version 12 and later"
		// (https://docs.cloud.google.com/sql/docs/postgres/integrate-cloud-sql-with-vertex-ai).
		{"POSTGRES_12", 198, []string{"plan_cache_mode", "ssl_min_protocol_version", "auto_explain.log_level",
			"cloudsql.enable_google_ml_integration", "google_ml_integration.enable_model_support"},
			[]string{"logical_decoding_work_mem", "pg_stat_statements.track_planning"}},
	} {
		list, err := svc.Flags.List().DatabaseVersion(c.version).Do()
		if err != nil {
			t.Fatalf("flags.list %s: %v", c.version, err)
		}
		names := map[string]bool{}
		for _, f := range list.Items {
			if len(f.AppliesTo) != 1 || f.AppliesTo[0] != c.version {
				t.Fatalf("flags.list for %s returned %s applying to %v", c.version, f.Name, f.AppliesTo)
			}
			names[f.Name] = true
			if f.Name == "replacement_sort_tuples" && (f.Type != "INTEGER" || f.MaxValue != 2147483647) {
				t.Errorf("replacement_sort_tuples: %+v", f)
			}
		}
		if len(list.Items) != c.count {
			t.Errorf("flags.list %s: %d flags, want %d", c.version, len(list.Items), c.count)
		}
		for _, n := range c.has {
			if !names[n] {
				t.Errorf("flags.list %s has no %s", c.version, n)
			}
		}
		for _, n := range c.not {
			if names[n] {
				t.Errorf("flags.list %s lists %s", c.version, n)
			}
		}
	}
	g := newGcloudSession(t, h)
	out := g.must("sql", "flags", "list", "--database-version=POSTGRES_9_6", "--format=value(name)")
	if !strings.Contains(out, "replacement_sort_tuples") || strings.Contains(out, "plan_cache_mode") {
		t.Errorf("gcloud sql flags list --database-version=POSTGRES_9_6: %s", out)
	}
	out = g.must("sql", "flags", "list", "--database-version=POSTGRES_12", "--format=value(name)")
	if !strings.Contains(out, "plan_cache_mode") || strings.Contains(out, "replacement_sort_tuples") {
		t.Errorf("gcloud sql flags list --database-version=POSTGRES_12: %s", out)
	}
}
