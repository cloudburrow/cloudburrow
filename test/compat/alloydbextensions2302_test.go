//go:build compat

package compat

// AlloyDB's extensions by PostgreSQL version (#2302), as Google's
// extensions page lists them (docs.cloud.google.com/alloydb/docs/reference/
// extensions, re-read 2026-11-29, "Last updated 2026-11-17"): pg_hint_plan
// "1.4.2 (PostgreSQL 14) 1.5 (PostgreSQL 15) 1.6.0 (PostgreSQL 16) 1.7.0
// (PostgreSQL 17) 1.8.0 (PostgreSQL 18)", pg_cron 1.6.7, pglogical 2.4.8,
// vector, pgcrypto 1.3 and pg_textsearch 1.3, "supported only on database
// instances running PostgreSQL 17 or higher". pg_cron and pglogical need
// their flags on before CREATE EXTENSION; pglogical alloydb.logical_decoding
// too.

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"github.com/jackc/pgx/v5"
)

// alloyDBExtWant are the extensions' versions on each database version:
// pg_extension's extversion, which for pg_cron 1.6.7 is its control
// file's "1.6", for pg_textsearch 1.3 "1.3.0" and for vector Google's
// "0.8.5.google-1": pgvector 0.8.5 with AlloyDB's evaluate_query_recall,
// which the google_ml_integration image adds (#2317 round 4).
func alloyDBExtWant(version alloydbpb.DatabaseVersion) map[string]string {
	want := map[string]string{"pg_cron": "1.6", "pglogical": "2.4.8", "vector": "0.8.5.google-1", "pgcrypto": "1.3",
		"pg_hint_plan": map[alloydbpb.DatabaseVersion]string{alloydbpb.DatabaseVersion_POSTGRES_14: "1.4.2", alloydbpb.DatabaseVersion_POSTGRES_15: "1.5",
			alloydbpb.DatabaseVersion_POSTGRES_16: "1.6.0", alloydbpb.DatabaseVersion_POSTGRES_17: "1.7.0", alloydbpb.DatabaseVersion_POSTGRES_18: "1.8.0"}[version]}
	if version == alloydbpb.DatabaseVersion_POSTGRES_17 || version == alloydbpb.DatabaseVersion_POSTGRES_18 {
		want["pg_textsearch"] = "1.3.0"
	}
	return want
}

// alloyDBExtensionsPrimary creates a cluster of version with a primary
// whose pg_cron, pg_hint_plan, pglogical and logical decoding flags are
// on, and connects to it through the official Go connector and pgx as
// postgres: the connection and the primary's name.
func alloyDBExtensionsPrimary(ctx context.Context, t *testing.T, h *Harness, version alloydbpb.DatabaseVersion, suffix int64) (*pgx.Conn, string) {
	c := alloyDBClients(t, h)["grpc"]
	major := strings.TrimPrefix(version.String(), "POSTGRES_")
	cl := alloyDBNewCluster(ctx, t, h, c, fmt.Sprintf("ext%s-%d", major, suffix), version)
	primary := alloyDBNewPrimary(ctx, t, c, cl.GetName(), map[string]string{"alloydb.enable_pg_cron": "on", "alloydb.enable_pg_hint_plan": "on",
		"alloydb.enable_pglogical": "on", "alloydb.logical_decoding": "on",
		// The columnar engine's, query plan management's and parameterized
		// secure views' flags (#2317), which need a restart.
		"google_columnar_engine.enabled": "on", "google_plan_management.enabled": "on", "parameterized_views.enabled": "on",
		// ScaNN's automatic maintenance (#2317 round 3), every 5 seconds.
		"scann.enable_preview_features": "on", "scann.maintenance_background_naptime_s": "5"})
	pg := alloyDBConn(ctx, t, alloyDBDialer(t, h), primary.GetName(), "postgres", "burrow-pw")
	if v := alloyDBScalar(ctx, t, pg, "SHOW server_version_num"); !strings.HasPrefix(v, major) {
		t.Fatalf("server_version_num %s, want %s", v, major)
	}
	return pg, primary.GetName()
}

