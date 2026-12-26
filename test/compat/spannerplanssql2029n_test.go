//go:build compat

package compat

import (
	"context"
	"database/sql"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"github.com/cloudburrow/cloudburrow/internal/localclient"
	spannerdriver "github.com/googleapis/go-sql-spanner"
)

// TestSpannerQueryModesDatabaseSQL (#2029) runs the query modes through
// Google's database/sql driver for Spanner (github.com/googleapis/go-sql-spanner),
// in both dialects: a query's ExecOptions carry spanner.QueryOptions.Mode,
// and ReturnResultSetStats returns the ResultSetStats as the last result
// set (the driver's doc). As spanner.proto documents the modes: PLAN, the
// plan and no rows or query statistics; PROFILE, the rows, the plan with
// each operator's execution statistics (in the shape of Spanner's own,
// profiledAsSpanner) and the query statistics; WITH_STATS, the rows and
// the statistics, no plan; WITH_PLAN_AND_STATS, the plan without operator
// statistics, and the statistics. The driver's optimizer_version
// connection property (the connection string's; the driver reads it when
// it makes its client, so a later SET does not reach queries) and a
// query's own option are what the PROFILE statistics report (Manage the query optimizer,
// read 2026-12-01).
//
// covers: google.spanner.v1.Spanner/ExecuteStreamingSql
func TestSpannerQueryModesDatabaseSQL(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvSpanner)
	t.Setenv("SPANNER_EMULATOR_HOST", addr)
	ctx := h.Context()
	for _, pg := range []bool{false, true} {
		dialect, dbID := "GoogleSQL", "dsqlgsql"
		if pg {
			dialect, dbID = "PostgreSQL", "dsqlpg"
		}
		t.Run(dialect, func(t *testing.T) {
			client := plansDB(t, ctx, addr, h.Project(), dbID, pg)
			parts := strings.Split(client.DatabaseName(), "/")
			open := func(params map[string]string) *sql.DB {
				p := map[string]string{"use_plain_text": "true"}
				for k, v := range params {
					p[k] = v
				}
				c, err := localclient.SpannerSQL(spannerdriver.ConnectorConfig{Host: addr,
					Project: parts[1], Instance: parts[3], Database: parts[5], Params: p, Configurator: spannerSQLInstanceCreds3413})
				if err != nil {
					t.Fatalf("localclient.SpannerSQL: %v", err)
				}
				db := sql.OpenDB(c)
				t.Cleanup(func() { db.Close() })
				return db
			}
			db := open(nil)
			query := "SELECT s.FirstName, a.AlbumTitle FROM Singers s JOIN Albums a ON s.SingerId = a.SingerId WHERE s.SingerId = 2"
			if pg {
				query = strings.ToLower(query)
			}
			type ran struct {
				rows  int
				stats *sppb.ResultSetStats
			}
			run := func(t *testing.T, q interface {
				QueryContext(context.Context, string, ...any) (*sql.Rows, error)
			}, mode sppb.ExecuteSqlRequest_QueryMode) ran {
				t.Helper()
				rows, err := q.QueryContext(ctx, query, spannerdriver.ExecOptions{
					QueryOptions: spanner.QueryOptions{Mode: &mode}, ReturnResultSetStats: true})
				if err != nil {
					t.Fatalf("%s: QueryContext: %v", mode, err)
				}
				defer rows.Close()
				var out ran
				for rows.Next() {
					out.rows++
				}
				if err := rows.Err(); err != nil {
					t.Fatalf("%s: rows: %v", mode, err)
				}
				if !rows.NextResultSet() || !rows.Next() {
					t.Fatalf("%s: no ResultSetStats result set: %v", mode, rows.Err())
				}
				if err := rows.Scan(&out.stats); err != nil {
					t.Fatalf("%s: Scan ResultSetStats: %v", mode, err)
				}
				return out
			}
			for _, mode := range []sppb.ExecuteSqlRequest_QueryMode{sppb.ExecuteSqlRequest_PLAN, sppb.ExecuteSqlRequest_PROFILE,
				sppb.ExecuteSqlRequest_WITH_STATS, sppb.ExecuteSqlRequest_WITH_PLAN_AND_STATS} {
				r := run(t, db, mode)
				plan := planView{nodes: r.stats.GetQueryPlan().GetPlanNodes()}
				qs := r.stats.GetQueryStats().AsMap()
				wantRows, wantPlan, wantStats := 3, mode != sppb.ExecuteSqlRequest_WITH_STATS, mode != sppb.ExecuteSqlRequest_PLAN
				if mode == sppb.ExecuteSqlRequest_PLAN {
					wantRows = 0
				}
				if r.rows != wantRows || (len(plan.nodes) > 0) != wantPlan || (len(qs) > 0) != wantStats {
					t.Errorf("%s: %d rows, %d plan nodes, query statistics %v; want %d rows, a plan %v, statistics %v",
						mode, r.rows, len(plan.nodes), qs, wantRows, wantPlan, wantStats)
					continue
				}
				if wantStats && qs["rows_returned"] != "3" {
					t.Errorf("%s: rows_returned %v; want 3", mode, qs["rows_returned"])
				}
				if !wantPlan {
					continue
				}
				wellFormed(t, mode.String(), plan)
				if len(plan.scans("TableScan")) == 0 {
					t.Errorf("%s: no Table Scan in the plan:\n%s", mode, plan)
				}
				profiled := false
				for _, n := range plan.nodes {
					if n.GetKind() == sppb.PlanNode_RELATIONAL && n.GetExecutionStats() != nil {
						profiled = true
					}
				}
				if profiled != (mode == sppb.ExecuteSqlRequest_PROFILE) {
					t.Errorf("%s: operators' execution statistics present = %v", mode, profiled)
				}
				if mode == sppb.ExecuteSqlRequest_PROFILE {
					profiledAsSpanner(t, "database/sql PROFILE", plan, qs)
					if qs["optimizer_version"] != "8" {
						t.Errorf("PROFILE: optimizer_version %v; want the default, 8", qs["optimizer_version"])
					}
				}
			}

			// the driver's optimizer_version connection property
			if r := run(t, open(map[string]string{"optimizer_version": "7"}), sppb.ExecuteSqlRequest_PROFILE); r.stats.GetQueryStats().AsMap()["optimizer_version"] != "7" {
				t.Errorf("optimizer_version=7 in the connection string: optimizer_version %v; want 7", r.stats.GetQueryStats().AsMap()["optimizer_version"])
			}
			// a query's own option, in its ExecOptions
			five := sppb.ExecuteSqlRequest_PROFILE
			rows, err := db.QueryContext(ctx, query, spannerdriver.ExecOptions{ReturnResultSetStats: true,
				QueryOptions: spanner.QueryOptions{Mode: &five, Options: &sppb.ExecuteSqlRequest_QueryOptions{OptimizerVersion: "5"}}})
			if err != nil {
				t.Fatalf("QueryContext with optimizer version 5: %v", err)
			}
			defer rows.Close()
			for rows.Next() {
			}
			var st *sppb.ResultSetStats
			if !rows.NextResultSet() || !rows.Next() || rows.Scan(&st) != nil || st.GetQueryStats().AsMap()["optimizer_version"] != "5" {
				t.Errorf("a query option of 5: statistics %v (%v); want optimizer_version 5", st.GetQueryStats().AsMap(), rows.Err())
			}
		})
	}
}
