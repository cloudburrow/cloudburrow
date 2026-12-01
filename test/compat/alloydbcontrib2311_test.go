//go:build compat

package compat

// The contrib versions of AlloyDB's extensions page on every database
// version (#2311). Google's page (docs.cloud.google.com/alloydb/docs/
// reference/extensions, re-read 2026-12-01, "Last updated 2026-12-01")
// gives one "Latest supported version" for each module: btree_gist 1.7,
// pageinspect 1.11 and pg_stat_statements 1.10 among them, which
// PostgreSQL 14's own contrib has at 1.6, 1.9 and 1.9.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// alloyDBContribNewer are the page's versions of the three modules 14's
// contrib has older.
var alloyDBContribNewer = map[string]string{"btree_gist": "1.7", "pageinspect": "1.11", "pg_stat_statements": "1.10"}

// alloyDBCheckContrib checks, on pg, a primary of version from
// alloyDBExtensionsPrimary, that btree_gist, pageinspect and
// pg_stat_statements are listed at the page's version with none later,
// that CREATE EXTENSION makes it, and that what each version added works:
// btree_gist 1.7's bool operator class indexes a bool column,
// pageinspect 1.10's GiST functions read a GiST index's pages and take
// bigint block numbers (and a view's page is refused with 15's detail),
// and pg_stat_statements 1.10's columns (the JIT counters and temporary
// blocks' times) count a sort that spilled to temporary files.
func alloyDBCheckContrib(ctx context.Context, t *testing.T, pg *pgx.Conn, version alloydbpb.DatabaseVersion) {
	for ext, v := range alloyDBContribNewer {
		if got := alloyDBScalar(ctx, t, pg, "SELECT coalesce(max(default_version), 'none') FROM pg_available_extensions WHERE name = '"+ext+"'"); got != v {
			t.Errorf("%s: pg_available_extensions %s %s, want %s", version, ext, got, v)
		}
		for _, r := range alloyDBRows(ctx, t, pg, "SELECT name, version FROM pg_available_extension_versions WHERE name = '"+ext+"'") {
			if alloyDBVersionAfter(r[1], v) {
				t.Errorf("%s: %s %s is available, past the page's %s", version, ext, r[1], v)
			}
		}
		alloyDBExec(ctx, t, pg, "CREATE EXTENSION IF NOT EXISTS "+ext, "ALTER EXTENSION "+ext+" UPDATE")
		if got := alloyDBScalar(ctx, t, pg, "SELECT extversion FROM pg_extension WHERE extname = '"+ext+"'"); got != v {
			t.Errorf("%s: %s is %s, want %s", version, ext, got, v)
		}
	}

	// btree_gist 1.7: gist_bool_ops.
	alloyDBExec(ctx, t, pg, "CREATE TABLE c2311_flags (on_sale bool, id int)",
		"INSERT INTO c2311_flags SELECT i % 3 = 0, i FROM generate_series(1, 3000) i",
		"CREATE INDEX c2311_flags_gist ON c2311_flags USING gist (on_sale, id)", "ANALYZE c2311_flags")
	if oc := alloyDBScalar(ctx, t, pg, "SELECT opcname FROM pg_opclass c JOIN pg_index i ON c.oid = i.indclass[0] WHERE i.indexrelid = 'c2311_flags_gist'::regclass"); oc != "gist_bool_ops" {
		t.Errorf("%s: the bool column's operator class is %q, want gist_bool_ops", version, oc)
	}
	alloyDBExec(ctx, t, pg, "SET enable_seqscan = off")
	if plan := alloyDBPlan(ctx, t, pg, "EXPLAIN SELECT count(*) FROM c2311_flags WHERE on_sale AND id < 300"); !strings.Contains(plan, "c2311_flags_gist") {
		t.Errorf("%s: the bool query does not use the GiST index:\n%s", version, plan)
	}
	if n := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM c2311_flags WHERE on_sale AND id < 300"); n != "99" {
		t.Errorf("%s: %s rows on sale below 300, want 99", version, n)
	}
	alloyDBExec(ctx, t, pg, "RESET enable_seqscan")

	// pageinspect 1.10 and 1.11: GiST pages, bigint block numbers. The 50
	// points fit on the index's one page, a leaf.
	alloyDBExec(ctx, t, pg, "CREATE TABLE c2311_points (p point)",
		"INSERT INTO c2311_points SELECT point(i, i) FROM generate_series(1, 50) i",
		"CREATE INDEX c2311_points_gist ON c2311_points USING gist (p)", "CREATE INDEX c2311_points_btree ON c2311_flags (id)",
		"CREATE VIEW c2311_view AS SELECT 1 AS one")
	if f := alloyDBScalar(ctx, t, pg, "SELECT flags::text FROM gist_page_opaque_info(get_raw_page('c2311_points_gist', 0::bigint))"); f != "{leaf}" {
		t.Errorf("%s: gist_page_opaque_info's flags %s, want {leaf}", version, f)
	}
	if n := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM gist_page_items(get_raw_page('c2311_points_gist', 0), 'c2311_points_gist')"); n != "50" {
		t.Errorf("%s: gist_page_items: %s items, want 50", version, n)
	}
	if n := alloyDBScalar(ctx, t, pg, "SELECT live_items::text FROM bt_page_stats('c2311_points_btree', 1::bigint)"); n == "" || n == "0" {
		t.Errorf("%s: bt_page_stats with a bigint block: %q live items", version, n)
	}
	_, err := pg.Exec(ctx, "SELECT get_raw_page('c2311_view', 0)")
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || pe.Detail != "This operation is not supported for views." {
		t.Errorf("%s: get_raw_page of a view: %v, want refused with \"This operation is not supported for views.\"", version, err)
	}

	// pg_stat_statements 1.10: a sort past work_mem writes temporary
	// blocks; the JIT and temporary-time columns are there.
	alloyDBExec(ctx, t, pg, "SET work_mem = '64kB'")
	alloyDBScalar(ctx, t, pg, "SELECT count(*)::text AS c2311_spill FROM (SELECT i FROM generate_series(1, 200000) i ORDER BY i DESC) s")
	alloyDBExec(ctx, t, pg, "RESET work_mem")
	row := pg.QueryRow(ctx, `SELECT calls, temp_blks_written, jit_functions, temp_blk_read_time, temp_blk_write_time
		FROM pg_stat_statements WHERE query LIKE '%c2311_spill%' AND query NOT LIKE '%pg_stat_statements%'`)
	var calls, written, jit int64
	var tr, tw float64
	if err := row.Scan(&calls, &written, &jit, &tr, &tw); err != nil {
		t.Fatalf("%s: pg_stat_statements 1.10's columns: %v", version, err)
	}
	if calls < 1 || written <= 0 || jit < 0 || tr < 0 || tw < 0 {
		t.Errorf("%s: the spilled sort: calls %d, temp_blks_written %d, jit_functions %d, temp times %v/%v", version, calls, written, jit, tr, tw)
	}
	if n := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM pg_stat_statements_info"); n != "1" {
		t.Errorf("%s: pg_stat_statements_info has %s rows", version, n)
	}
}
