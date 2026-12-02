//go:build compat

package compat

// Only the extensions on AlloyDB's page, each at work (#2311, round 4).
// Google's page (docs.cloud.google.com/alloydb/docs/reference/extensions,
// re-read 2026-12-02, "Last updated 2026-12-01"): "The following table
// lists all of the extensions supported by AlloyDB"; pg_prewarm "is
// supported for manual prewarming by calling its functions directly. You
// can't enable or configure automatic prewarming features, because you
// can't configure the shared_preload_libraries or pg_prewarm.autoprewarm
// parameters"; and "setting shared_preload_libraries directly isn't
// supported because it's a system-managed flag", which the flags page
// (reference/database-flags, re-read 2026-12-02) says is "rejected".

import (
	"context"
	"sort"
	"strings"
	"testing"
	"time"

	alloydb "cloud.google.com/go/alloydb/apiv1"
	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"github.com/jackc/pgx/v5"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// alloyDBPageList are the page's extensions (postgresql-hll's is hll,
// pgRouting's pgrouting, and PostGIS's seven are its "PostGIS
// extensions"); auto_explain, a library to LOAD, is left out.
var alloyDBPageList = []string{
	"alloydb_scann", "google_columnar_engine", "google_db_advisor", "google_ml_integration", "google_plan_management",
	"parameterized_secure_views", "bigquery_fdw", "external_search_fdw", "oracle_fdw", "postgres_fdw", "tds_fdw",
	"citext", "cube", "hstore", "ip4r", "isn", "lo", "ltree", "hll", "plpgsql", "plproxy", "plv8",
	"amcheck", "anon", "autoinc", "bloom", "btree_gin", "btree_gist", "dblink", "dict_int", "earthdistance",
	"fuzzystrmatch", "hypopg", "insert_username", "intagg", "intarray", "moddatetime", "orafce", "pageinspect",
	"pg_background", "pg_bigm", "pg_buffercache", "pg_cron", "pg_freespacemap", "pg_hint_plan", "pg_ivm", "pg_partman",
	"pg_prewarm", "pg_proctab", "pg_repack", "pg_similarity", "pg_squeeze", "pg_stat_statements", "pg_textsearch",
	"pg_trgm", "pg_visibility", "pg_wait_sampling", "pgaudit", "pgcrypto", "pgfincore", "pglogical", "pgrowlocks",
	"pgrouting", "pgstattuple", "pgtap", "pgtt", "prefix", "rdkit", "refint", "rum", "sslinfo", "tablefunc", "tcn",
	"temporal_tables", "tsm_system_rows", "tsm_system_time", "unaccent", "uuid-ossp", "vector",
	"postgis", "postgis_raster", "postgis_sfcgal", "postgis_tiger_geocoder", "postgis_topology", "address_standardizer",
	"address_standardizer_data_us",
}

// alloyDBPageWant are the page's extensions a server of version lists
// in pg_available_extensions with no flag but logical decoding's and the
// four of #2311 on: all but oracle_fdw (built only on the user's
// acceptance of Oracle's terms, #2316) and pgaudit (its image only with
// alloydb.enable_pgaudit, #2278); pg_textsearch and external_search_fdw
// from 17 ("supported only on ... PostgreSQL 17 or higher", #2317), the
// columnar engine from 15 (the page gives 15's and 16's versions). Extras
// may also be listed: Google's other pages' parameterized_views and
// vector_assist (#2317).
func alloyDBPageWant(version alloydbpb.DatabaseVersion) (want map[string]bool, extras map[string]bool) {
	want = map[string]bool{}
	for _, n := range alloyDBPageList {
		want[n] = true
	}
	delete(want, "oracle_fdw")
	delete(want, "pgaudit")
	if version < alloydbpb.DatabaseVersion_POSTGRES_17 {
		delete(want, "pg_textsearch")
		delete(want, "external_search_fdw")
	}
	if version < alloydbpb.DatabaseVersion_POSTGRES_15 {
		delete(want, "google_columnar_engine")
	}
	return want, map[string]bool{"parameterized_views": true, "vector_assist": true}
}

// alloyDBNotOnPage are PostgreSQL extensions the page leaves out, which
// PostgreSQL's own image has: contrib modules, procedural languages and
// pglogical's pglogical_origin.
var alloyDBNotOnPage = []string{"seg", "xml2", "file_fdw", "dict_xsyn", "pg_surgery", "pg_walinspect", "plperl", "plpython3u",
	"pltcl", "pglogical_origin"}

// alloyDBCheckPageOnly checks, through pgx over the AlloyDB Go connector
// on pg (the postgres user on primary, a server of version from
// alloyDBCheck2311), that pg_available_extensions lists the page's
// extensions and no others, that an extension the page leaves out is not
// available, that each of the page's PostgreSQL contrib modules (and
// plpgsql) answers a call of one of its functions, operators, types,
// triggers or index methods, that pg_prewarm prewarms by hand while its
// automatic prewarming is off, and, through the official AlloyDB client,
// that UpdateInstance refuses shared_preload_libraries and
// pg_prewarm.autoprewarm.
func alloyDBCheckPageOnly(ctx context.Context, t *testing.T, c *alloydb.AlloyDBAdminClient, pg *pgx.Conn, primary string, version alloydbpb.DatabaseVersion) {
	want, extras := alloyDBPageWant(version)
	have := map[string]bool{}
	for _, r := range alloyDBRows(ctx, t, pg, "SELECT name, coalesce(default_version, '') FROM pg_available_extensions") {
		have[r[0]] = true
	}
	var missing, unlisted []string
	for n := range want {
		if !have[n] {
			missing = append(missing, n)
		}
	}
	for n := range have {
		if !want[n] && !extras[n] {
			unlisted = append(unlisted, n)
		}
	}
	sort.Strings(missing)
	sort.Strings(unlisted)
	if len(missing) > 0 {
		t.Errorf("%s: the page's extensions not available: %v", version, missing)
	}
	if len(unlisted) > 0 {
		t.Errorf("%s: available but not on the page: %v", version, unlisted)
	}
	for _, n := range alloyDBNotOnPage {
		if _, err := pg.Exec(ctx, `CREATE EXTENSION "`+n+`"`); err == nil || !strings.Contains(err.Error(), "not available") &&
			!strings.Contains(err.Error(), "could not open extension control file") {
			t.Errorf("%s: CREATE EXTENSION %s: %v, want it not available", version, n, err)
		}
	}

	// Each contrib module at work, on tables of its own.
	for _, n := range []string{"amcheck", "autoinc", "bloom", "btree_gin", "btree_gist", "citext", "cube", "dblink", "dict_int",
		"earthdistance", "fuzzystrmatch", "hstore", "insert_username", "intagg", "intarray", "isn", "lo", "ltree", "moddatetime",
		"pageinspect", "pg_buffercache", "pg_freespacemap", "pg_prewarm", "pg_stat_statements", "pg_trgm", "pg_visibility",
		"pgcrypto", "pgrowlocks", "pgstattuple", "postgres_fdw", "refint", "sslinfo", "tablefunc", "tcn", "tsm_system_rows",
		"tsm_system_time", "unaccent", "uuid-ossp"} {
		alloyDBExec(ctx, t, pg, `CREATE EXTENSION IF NOT EXISTS "`+n+`" CASCADE`)
	}
	alloyDBExec(ctx, t, pg, "CREATE TABLE pd_t (id int PRIMARY KEY, a int, b int, s text)",
		"INSERT INTO pd_t SELECT g, g % 10, g % 7, 'row ' || g FROM generate_series(1, 1000) g", "VACUUM ANALYZE pd_t",
		"CREATE SEQUENCE pd_seq",
		"CREATE TABLE pd_ai (id int, v text)",
		"CREATE TRIGGER pd_ai BEFORE INSERT ON pd_ai FOR EACH ROW EXECUTE PROCEDURE autoinc(id, pd_seq)",
		"CREATE TABLE pd_iu (id int, who text)",
		"CREATE TRIGGER pd_iu BEFORE INSERT ON pd_iu FOR EACH ROW EXECUTE PROCEDURE insert_username(who)",
		"CREATE TABLE pd_md (id int, at timestamptz DEFAULT '2000-01-01')",
		"CREATE TRIGGER pd_md BEFORE UPDATE ON pd_md FOR EACH ROW EXECUTE PROCEDURE moddatetime(at)",
		"INSERT INTO pd_md VALUES (1)", "UPDATE pd_md SET id = 2",
		"CREATE TABLE pd_parent (id int PRIMARY KEY)", "CREATE TABLE pd_child (pid int)",
		"CREATE TRIGGER pd_child AFTER INSERT OR UPDATE ON pd_child FOR EACH ROW EXECUTE PROCEDURE check_primary_key('pid', 'pd_parent', 'id')",
		"CREATE INDEX pd_bloom ON pd_t USING bloom (a, b)", "CREATE INDEX pd_gin ON pd_t USING gin (a)",
		"CREATE INDEX pd_gist ON pd_t USING gist (b)",
		"CREATE TABLE pd_tcn (id int PRIMARY KEY)",
		"CREATE TRIGGER pd_tcn AFTER INSERT ON pd_tcn FOR EACH ROW EXECUTE PROCEDURE triggered_change_notification('pd_tcn')",
		"CREATE SERVER pd_loop FOREIGN DATA WRAPPER postgres_fdw OPTIONS (host '127.0.0.1', port '5432', dbname 'postgres')",
		"CREATE USER MAPPING FOR CURRENT_USER SERVER pd_loop OPTIONS (user 'postgres', password 'burrow-pw')",
		"CREATE FOREIGN TABLE pd_remote (id int, s text) SERVER pd_loop OPTIONS (table_name 'pd_t')")
	checks := []struct{ ext, q, want string }{
		{"amcheck", "SELECT bt_index_check('pd_t_pkey')", ""},
		{"autoinc", "INSERT INTO pd_ai VALUES (0, 'x') RETURNING id::text", "1"},
		{"bloom", "SELECT count(*)::text FROM pd_t WHERE a = 3 AND b = 4", "14"},
		{"btree_gin", "SELECT amname::text FROM pg_class c JOIN pg_am a ON a.oid = c.relam WHERE relname = 'pd_gin'", "gin"},
		{"btree_gist", "SELECT amname::text FROM pg_class c JOIN pg_am a ON a.oid = c.relam WHERE relname = 'pd_gist'", "gist"},
		{"citext", "SELECT ('AlloyDB'::citext = 'alloydb'::citext)::text", "true"},
		{"cube", "SELECT cube_distance(cube(array[0, 0]), cube(array[3, 4]))::text", "5"},
		{"dblink", "SELECT n::text FROM dblink('host=127.0.0.1 port=5432 dbname=postgres user=postgres password=burrow-pw', 'SELECT 6 * 7') AS r(n int)", "42"},
		{"dict_int", "SELECT ts_lexize('intdict', '12345678')::text", "{123456}"},
		{"earthdistance", "SELECT (round(earth_distance(ll_to_earth(0, 0), ll_to_earth(0, 1))) BETWEEN 111000 AND 111500)::text", "true"},
		{"fuzzystrmatch", "SELECT levenshtein('kitten', 'sitting') || ' ' || soundex('Robert')", "3 R163"},
		{"hstore", "SELECT ('a=>1, b=>2'::hstore -> 'b')", "2"},
		{"insert_username", "INSERT INTO pd_iu (id) VALUES (1) RETURNING who", "postgres"},
		{"intagg", "SELECT int_array_aggregate(x)::text FROM (VALUES (1), (2), (3)) v(x)", "{1,2,3}"},
		{"intarray", "SELECT sort('{3,1,2}'::int[])::text || ' ' || icount('{3,1,2}'::int[])", "{1,2,3} 3"},
		{"isn", "SELECT is_valid('9780306406157'::isbn13)::text", "true"},
		{"lo", "SELECT lo_oid('1234'::lo)::text", "1234"},
		{"ltree", "SELECT ('a.b.c'::ltree <@ 'a.b'::ltree)::text || ' ' || nlevel('a.b.c')", "true 3"},
		{"moddatetime", "SELECT (at > '2000-01-02')::text FROM pd_md", "true"},
		{"pageinspect", "SELECT ((page_header(get_raw_page('pd_t', 0))).lower > 24)::text", "true"},
		{"pg_buffercache", "SELECT (count(*) > 0)::text FROM pg_buffercache", "true"},
		{"pg_freespacemap", "SELECT (count(*) > 0)::text FROM pg_freespace('pd_t')", "true"},
		{"pg_prewarm", "SELECT (pg_prewarm('pd_t') > 0)::text", "true"},
		{"pg_stat_statements", "SELECT (count(*) > 0)::text FROM pg_stat_statements", "true"},
		{"pg_trgm", "SELECT (similarity('alloydb', 'alloy') > 0.4)::text", "true"},
		{"pg_visibility", "SELECT (count(*) > 0)::text FROM pg_visibility_map('pd_t')", "true"},
		{"pgcrypto", "SELECT (crypt('pw', gen_salt('bf')) LIKE '$2a$%')::text", "true"},
		{"pgrowlocks", "SELECT count(*)::text FROM pgrowlocks('pd_t')", "0"},
		{"pgstattuple", "SELECT tuple_count::text FROM pgstattuple('pd_t')", "1000"},
		{"plpgsql", "DO $$ BEGIN PERFORM 1; END $$", ""},
		{"postgres_fdw", "SELECT s FROM pd_remote WHERE id = 7", "row 7"},
		{"refint", "INSERT INTO pd_parent VALUES (1)", ""},
		{"sslinfo", "SELECT (ssl_is_used() = coalesce((SELECT ssl FROM pg_stat_ssl WHERE pid = pg_backend_pid()), false))::text", "true"},
		{"tablefunc", "SELECT count(*)::text FROM normal_rand(10, 5, 3)", "10"},
		{"tsm_system_rows", "SELECT count(*)::text FROM pd_t TABLESAMPLE SYSTEM_ROWS(5)", "5"},
		{"tsm_system_time", "SELECT (count(*) > 0)::text FROM pd_t TABLESAMPLE SYSTEM_TIME(1000)", "true"},
		{"unaccent", "SELECT unaccent('Hôtel Crème')", "Hotel Creme"},
		{"uuid-ossp", "SELECT substr(uuid_generate_v4()::text, 15, 1)", "4"},
	}
	for _, ch := range checks {
		var got string
		var err error
		if ch.want == "" {
			_, err = pg.Exec(ctx, ch.q)
		} else {
			err = pg.QueryRow(ctx, ch.q).Scan(&got)
		}
		if err != nil {
			t.Errorf("%s: %s: %s: %v", version, ch.ext, ch.q, err)
		} else if got != ch.want {
			t.Errorf("%s: %s: %s = %q, want %q", version, ch.ext, ch.q, got, ch.want)
		}
	}
	// refint: a child row whose key the parent lacks is refused.
	if _, err := pg.Exec(ctx, "INSERT INTO pd_child VALUES (99)"); err == nil || !strings.Contains(err.Error(), "tuple references non-existent key") {
		t.Errorf("%s: refint: a child of no parent: %v, want it refused", version, err)
	}
	alloyDBExec(ctx, t, pg, "INSERT INTO pd_child VALUES (1)")
	// tcn: an insert notifies the channel's listeners.
	alloyDBExec(ctx, t, pg, "LISTEN pd_tcn", "INSERT INTO pd_tcn VALUES (5)")
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	n, err := pg.WaitForNotification(wctx)
	cancel()
	if err != nil || n.Channel != "pd_tcn" || !strings.Contains(n.Payload, `"id"='5'`) {
		t.Errorf("%s: tcn: %+v, %v", version, n, err)
	}
	alloyDBExec(ctx, t, pg, "UNLISTEN pd_tcn")

	// pg_prewarm's automatic prewarming is off and can't be turned on.
	if v := alloyDBScalar(ctx, t, pg, "SHOW pg_prewarm.autoprewarm"); v != "off" {
		t.Errorf("%s: pg_prewarm.autoprewarm %s, want off", version, v)
	}
	if _, err := pg.Exec(ctx, "SELECT autoprewarm_start_worker()"); err == nil || !strings.Contains(err.Error(), "autoprewarm is disabled") {
		t.Errorf("%s: autoprewarm_start_worker(): %v, want autoprewarm is disabled", version, err)
	}
	for flag, value := range map[string]string{"shared_preload_libraries": "pg_prewarm", "pg_prewarm.autoprewarm": "on"} {
		_, err := c.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: primary,
			DatabaseFlags: map[string]string{flag: value, "alloydb.logical_decoding": "on"}},
			UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"database_flags"}}})
		if status.Code(err) != codes.InvalidArgument {
			t.Errorf("%s: UpdateInstance setting %s: %v, want INVALID_ARGUMENT", version, flag, err)
		}
	}
}
