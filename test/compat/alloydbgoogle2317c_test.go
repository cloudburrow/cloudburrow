//go:build compat

package compat

// #2317's third round: ScaNN's automatic maintenance and deferred index
// creation (maintain-vector-indexes), the columnar engine's EXPLAIN
// (COLUMNAR_ENGINE), g_columnar_stat_statements, virtual columns for
// expressions (16 and later) and g_columnar_schedules' scheduled jobs,
// and the index advisor's ScaNN recommendations and scheduled analysis.
// alloyDBExtensionsPrimary sets scann.enable_preview_features and a
// 5-second scann.maintenance_background_naptime_s.

import (
	"context"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"github.com/jackc/pgx/v5"
)

// alloyDBEventually polls q on pg until it answers want, for up to d.
func alloyDBEventually(ctx context.Context, t *testing.T, pg *pgx.Conn, q, want string, d time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		got := alloyDBScalar(ctx, t, pg, q)
		if got == want || time.Now().After(deadline) {
			return got
		}
		time.Sleep(time.Second)
	}
}

// alloyDBExplain answers sql's plan's lines.
func alloyDBExplain(ctx context.Context, t *testing.T, pg *pgx.Conn, sql string) string {
	t.Helper()
	rows, err := pg.Query(ctx, sql)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return strings.Join(lines, "\n")
}

// alloyDBCheckScaNNMaintenance: an index on an empty table made with
// automatic maintenance, which the background worker builds once the
// table has rows, and a MANUAL index split as its table grows.
func alloyDBCheckScaNNMaintenance(ctx context.Context, t *testing.T, pg *pgx.Conn) {
	alloyDBExec(ctx, t, pg, "CREATE TABLE later (id int, embedding vector(3))",
		"CREATE INDEX later_auto ON later USING scann (embedding l2)",
		"CREATE INDEX later_manual ON later USING scann (embedding l2) WITH (mode = 'MANUAL', num_leaves = 10, auto_maintenance = on)")
	if e := alloyDBExecErr(ctx, pg, "CREATE INDEX later_plain ON later USING scann (embedding l2) WITH (mode = 'MANUAL', num_leaves = 10)"); !strings.Contains(e, `with empty table "later"`) {
		t.Errorf("a MANUAL index without auto_maintenance on an empty table: %s", e)
	}
	alloyDBExec(ctx, t, pg, "INSERT INTO later SELECT i, ARRAY[(i % 97) / 97.0, (i % 89) / 89.0, (i % 83) / 83.0]::vector FROM generate_series(1, 12000) i",
		"ANALYZE later")
	q := "SELECT string_agg(indexrelname || ' ' || (partitioncount > 1)::text, ', ' ORDER BY indexrelname) FROM pg_stat_ann_indexes WHERE relid = 'later'::regclass"
	if got := alloyDBEventually(ctx, t, pg, q, "later_auto true, later_manual true", 90*time.Second); got != "later_auto true, later_manual true" {
		t.Errorf("the deferred indexes after 12000 rows: %s", got)
	}
	alloyDBExec(ctx, t, pg, "SET scann.num_leaves_to_search = 1000")
	if s := alloyDBScalar(ctx, t, pg, "SELECT (embedding <-> (SELECT embedding FROM later WHERE id = 77))::text FROM later ORDER BY embedding <-> (SELECT embedding FROM later WHERE id = 77) LIMIT 1"); s != "0" {
		t.Errorf("the nearest neighbour of row 77 is at %s, want 0", s)
	}
	alloyDBExec(ctx, t, pg, "RESET scann.num_leaves_to_search")
}

