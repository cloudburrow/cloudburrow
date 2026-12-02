//go:build compat

package compat

// google_plan_management (#2317), AlloyDB's query plan management
// (docs.cloud.google.com/alloydb/docs/query-plan-management, read
// 2026-12-01), on CloudBurrow's PostgreSQL engine.

import (
	"context"
	"strings"
	"testing"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"github.com/jackc/pgx/v5"
)

// alloyDBCheckPlanManagement checks, on pg (as postgres, a member of
// alloydbsuperuser) on a primary of version whose
// google_plan_management.enabled flag is on: CREATE EXTENSION at 1.0 with
// google_plan_management_role; tracked_plans_view's columns, in Google's
// order, and a query's two plans (an Index Scan, and a Seq Scan under
// enable_indexscan off) with the plan text's constants as ?; an unknown
// plan refused; approve_plan steering the query to the Seq Scan, which
// managed_plans_view lists approved; enable_steer_plans off planning as
// usual; deny_plan and update_plan_status(..., 'delete') returning the
// Index Scan; a join steered to an approved Hash Join; and a role without
// google_plan_management_role refused the views until granted it.
func alloyDBCheckPlanManagement(ctx context.Context, t *testing.T, pg *pgx.Conn, version alloydbpb.DatabaseVersion) {
	if v := alloyDBScalar(ctx, t, pg, "SELECT default_version FROM pg_available_extensions WHERE name = 'google_plan_management'"); v != "1.0" {
		t.Errorf("%s: google_plan_management %q, want 1.0", version, v)
	}
	alloyDBExec(ctx, t, pg, "CREATE EXTENSION google_plan_management")
	if v := alloyDBScalar(ctx, t, pg, "SELECT extversion || ' ' || extnamespace::regnamespace::text FROM pg_extension WHERE extname = 'google_plan_management'"); v != "1.0 google_plan_management" {
		t.Errorf("pg_extension: %s", v)
	}
	if v := alloyDBScalar(ctx, t, pg, "SELECT pg_has_role('google_plan_management_role', 'USAGE')::text"); v != "true" {
		t.Errorf("postgres's use of google_plan_management_role: %s", v)
	}
	if v := alloyDBScalar(ctx, t, pg, "SELECT string_agg(attname, ',' ORDER BY attnum) FROM pg_attribute WHERE attrelid = 'google_plan_management.tracked_plans_view'::regclass"); v !=
		"db_id,db_name,user_id,user_name,logical_query_id,plan_id,query,plan,total_execution_time,num_executions,creation_time,last_used_time" {
		t.Errorf("tracked_plans_view's columns: %s", v)
	}
	if v := alloyDBScalar(ctx, t, pg, "SELECT string_agg(attname, ',' ORDER BY attnum) FROM pg_attribute WHERE attrelid = 'google_plan_management.managed_plans_view'::regclass"); v !=
		"db_id,db_name,user_id,user_name,logical_query_id,plan_id,status" {
		t.Errorf("managed_plans_view's columns: %s", v)
	}

	alloyDBExec(ctx, t, pg, "CREATE TABLE qpm_t1 (c1 int, c2 int, c3 text)",
		"INSERT INTO qpm_t1 SELECT i, i % 10, 'x' || i FROM generate_series(1, 20000) i",
		"CREATE INDEX qpm_t1_c1 ON qpm_t1 (c1)", "ANALYZE qpm_t1",
		"SELECT c1, c2, c3 FROM qpm_t1 WHERE c1 = 1",
		"SELECT c1, c2, c3 FROM qpm_t1 WHERE c1 = 2",
		"SET enable_indexscan = off", "SET enable_bitmapscan = off",
		"SELECT c1, c2, c3 FROM qpm_t1 WHERE c1 = 3",
		"RESET enable_indexscan", "RESET enable_bitmapscan")
	tracked := "FROM google_plan_management.tracked_plans_view WHERE db_name = current_database() AND query LIKE 'SELECT c1, c2, c3 FROM qpm_t1%'"
	if v := alloyDBScalar(ctx, t, pg, "SELECT string_agg(plan || ' | ' || num_executions, E'\\n---\\n' ORDER BY plan) "+tracked); v !=
		"Index Scan using qpm_t1_c1 on public.qpm_t1\n  Output: c1, c2, c3\n  Index Cond: (qpm_t1.c1 = ?) | 2\n---\n"+
			"Seq Scan on public.qpm_t1\n  Output: c1, c2, c3\n  Filter: (qpm_t1.c1 = ?) | 1" {
		t.Errorf("tracked plans:\n%s", v)
	}
	if v := alloyDBScalar(ctx, t, pg, "SELECT count(DISTINCT logical_query_id) || ' ' || bool_and(total_execution_time > 0) || ' ' || bool_and(user_name = 'postgres') "+tracked); v != "1 true true" {
		t.Errorf("tracked plans' query IDs, times and users: %s", v)
	}
	q := alloyDBScalar(ctx, t, pg, "SELECT logical_query_id::text "+tracked+" LIMIT 1")
	seq := alloyDBScalar(ctx, t, pg, "SELECT plan_id::text "+tracked+" AND plan LIKE 'Seq Scan%'")
	idx := alloyDBScalar(ctx, t, pg, "SELECT plan_id::text "+tracked+" AND plan LIKE 'Index Scan%'")
	if v := alloyDBScalar(ctx, t, pg, "SELECT query "+tracked+" AND plan_id = "+seq); v != "SELECT c1, c2, c3 FROM qpm_t1 WHERE c1 = 3" {
		t.Errorf("the Seq Scan's query: %q", v)
	}

	plan := func() string {
		return alloyDBScalar(ctx, t, pg, "EXPLAIN (COSTS OFF) SELECT c1, c2, c3 FROM qpm_t1 WHERE c1 = 5")
	}
	if p := plan(); !strings.HasPrefix(p, "Index Scan") {
		t.Fatalf("the usual plan: %s", p)
	}
	if e := alloyDBExecErr(ctx, pg, "SELECT google_plan_management.approve_plan("+q+", 1)"); !strings.Contains(e, "is not tracked in database") {
		t.Errorf("approving an untracked plan: %s", e)
	}
	alloyDBExec(ctx, t, pg, "SELECT google_plan_management.approve_plan("+q+", "+seq+")")
	if v := alloyDBScalar(ctx, t, pg, "SELECT db_name || ' ' || user_name || ' ' || logical_query_id || ' ' || plan_id || ' ' || status FROM google_plan_management.managed_plans_view"); v !=
		"postgres postgres "+q+" "+seq+" approved" {
		t.Errorf("managed_plans_view: %s", v)
	}
	if p := plan(); !strings.HasPrefix(p, "Seq Scan") {
		t.Errorf("with the Seq Scan approved: %s", p)
	}
	alloyDBExec(ctx, t, pg, "SET google_plan_management.enable_steer_plans = off")
	if p := plan(); !strings.HasPrefix(p, "Index Scan") {
		t.Errorf("with enable_steer_plans off: %s", p)
	}
	alloyDBExec(ctx, t, pg, "RESET google_plan_management.enable_steer_plans",
		"SELECT google_plan_management.deny_plan("+q+", "+seq+")")
	if p := plan(); !strings.HasPrefix(p, "Index Scan") {
		t.Errorf("with the Seq Scan denied: %s", p)
	}
	if v := alloyDBScalar(ctx, t, pg, "SELECT status FROM google_plan_management.managed_plans_view"); v != "denied" {
		t.Errorf("a denied plan's status: %s", v)
	}
	// Approving both: the cheaper, the Index Scan, runs.
	alloyDBExec(ctx, t, pg, "SELECT google_plan_management.approve_plan("+q+", "+seq+")",
		"SELECT google_plan_management.approve_plan("+q+", "+idx+")")
	if p := plan(); !strings.HasPrefix(p, "Index Scan") {
		t.Errorf("with both approved: %s", p)
	}
	alloyDBExec(ctx, t, pg, "SELECT google_plan_management.update_plan_status("+q+", "+idx+", 'delete')")
	if p := plan(); !strings.HasPrefix(p, "Seq Scan") {
		t.Errorf("with the Index Scan deleted: %s", p)
	}
	alloyDBExec(ctx, t, pg, "SELECT google_plan_management.update_plan_status("+q+", "+seq+", 'delete')")
	if v := alloyDBScalar(ctx, t, pg, "SELECT count(*) FROM google_plan_management.managed_plans_view"); v != "0" {
		t.Errorf("managed plans after deleting both: %s", v)
	}
	if p := plan(); !strings.HasPrefix(p, "Index Scan") {
		t.Errorf("with no managed plans: %s", p)
	}
	if e := alloyDBExecErr(ctx, pg, "SELECT google_plan_management.update_plan_status("+q+", "+seq+", 'bogus')"); !strings.Contains(e, `invalid plan status "bogus"`) {
		t.Errorf("a bad status: %s", e)
	}

	// A join: the Hash Join planned with nested loops off, approved.
	alloyDBExec(ctx, t, pg, "CREATE TABLE qpm_t2 (c1 int PRIMARY KEY, v text)",
		"INSERT INTO qpm_t2 SELECT i, 'v' || i FROM generate_series(1, 20000) i", "ANALYZE qpm_t2",
		"SELECT count(*) FROM qpm_t1 JOIN qpm_t2 USING (c1) WHERE qpm_t2.v = 'v5'",
		"SET enable_nestloop = off",
		"SELECT count(*) FROM qpm_t1 JOIN qpm_t2 USING (c1) WHERE qpm_t2.v = 'v6'",
		"RESET enable_nestloop")
	join := "EXPLAIN (COSTS OFF) SELECT count(*) FROM qpm_t1 JOIN qpm_t2 USING (c1) WHERE qpm_t2.v = 'v7'"
	if p := alloyDBScalar(ctx, t, pg, join); strings.Contains(p, "Hash Join") {
		t.Errorf("the usual join plan is already a Hash Join")
	}
	alloyDBExec(ctx, t, pg, "SELECT google_plan_management.approve_plan(logical_query_id, plan_id) FROM google_plan_management.tracked_plans_view "+
		"WHERE db_name = current_database() AND query LIKE '%JOIN qpm_t2%' AND plan LIKE '%Hash Join%'")
	rows, err := pg.Query(ctx, join)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			t.Fatal(err)
		}
		lines = append(lines, l)
	}
	rows.Close()
	if p := strings.Join(lines, "\n"); !strings.Contains(p, "Hash Join") {
		t.Errorf("the join with its Hash Join approved:\n%s", p)
	}

	// The role: a user without it cannot read the views.
	alloyDBExec(ctx, t, pg, "CREATE ROLE qpm_app NOLOGIN", "SET ROLE qpm_app")
	if e := alloyDBExecErr(ctx, pg, "SELECT * FROM google_plan_management.tracked_plans_view"); !strings.Contains(e, "permission denied") {
		t.Errorf("tracked_plans_view without google_plan_management_role: %s", e)
	}
	alloyDBExec(ctx, t, pg, "RESET ROLE", "GRANT google_plan_management_role TO qpm_app", "SET ROLE qpm_app")
	if v := alloyDBScalar(ctx, t, pg, "SELECT (count(*) > 0)::text FROM google_plan_management.tracked_plans_view"); v != "true" {
		t.Errorf("tracked_plans_view with google_plan_management_role: %s", v)
	}
	alloyDBExec(ctx, t, pg, "RESET ROLE")
}