// alloyDBCheckExtensions checks, on pg, a primary of version from
// alloyDBExtensionsPrimary, each extension of #2302: listed in
// pg_available_extensions at its version, made by CREATE EXTENSION at it,
// and working: a pg_cron job runs every second, a pg_hint_plan hint
// changes a plan, pglogical makes a node over logical WAL, pgvector
// answers a nearest neighbour from an HNSW index, pgcrypto a digest,
// pg_textsearch a BM25 search (17 and 18); below 17 pg_textsearch is
// neither listed nor made.
func alloyDBCheckExtensions(ctx context.Context, t *testing.T, pg *pgx.Conn, version alloydbpb.DatabaseVersion) {
	major := strings.TrimPrefix(version.String(), "POSTGRES_")
	if v := alloyDBScalar(ctx, t, pg, "SHOW wal_level"); v != "logical" {
		t.Errorf("wal_level %s with alloydb.logical_decoding on, want logical", v)
	}

	want := alloyDBExtWant(version)
	rows, err := pg.Query(ctx, "SELECT name, default_version FROM pg_available_extensions")
	if err != nil {
		t.Fatal(err)
	}
	avail, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) ([2]string, error) {
		var kv [2]string
		err := r.Scan(&kv[0], &kv[1])
		return kv, err
	})
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]string{}
	for _, kv := range avail {
		listed[kv[0]] = kv[1]
	}
	for ext, v := range want {
		if listed[ext] != v {
			t.Errorf("pg_available_extensions: %s %q, want %s", ext, listed[ext], v)
		}
		alloyDBExec(ctx, t, pg, `CREATE EXTENSION "`+ext+`"`)
		if got := alloyDBScalar(ctx, t, pg, "SELECT extversion FROM pg_extension WHERE extname = '"+ext+"'"); got != v {
			t.Errorf("CREATE EXTENSION %s made %s, want %s", ext, got, v)
		}
	}
	if _, ok := want["pg_textsearch"]; !ok {
		if v, ok := listed["pg_textsearch"]; ok {
			t.Errorf("pg_textsearch %s is listed on PostgreSQL %s, which Google does not support it on", v, major)
		}
		if _, err := pg.Exec(ctx, "CREATE EXTENSION pg_textsearch"); err == nil || !strings.Contains(err.Error(), "pg_textsearch") {
			t.Errorf("CREATE EXTENSION pg_textsearch on PostgreSQL %s: %v, want it refused", major, err)
		}
	}

	// pg_cron: a job each second, run in this database.
	alloyDBExec(ctx, t, pg, "CREATE TABLE ticks (at timestamptz)",
		"SELECT cron.schedule('tick', '1 seconds', 'INSERT INTO ticks VALUES (now())')")
	deadline := time.Now().Add(60 * time.Second)
	for alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM ticks") == "0" {
		if time.Now().After(deadline) {
			t.Errorf("pg_cron ran no job in 60 s: %s", alloyDBScalar(ctx, t, pg,
				"SELECT coalesce(string_agg(status || ': ' || coalesce(return_message, ''), '; '), 'no runs') FROM cron.job_run_details"))
			break
		}
		time.Sleep(time.Second)
	}
	alloyDBExec(ctx, t, pg, "SELECT cron.unschedule('tick')")
	// A job each second always has a run in flight (starting, connecting,
	// sending or running), so judge only the finished ones: once a run has
	// finished, every finished run must have succeeded. With
	// cron.log_run off there are no rows at all.
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(time.Second) {
		if alloyDBScalar(ctx, t, pg, "SELECT (count(*) = 0 OR count(*) FILTER (WHERE status IN ('succeeded', 'failed')) > 0)::text FROM cron.job_run_details") == "true" {
			break
		}
		if time.Now().After(deadline) {
			t.Errorf("no pg_cron run finished in 30 s: %s", alloyDBScalar(ctx, t, pg,
				"SELECT string_agg(DISTINCT status, ', ') FROM cron.job_run_details"))
			break
		}
	}
	// cron.unschedule above cancels the run still in flight, and pg_cron
	// records that run as failed with "job canceled" (its scheduler ends a
	// task whose job is gone that way); only that run is the test's own
	// doing, so only it is excused.
	if s := alloyDBScalar(ctx, t, pg, "SELECT coalesce(string_agg(status || ': ' || coalesce(return_message, ''), '; '), '') FROM cron.job_run_details WHERE status NOT IN ('succeeded', 'starting', 'connecting', 'sending', 'running') AND NOT (status = 'failed' AND return_message = 'job canceled')"); s != "" {
		t.Errorf("pg_cron's runs: %s", s)
	}

	// pg_hint_plan, preloaded: a hint turns the index scan into a scan of
	// the table.
	alloyDBExec(ctx, t, pg, "CREATE TABLE hinted (id int PRIMARY KEY, v text)",
		"INSERT INTO hinted SELECT g, md5(g::text) FROM generate_series(1, 5000) g", "ANALYZE hinted")
	plan := func(q string) string {
		rows, err := pg.Query(ctx, q, pgx.QueryExecModeSimpleProtocol)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(lines, "\n")
	}
	if p := plan("EXPLAIN SELECT * FROM hinted WHERE id = 42"); !strings.Contains(p, "Index Scan") {
		t.Errorf("the plan with no hint:\n%s", p)
	}
	if p := plan("/*+ SeqScan(hinted) */ EXPLAIN SELECT * FROM hinted WHERE id = 42"); !strings.Contains(p, "Seq Scan on hinted") {
		t.Errorf("the plan with a SeqScan hint:\n%s", p)
	}

	// pglogical: a provider node and a table in its default set.
	alloyDBExec(ctx, t, pg, "SELECT pglogical.create_node(node_name := 'provider', dsn := 'host=/var/run/postgresql dbname=postgres')",
		"SELECT pglogical.replication_set_add_table('default', 'hinted')")
	if n := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM pglogical.replication_set_table"); n != "1" {
		t.Errorf("pglogical's replication set has %s tables, want 1", n)
	}

	// vector: an HNSW index's nearest neighbour.
	alloyDBExec(ctx, t, pg, "CREATE TABLE items (id int, embedding vector(3))",
		"INSERT INTO items VALUES (1, '[1,2,3]'), (2, '[4,5,6]'), (3, '[9,9,9]')",
		"CREATE INDEX ON items USING hnsw (embedding vector_l2_ops)")
	if id := alloyDBScalar(ctx, t, pg, "SELECT id::text FROM items ORDER BY embedding <-> '[4,5,7]' LIMIT 1"); id != "2" {
		t.Errorf("vector's nearest neighbour %s, want 2", id)
	}

	// pgcrypto 1.3.
	if d := alloyDBScalar(ctx, t, pg, "SELECT encode(digest('burrow', 'sha256'), 'hex')"); len(d) != 64 {
		t.Errorf("pgcrypto's digest %q", d)
	}

	if _, ok := want["pg_textsearch"]; ok {
		alloyDBExec(ctx, t, pg, "CREATE TABLE docs (id int, body text)",
			"INSERT INTO docs VALUES (1, 'the quick brown fox'), (2, 'a lazy dog sleeps'), (3, 'foxes and hounds')",
			"CREATE INDEX docs_bm25 ON docs USING bm25 (body) WITH (text_config = 'english')")
		if id := alloyDBScalar(ctx, t, pg, "SELECT id::text FROM docs ORDER BY body <@> 'lazy dog' LIMIT 1"); id != "2" {
			t.Errorf("pg_textsearch's best match %s, want 2", id)
		}
	}
}