// alloyDBCheckColumnar3: EXPLAIN (COLUMNAR_ENGINE)'s Columnar Check and
// bytes, g_columnar_stat_statements, virtual columns and the schedules.
func alloyDBCheckColumnar3(ctx context.Context, t *testing.T, pg *pgx.Conn, version alloydbpb.DatabaseVersion) {
	alloyDBExec(ctx, t, pg, "CREATE EXTENSION IF NOT EXISTS pg_stat_statements",
		"CREATE TABLE small_t (col1 int)", "INSERT INTO small_t SELECT generate_series(1, 100)",
		"CREATE TABLE counter_table (c1 int, c2 int, c3 text)",
		"INSERT INTO counter_table SELECT i, i, 'r' || i FROM generate_series(1, 80000) i", "ANALYZE small_t, counter_table")
	if p := alloyDBExplain(ctx, t, pg, "EXPLAIN (COLUMNAR_ENGINE, COSTS OFF) SELECT * FROM small_t WHERE col1 > 10000"); !strings.Contains(p, "Columnar Check: table is too small") {
		t.Errorf("a small table's Columnar Check:\n%s", p)
	}
	alloyDBExec(ctx, t, pg, "SELECT google_columnar_engine_add(relation => 'goog.counter_table', columns => 'c1,c2')")
	if p := alloyDBExplain(ctx, t, pg, "EXPLAIN (COLUMNAR_ENGINE, COSTS OFF) SELECT c3 FROM counter_table WHERE c2 > 0"); !strings.Contains(p, `Columnar Check: column "c3" is not in the CE store`) {
		t.Errorf("a column not in the store's Columnar Check:\n%s", p)
	}
	p := alloyDBExplain(ctx, t, pg, "EXPLAIN (ANALYZE, COLUMNAR_ENGINE, COSTS OFF, TIMING OFF, SUMMARY OFF, VERBOSE) SELECT SUM(c1) FROM counter_table WHERE c2 > 0 and c2 < 80000")
	for _, w := range []string{"Custom Scan (columnar scan) on goog.counter_table", "Rows Removed by Columnar Filter: 1", "Bytes fetched from storage cache: ",
		"Seq Scan on goog.counter_table (never executed)"} {
		if !strings.Contains(p, w) {
			t.Errorf("EXPLAIN (ANALYZE, COLUMNAR_ENGINE) has no %q:\n%s", w, p)
		}
	}
	if strings.Contains(p, "Columnar Check") {
		t.Errorf("a columnar scan has a Columnar Check:\n%s", p)
	}
	if p := alloyDBExplain(ctx, t, pg, "EXPLAIN (COSTS OFF) SELECT * FROM small_t"); strings.Contains(p, "Columnar Check") {
		t.Errorf("EXPLAIN without COLUMNAR_ENGINE has a Columnar Check:\n%s", p)
	}
	for i := 0; i < 2; i++ {
		alloyDBScalar(ctx, t, pg, "SELECT sum(c1)::text FROM counter_table WHERE c2 < 40000")
	}
	if s := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM g_columnar_stat_statements WHERE page_read > 0 AND columnar_unit_read > 0 AND rows_filtered >= 40000 AND db_id = (SELECT oid FROM pg_database WHERE datname = current_database())"); s == "0" {
		t.Errorf("g_columnar_stat_statements has no row for the columnar scans: %s", alloyDBScalar(ctx, t, pg, "SELECT coalesce(string_agg(g::text, ' | '), 'none') FROM g_columnar_stat_statements g"))
	}

	// Virtual columns for expressions (add-frequent-expressions): 16 and later.
	alloyDBExec(ctx, t, pg, "CREATE TABLE users (id int, username text, profile jsonb)",
		"INSERT INTO users SELECT i, 'user' || i, jsonb_build_object('name', 'User ' || i, 'email', 'user' || i || '@example.com', 'active', i % 2 = 0) FROM generate_series(1, 20000) i",
		"ANALYZE users")
	add := `SELECT google_columnar_engine_add(relation => 'goog.users', columns => 'username', expressions => '"profile ->> ''email''"')`
	if version < alloydbpb.DatabaseVersion_POSTGRES_16 {
		if e := alloyDBExecErr(ctx, pg, add); !strings.Contains(e, "PostgreSQL 16") {
			t.Errorf("an expression on %s: %s", version, e)
		}
	} else {
		alloyDBExec(ctx, t, pg, add)
		if s := alloyDBScalar(ctx, t, pg, "SELECT category || ' ' || database_name || ' ' || schemas::text || ' ' || relations::text || ' ' || description || ' ' || column_data_type || ' ' || status FROM g_columnar_virtual_columns"); s != "expression postgres {goog} {users} profile->>'email' text Usable" {
			t.Errorf("g_columnar_virtual_columns: %s", s)
		}
		q := "EXPLAIN (COLUMNAR_ENGINE, COSTS OFF) SELECT username FROM users WHERE profile->>'email' = 'user50000@example.com'"
		alloyDBExec(ctx, t, pg, "SET google_columnar_engine.enable_virtual_columns_scan = off")
		if p := alloyDBExplain(ctx, t, pg, q); !strings.Contains(p, `Columnar Check: column "profile" is not in the CE store`) {
			t.Errorf("the expression without virtual column scans:\n%s", p)
		}
		alloyDBExec(ctx, t, pg, "SET google_columnar_engine.enable_virtual_columns_scan = on")
		if p := alloyDBExplain(ctx, t, pg, q); !strings.Contains(p, "Custom Scan (columnar scan) on users") {
			t.Errorf("the expression with virtual column scans:\n%s", p)
		}
		if s := alloyDBScalar(ctx, t, pg, "SELECT username FROM users WHERE profile->>'email' = 'user5000@example.com'"); s != "user5000" {
			t.Errorf("the virtual column's query answered %s", s)
		}
		if s := alloyDBScalar(ctx, t, pg, "SELECT (num_times_accessed >= 1 AND last_accessed_time IS NOT NULL)::text FROM g_columnar_virtual_columns"); s != "true" {
			t.Errorf("g_columnar_virtual_columns' accesses: %s", s)
		}
		if e := alloyDBExecErr(ctx, pg, `SELECT google_columnar_engine_add(relation => 'goog.users', expressions => '"id + 1"')`); !strings.Contains(e, "unsupported expression") {
			t.Errorf("an arithmetic expression: %s", e)
		}
		alloyDBExec(ctx, t, pg, `SELECT google_columnar_engine_drop(relation => 'goog.users', expressions => '"profile ->> ''email''"')`,
			"RESET google_columnar_engine.enable_virtual_columns_scan")
		if s := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM g_columnar_virtual_columns"); s != "0" {
			t.Errorf("g_columnar_virtual_columns after google_columnar_engine_drop: %s rows", s)
		}
	}

	// g_columnar_schedules: auto-columnarization every hour by default,
	// run now rather than in an hour.
	if s := alloyDBScalar(ctx, t, pg, "SELECT string_agg(schedule_name || ' ' || schedule, ', ' ORDER BY schedule_name) FROM g_columnar_schedules"); s != "AUTO_COLUMNARIZATION EVERY 1 HOURS, INDEX_ADVISOR EVERY 24 HOURS" {
		t.Errorf("g_columnar_schedules: %s", s)
	}
	alloyDBExec(ctx, t, pg, "SELECT google_columnar_engine_internal.run_schedule('AUTO_COLUMNARIZATION')")
	q := "SELECT run_count::text || ' ' || last_run_status FROM g_columnar_schedules WHERE schedule_name = 'AUTO_COLUMNARIZATION'"
	if got := alloyDBEventually(ctx, t, pg, q, "1 SUCCESS", time.Minute); got != "1 SUCCESS" {
		t.Errorf("the scheduled auto-columnarization: %s", got)
	}
	if s := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM g_columnar_recommended_columns WHERE relation_name = 'counter_table'"); s == "0" {
		t.Error("the scheduled auto-columnarization recommended no counter_table column")
	}
	// The later subtests' plans are the heap's.
	alloyDBExec(ctx, t, pg, "SELECT google_columnar_engine_reset_recommendation(drop_columns => true)",
		"SELECT google_columnar_engine_drop(relation => 'goog.counter_table')")
}

// alloyDBCheckIndexAdvisor3: a ScaNN recommendation for a nearest-neighbour
// workload, none with enable_vector_index_advisor off, and (with the
// columnar engine's schedules, 15 and later) the scheduled analysis.
func alloyDBCheckIndexAdvisor3(ctx context.Context, t *testing.T, pg *pgx.Conn, schedules bool) {
	alloyDBExec(ctx, t, pg, "SELECT google_db_advisor_reset()",
		"CREATE TABLE docs (id int, embedding vector(3))",
		"INSERT INTO docs SELECT i, ARRAY[(i % 97) / 97.0, (i % 89) / 89.0, (i % 83) / 83.0]::vector FROM generate_series(1, 12000) i", "ANALYZE docs")
	for i := 0; i < 3; i++ {
		alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM (SELECT id FROM docs ORDER BY embedding <=> '[0.1,0.2,0.3]' LIMIT 5) s")
	}
	want := `CREATE INDEX ON "goog"."docs" USING scann ("embedding" cosine)`
	if s := alloyDBScalar(ctx, t, pg, "SELECT coalesce(string_agg(index, ' | '), 'none') FROM google_db_advisor_recommend_indexes()"); !strings.Contains(s, want) {
		t.Errorf("google_db_advisor_recommend_indexes: %s, want %s", s, want)
	}
	alloyDBExec(ctx, t, pg, "SET google_db_advisor.enable_vector_index_advisor = off")
	if s := alloyDBScalar(ctx, t, pg, "SELECT coalesce(string_agg(index, ' | '), 'none') FROM google_db_advisor_recommend_indexes()"); strings.Contains(s, "scann") {
		t.Errorf("a ScaNN recommendation with enable_vector_index_advisor off: %s", s)
	}
	alloyDBExec(ctx, t, pg, "RESET google_db_advisor.enable_vector_index_advisor", want)
	if s := alloyDBScalar(ctx, t, pg, "SELECT coalesce(string_agg(index, ' | '), 'none') FROM google_db_advisor_recommend_indexes()"); strings.Contains(s, "docs") {
		t.Errorf("a recommendation for docs after its ScaNN index: %s", s)
	}
	if !schedules {
		return
	}
	alloyDBExec(ctx, t, pg, "SELECT google_db_advisor_reset()", "CREATE TABLE pupils (id int, age int)",
		"INSERT INTO pupils SELECT i, i % 80 FROM generate_series(1, 20000) i", "ANALYZE pupils")
	for i := 0; i < 3; i++ {
		alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM goog.pupils WHERE age = 7")
	}
	alloyDBExec(ctx, t, pg, "SELECT google_columnar_engine_internal.run_schedule('INDEX_ADVISOR')")
	q := `SELECT count(*)::text FROM google_db_advisor_recommended_indexes WHERE index = 'CREATE INDEX ON "goog"."pupils"("age")'`
	if got := alloyDBEventually(ctx, t, pg, q, "1", time.Minute); got != "1" {
		t.Errorf("the scheduled analysis's recommendation: %s; g_columnar_schedules: %s", got,
			alloyDBScalar(ctx, t, pg, "SELECT string_agg(g::text, ' | ') FROM g_columnar_schedules g"))
	}
}
