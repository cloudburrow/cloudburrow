//go:build compat

package compat

// The rest of AlloyDB's extensions page on the PostgreSQL engine (#2311),
// as Google lists it (docs.cloud.google.com/alloydb/docs/reference/
// extensions, re-read 2026-11-30, "Last updated 2026-11-17"): each
// extension at its "Latest supported version"; anon, pg_bigm, pg_squeeze
// and pg_wait_sampling only once their alloydb.enable_* flag is on; the
// logical decoding plugins wal2json and decoderbufs; "Only database users
// who are members of the alloydbsuperuser role can run the CREATE
// EXTENSION command", and a member may "use the command LOAD
// 'auto_explain'" (and pg_hint_plan) "to load this extension for one
// session".

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/protobuf/types/known/fieldmaskpb"
)

// alloyDB2311Contrib are the contrib modules on the page, at its
// versions, on every database version: 14's image builds btree_gist,
// pageinspect and pg_stat_statements from PostgreSQL 15's contrib.
var alloyDB2311Contrib = map[string]string{
	"amcheck": "1.3", "autoinc": "1.0", "bloom": "1.0", "btree_gin": "1.3", "btree_gist": "1.7", "citext": "1.6",
	"cube": "1.5", "dblink": "1.2", "dict_int": "1.0", "earthdistance": "1.1", "fuzzystrmatch": "1.1", "hstore": "1.8",
	"insert_username": "1.0", "intagg": "1.1", "intarray": "1.5", "isn": "1.2", "lo": "1.1", "ltree": "1.2",
	"moddatetime": "1.0", "pageinspect": "1.11", "pg_buffercache": "1.3", "pg_freespacemap": "1.2", "pg_prewarm": "1.2",
	"pg_stat_statements": "1.10", "pg_trgm": "1.6", "pg_visibility": "1.2", "pgcrypto": "1.3", "pgrowlocks": "1.2",
	"pgstattuple": "1.5", "postgres_fdw": "1.1", "refint": "1.0", "sslinfo": "1.2", "tablefunc": "1.0",
	"tcn": "1.0", "tsm_system_rows": "1.0", "tsm_system_time": "1.0", "unaccent": "1.1", "uuid-ossp": "1.1",
}

// alloyDB2311Others are the page's other extensions, at its versions on
// every database version (postgresql-hll's extension is hll).
var alloyDB2311Others = map[string]string{
	"anon": "1.3.2", "hypopg": "1.3.2", "ip4r": "2.4", "orafce": "4.13", "pg_background": "1.4", "pg_bigm": "1.2",
	"pg_ivm": "1.11", "pg_partman": "5.4.3", "pg_proctab": "0.0.10", "pg_repack": "1.5.3", "pg_similarity": "1.0",
	"pg_squeeze": "1.9", "pg_wait_sampling": "1.1", "pgfincore": "1.4", "pgtap": "1.3.4", "pgtt": "4.6.0",
	"plproxy": "2.12.0", "hll": "2.20", "prefix": "1.2.0", "rum": "1.3", "temporal_tables": "1.2.2", "tds_fdw": "2.0.5",
}

// alloyDB2311Flags are the flags the page's flagged extensions need.
var alloyDB2311Flags = map[string]string{"anon": "alloydb.enable_anon", "pg_bigm": "alloydb.enable_pg_bigm",
	"pg_squeeze": "alloydb.enable_pg_squeeze", "pg_wait_sampling": "alloydb.enable_pg_wait_sampling"}

func alloyDB2311Want(version alloydbpb.DatabaseVersion) map[string]string {
	want := map[string]string{}
	for n, v := range alloyDB2311Contrib {
		want[n] = v
	}
	for n, v := range alloyDB2311Others {
		want[n] = v
	}
	return want
}

// alloyDBCheck2311 creates a cluster of version and, through the AlloyDB
// Go client, alloydbconn and pgx, checks the page's extensions on its
// primary: with gated (16) the primary starts with the four flags off,
// each extension is refused, and UpdateInstance turns them on. Then every
// extension is listed at Google's version, with no later version to
// update to, and made by CREATE EXTENSION at it; each third-party one
// works; wal2json and decoderbufs decode a logical slot's changes; a
// user the API made with alloydbsuperuser creates an extension only
// PostgreSQL's superuser may otherwise, and LOADs auto_explain and
// pg_hint_plan, where a user without it is refused both. Each primary has
// auto_explain's flags (alloyDB2311AutoExplain) and, but 16's until
// UpdateInstance, alloydb.enable_auto_explain on, and its plans are read
// back from postgres.log (alloyDBCheckAutoExplain).
func alloyDBCheck2311(t *testing.T, h *Harness, version alloydbpb.DatabaseVersion, gated bool) {
	c := alloyDBClients(t, h)["grpc"]
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	major := strings.TrimPrefix(version.String(), "POSTGRES_")
	cl := alloyDBNewCluster(ctx, t, h, c, fmt.Sprintf("ext%s-%d", major, time.Now().UnixNano()%1e6), version)
	// auto_explain's flags from the start, alloydb.enable_auto_explain with
	// the others (#2311 round 5).
	on := map[string]string{"alloydb.logical_decoding": "on", "alloydb.enable_auto_explain": "on"}
	for _, f := range alloyDB2311Flags {
		on[f] = "on"
	}
	for k, v := range alloyDB2311AutoExplain {
		on[k] = v
	}
	flags := on
	if gated {
		flags = map[string]string{"alloydb.logical_decoding": "on"}
		for k, v := range alloyDB2311AutoExplain {
			flags[k] = v
		}
	}
	primary := alloyDBNewPrimary(ctx, t, c, cl.GetName(), flags)
	d := alloyDBDialer(t, h)
	pg := alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw")
	if v := alloyDBScalar(ctx, t, pg, "SHOW server_version_num"); !strings.HasPrefix(v, major) {
		t.Fatalf("server_version_num %s, want %s", v, major)
	}
	// auto_explain's marks: logged where it is loaded, by the instance's
	// auto_explain flags; with alloydb.enable_auto_explain off (16 before
	// UpdateInstance), only in a member's session that LOADs it.
	var explained, unexplained []string
	if gated {
		loader := alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw")
		explained = append(explained, alloyDBAutoExplainQuery(ctx, t, loader, "load", true))
		_ = loader.Close(ctx)
		unexplained = append(unexplained, alloyDBAutoExplainQuery(ctx, t, pg, "off", false))
	}

	if gated {
		// "Before you can use CREATE EXTENSION to enable this extension,
		// you must first set the database flag ... to the value on".
		for ext, flag := range alloyDB2311Flags {
			_, err := pg.Exec(ctx, "CREATE EXTENSION "+ext+" CASCADE")
			var pe *pgconn.PgError
			if !errors.As(err, &pe) || !strings.Contains(pe.Hint, flag) {
				t.Errorf("CREATE EXTENSION %s with %s off: %v, want it refused naming the flag", ext, flag, err)
			}
		}
		_ = pg.Close(ctx)
		op, err := c.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: primary.GetName(),
			DatabaseFlags: on}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"database_flags"}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := waitLRO(ctx, op); err != nil {
			t.Fatalf("UpdateInstance: %v", err)
		}
		pg = alloyDBConn(ctx, t, d, primary.GetName(), "postgres", "burrow-pw")
	}
	explained = append(explained, alloyDBAutoExplainQuery(ctx, t, pg, "on", false))

	want := alloyDB2311Want(version)
	rows, err := pg.Query(ctx, "SELECT name, version FROM pg_available_extension_versions")
	if err != nil {
		t.Fatal(err)
	}
	pairs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) ([2]string, error) {
		var kv [2]string
		err := r.Scan(&kv[0], &kv[1])
		return kv, err
	})
	if err != nil {
		t.Fatal(err)
	}
	versions := map[string][]string{}
	for _, kv := range pairs {
		versions[kv[0]] = append(versions[kv[0]], kv[1])
	}
	for _, kv := range alloyDBRows(ctx, t, pg, "SELECT name, default_version FROM pg_available_extensions") {
		if v, ok := want[kv[0]]; ok && kv[1] != v {
			t.Errorf("pg_available_extensions: %s %s, want %s", kv[0], kv[1], v)
		}
	}
	for ext, v := range want {
		if len(versions[ext]) == 0 {
			t.Errorf("%s is not available", ext)
			continue
		}
		for _, other := range versions[ext] {
			if alloyDBVersionAfter(other, v) {
				t.Errorf("%s %s can be updated to %s, past Google's latest supported version", ext, v, other)
			}
		}
	}
	if len(versions["decoderbufs"]) != 0 {
		t.Errorf("decoderbufs, a logical decoding plugin, is listed as an extension: %v", versions["decoderbufs"])
	}
	for ext, v := range want {
		if _, err := pg.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS "`+ext+`" CASCADE`); err != nil {
			t.Errorf("CREATE EXTENSION %s: %v", ext, err)
			continue
		}
		if got := alloyDBScalar(ctx, t, pg, "SELECT extversion FROM pg_extension WHERE extname = '"+ext+"'"); got != v {
			t.Errorf("CREATE EXTENSION %s made %s, want %s", ext, got, v)
		}
	}

	// Each third-party extension at work.
	alloyDBExec(ctx, t, pg, "CREATE TABLE t (id int PRIMARY KEY, v text, body tsvector, n int)",
		"INSERT INTO t SELECT g, md5(g::text), to_tsvector('english', 'fox number ' || g), g % 7 FROM generate_series(1, 2000) g",
		"ANALYZE t")
	checks := []struct{ name, q, want string }{
		{"ip4r", "SELECT ('10.0.0.0/8'::ip4r >>= '10.1.2.3'::ip4)::text", "true"},
		{"orafce", "SELECT oracle.add_months(date '2024-01-31', 1)::text", "2024-02-29"},
		{"pg_background", "SELECT r::text FROM pg_background_result(pg_background_launch('SELECT 41 + 1')) AS (r int)", "42"},
		{"pg_similarity", "SELECT round(lev('kitten', 'sitting')::numeric, 4)::text", "0.5714"},
		{"pg_proctab", "SELECT (count(*) > 0)::text FROM pg_proctab()", "true"},
		{"pg_wait_sampling", "SELECT (count(*) >= 0)::text FROM pg_wait_sampling_profile", "true"},
		{"pgfincore", "SELECT (count(*) > 0)::text FROM pgfincore('t')", "true"},
		{"hll", "SELECT (round(hll_cardinality(hll_add_agg(hll_hash_integer(id))))::int BETWEEN 1900 AND 2100)::text FROM t", "true"},
		{"prefix", "SELECT ('123'::prefix_range @> '12345')::text", "true"},
		{"anon", "SELECT anon.partial('abcdefgh', 1, 'xxxx', 1)", "axxxxh"},
		{"pgtap", "SELECT ok(true, 'pgTAP')", "ok 1 - pgTAP"},
	}
	for _, ch := range checks {
		if ch.name == "pgtap" {
			alloyDBExec(ctx, t, pg, "SELECT plan(1)")
		}
		var got string
		if err := pg.QueryRow(ctx, ch.q).Scan(&got); err != nil {
			t.Errorf("%s: %s: %v", ch.name, ch.q, err)
			continue
		}
		if got != ch.want {
			t.Errorf("%s: %s = %q, want %q", ch.name, ch.q, got, ch.want)
		}
	}
	// hypopg: a hypothetical index the planner uses, named in EXPLAIN
	// while auto_explain logs the plan for query insights.
	alloyDBScalar(ctx, t, pg, "SELECT indexname FROM hypopg_create_index('CREATE INDEX ON t (n)')")
	if p := alloyDBPlan(ctx, t, pg, "EXPLAIN SELECT * FROM t WHERE n = 3"); !strings.Contains(p, "btree_t_n") {
		t.Errorf("hypopg's index is not in the plan:\n%s", p)
	}
	// pg_bigm and rum indexes.
	alloyDBExec(ctx, t, pg, "CREATE INDEX t_bigm ON t USING gin (v gin_bigm_ops)", "CREATE INDEX t_rum ON t USING rum (body rum_tsvector_ops)")
	if n := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM t WHERE v LIKE likequery((SELECT substr(v, 3, 4) FROM t WHERE id = 7))"); n == "0" {
		t.Error("pg_bigm's LIKE found nothing")
	}
	if id := alloyDBScalar(ctx, t, pg, "SELECT id::text FROM t WHERE body @@ to_tsquery('english', 'fox') ORDER BY body <=> to_tsquery('english', 'fox') LIMIT 1"); id == "" {
		t.Error("rum's ranked search found nothing")
	}
	// pg_ivm: an incrementally maintained view follows an insert.
	alloyDBExec(ctx, t, pg, "SELECT pgivm.create_immv('t_immv', 'SELECT n, count(*) FROM t GROUP BY n')")
	before := alloyDBScalar(ctx, t, pg, "SELECT count::text FROM t_immv WHERE n = 3")
	alloyDBExec(ctx, t, pg, "INSERT INTO t VALUES (5000, 'x', NULL, 3)")
	if after := alloyDBScalar(ctx, t, pg, "SELECT count::text FROM t_immv WHERE n = 3"); after == before {
		t.Errorf("pg_ivm's view stayed at %s after an insert", after)
	}
	// pg_partman: a daily partition set.
	alloyDBExec(ctx, t, pg, "CREATE TABLE events (id bigint, at timestamptz NOT NULL) PARTITION BY RANGE (at)",
		"SELECT create_parent('public.events', 'at', '1 day')")
	if n := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM pg_inherits WHERE inhparent = 'events'::regclass"); n == "0" {
		t.Error("pg_partman made no partitions")
	}
	// pgtt: a global temporary table.
	alloyDBExec(ctx, t, pg, "LOAD 'pgtt'", "CREATE /*GLOBAL*/ TEMPORARY TABLE gtt (a int)")
	if n := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM pgtt_schema.pg_global_temp_tables WHERE relname = 'gtt'"); n != "1" {
		t.Errorf("pgtt has %s global temporary tables gtt", n)
	}
	// plproxy: a call run on the server over its socket.
	alloyDBExec(ctx, t, pg, `CREATE FUNCTION px() RETURNS int AS $$ CONNECT 'dbname=postgres host=/var/run/postgresql user=postgres'; SELECT 7; $$ LANGUAGE plproxy`)
	if v := alloyDBScalar(ctx, t, pg, "SELECT px()::text"); v != "7" {
		t.Errorf("plproxy: %s", v)
	}
	// temporal_tables: an update kept in the history table.
	alloyDBExec(ctx, t, pg, "CREATE TABLE emp (id int, sys_period tstzrange NOT NULL DEFAULT tstzrange(now(), null))", "CREATE TABLE emp_history (LIKE emp)",
		"CREATE TRIGGER versioning BEFORE INSERT OR UPDATE OR DELETE ON emp FOR EACH ROW EXECUTE PROCEDURE versioning('sys_period', 'emp_history', true)",
		"INSERT INTO emp VALUES (1)", "UPDATE emp SET id = 2")
	if n := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM emp_history"); n != "1" {
		t.Errorf("temporal_tables kept %s rows", n)
	}
	// tds_fdw: a server of its wrapper.
	alloyDBExec(ctx, t, pg, "CREATE SERVER mssql FOREIGN DATA WRAPPER tds_fdw OPTIONS (servername '127.0.0.1', port '1433')")
	// pg_squeeze: a table squeezed (it decodes the table's WAL).
	alloyDBExec(ctx, t, pg, "DELETE FROM t WHERE id % 2 = 0", "SELECT squeeze.squeeze_table('public', 't', null)")
	// pg_stat_statements: 1.10's columns where its version is 1.10.
	if want["pg_stat_statements"] == "1.10" {
		if n := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM pg_attribute WHERE attrelid = 'pg_stat_statements'::regclass AND attname = 'blk_read_time'"); n != "1" {
			t.Error("pg_stat_statements 1.10 has no blk_read_time")
		}
	}

	// The logical decoding plugins.
	alloyDBExec(ctx, t, pg, "SELECT pg_create_logical_replication_slot('w2j', 'wal2json')",
		"SELECT pg_create_logical_replication_slot('dbufs', 'decoderbufs')", "INSERT INTO t VALUES (6000, 'y', NULL, 1)")
	if n := alloyDBScalar(ctx, t, pg, `SELECT count(*)::text FROM pg_logical_slot_get_changes('w2j', NULL, NULL) WHERE data LIKE '%"table":"t"%'`); n == "0" {
		t.Error("wal2json decoded no change to t")
	}
	if n := alloyDBScalar(ctx, t, pg, "SELECT count(*)::text FROM pg_logical_slot_get_binary_changes('dbufs', NULL, NULL)"); n == "0" {
		t.Error("decoderbufs decoded no change")
	}
	alloyDBExec(ctx, t, pg, "SELECT pg_drop_replication_slot('w2j')", "SELECT pg_drop_replication_slot('dbufs')")

	// alloydbsuperuser's members create extensions; other users do not.
	for id, roles := range map[string][]string{"member": {"alloydbsuperuser"}, "outsider": nil} {
		if _, err := c.CreateUser(ctx, &alloydbpb.CreateUserRequest{Parent: cl.GetName(), UserId: id, User: &alloydbpb.User{
			UserType: alloydbpb.User_ALLOYDB_BUILT_IN, Password: id + "-pw", DatabaseRoles: roles}}); err != nil {
			t.Fatal(err)
		}
	}
	alloyDBExec(ctx, t, pg, "GRANT CREATE ON DATABASE postgres TO outsider", "DROP EXTENSION pgrowlocks, pg_buffercache, citext, pg_freespacemap")
	member := alloyDBConn(ctx, t, d, primary.GetName(), "member", "member-pw")
	if m := alloyDBScalar(ctx, t, pg, "SELECT pg_has_role('member', 'alloydbsuperuser', 'MEMBER')::text || ' ' || coalesce((SELECT string_agg(r.rolname, ',') "+
		"FROM pg_auth_members a JOIN pg_roles r ON r.oid = a.roleid JOIN pg_roles u ON u.oid = a.member WHERE u.rolname = 'member'), '')"); m != "true alloydbsuperuser" {
		t.Errorf("member's roles: %s", m)
	}
	alloyDBExec(ctx, t, member, "CREATE EXTENSION pgrowlocks", "CREATE EXTENSION pg_buffercache", "LOAD 'auto_explain'", "LOAD 'pg_hint_plan'")
	if o := alloyDBScalar(ctx, t, member, "SELECT extowner::regrole::text FROM pg_extension WHERE extname = 'pgrowlocks'"); o != "member" {
		t.Errorf("pgrowlocks's owner %s, want member", o)
	}
	// PostGIS's and pgRouting's control files are trusted too (#2310's
	// image), so a member creates them as well.
	alloyDBExec(ctx, t, member, "CREATE EXTENSION postgis", "CREATE EXTENSION pgrouting")
	if o := alloyDBScalar(ctx, t, member, "SELECT coalesce(string_agg(extname || '=' || extowner::regrole::text, ',' ORDER BY extname), '') FROM pg_extension WHERE extname IN ('postgis', 'pgrouting')"); o != "pgrouting=member,postgis=member" {
		t.Errorf("PostGIS's and pgRouting's owners: %s, want member", o)
	}
	if v := alloyDBScalar(ctx, t, pg, "SELECT coalesce(string_agg(name, ',' ORDER BY name), '') FROM pg_available_extension_versions WHERE name IN ("+
		"'postgis', 'postgis_raster', 'postgis_sfcgal', 'postgis_tiger_geocoder', 'postgis_topology', 'address_standardizer', 'address_standardizer_data_us', 'pgrouting') AND NOT trusted"); v != "" {
		t.Errorf("PostGIS's extensions not trusted: %s", v)
	}
	if v := alloyDBScalar(ctx, t, member, "SHOW pg_hint_plan.enable_hint"); v != "on" {
		t.Errorf("pg_hint_plan after a member's LOAD: %s", v)
	}
	// postgis_tiger_geocoder (#2320): its control file says superuser =
	// false, so its script runs as the member, and its ALTER DATABASE
	// postgres SET search_path, in a database the member does not own,
	// works for this extension's script alone. A new session has tiger on
	// its search_path and geocodes an address against TIGER rows the
	// member owns the tables of; the member's own ALTER DATABASE is still
	// refused, and so is a user without alloydbsuperuser.
	alloyDBExec(ctx, t, member, "CREATE EXTENSION postgis_tiger_geocoder CASCADE")
	if o := alloyDBScalar(ctx, t, pg, "SELECT extversion || ' ' || extowner::regrole::text FROM pg_extension WHERE extname = 'postgis_tiger_geocoder'"); o != "3.6.4 member" {
		t.Errorf("postgis_tiger_geocoder: %s, want 3.6.4 member", o)
	}
	if s := alloyDBScalar(ctx, t, pg, "SELECT coalesce(array_to_string(setconfig, ';'), '') FROM pg_db_role_setting WHERE setdatabase = (SELECT oid FROM pg_database WHERE datname = 'postgres') AND setrole = 0"); s != `search_path="$user", public, tiger` {
		t.Errorf("postgres's settings after postgis_tiger_geocoder: %q", s)
	}
	_ = member.Close(ctx)
	member = alloyDBConn(ctx, t, d, primary.GetName(), "member", "member-pw")
	alloyDBExec(ctx, t, member,
		"INSERT INTO tiger.state (statefp, stusps, name) VALUES ('25', 'MA', 'Massachusetts')",
		"INSERT INTO tiger.zip_state (zip, stusps, statefp) VALUES ('02109', 'MA', '25')",
		"INSERT INTO tiger.place (statefp, placefp, plcidfp, name) VALUES ('25', '07000', '2507000', 'Boston')",
		"INSERT INTO tiger.faces (tfid, statefp, countyfp, placefp) VALUES (1, '25', '025', '07000')",
		"INSERT INTO tiger.edges (statefp, countyfp, tlid, tfidl, tfidr, mtfcc, fullname, the_geom) VALUES ('25', '025', 1, 1, 1, 'S1400', 'Devonshire Pl', "+
			"ST_GeomFromText('MULTILINESTRING((-71.0570 42.3590, -71.0560 42.3600))', 4269))",
		"INSERT INTO tiger.featnames (tlid, fullname, name, suftypabrv, mtfcc, statefp) VALUES (1, 'Devonshire Pl', 'Devonshire', 'Pl', 'S1400', '25')",
		"INSERT INTO tiger.addr (tlid, fromhn, tohn, side, zip, statefp) VALUES (1, '1', '99', 'L', '02109', '25')")
	if g := alloyDBScalar(ctx, t, member, "SELECT g.rating || ' ' || pprint_addy(g.addy) || ' ' || round(ST_X(g.geomout)::numeric, 4) || ' ' || round(ST_Y(g.geomout)::numeric, 4) "+
		"FROM geocode('1 Devonshire Place, Boston, MA 02109', 1) g"); g != "0 1 Devonshire Pl, Boston, MA 02109 -71.0571 42.3591" {
		t.Errorf("geocode: %q", g)
	}
	if n := alloyDBScalar(ctx, t, member, "SELECT pprint_addy(normalize_address('1 Devonshire Place, Boston, MA 02109'))"); n != "1 Devonshire Pl, Boston, MA 02109" {
		t.Errorf("normalize_address: %q", n)
	}
	if _, err := member.Exec(ctx, "ALTER DATABASE postgres SET search_path = public"); err == nil || !strings.Contains(err.Error(), "must be owner of database") {
		t.Errorf("a member's own ALTER DATABASE postgres SET search_path: %v, want it refused", err)
	}
	outsider := alloyDBConn(ctx, t, d, primary.GetName(), "outsider", "outsider-pw")
	for _, q := range []string{"CREATE EXTENSION citext", "CREATE EXTENSION pg_freespacemap", "LOAD 'auto_explain'", "CREATE EXTENSION postgis_tiger_geocoder CASCADE"} {
		if _, err := outsider.Exec(ctx, q); err == nil || !strings.Contains(err.Error(), "not allowed") && !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("%s by a user without alloydbsuperuser: %v, want it refused", q, err)
		}
	}
	// Round 4: the page's extensions alone, each contrib module at work,
	// and pg_prewarm's and shared_preload_libraries' limits.
	t.Run("page-only", func(t *testing.T) { alloyDBCheckPageOnly(ctx, t, c, pg, primary.GetName(), version) })
	// Round 5: auto_explain's plans, as its flags have it write them, in
	// postgres.log.
	t.Run("auto_explain", func(t *testing.T) {
		h := h.For(t)
		alloyDBCheckAutoExplain(t, h, explained, unexplained)
	})
}

// alloyDBRows are q's rows of two text columns.
func alloyDBRows(ctx context.Context, t *testing.T, pg *pgx.Conn, q string) [][2]string {
	t.Helper()
	rows, err := pg.Query(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) ([2]string, error) {
		var kv [2]string
		err := r.Scan(&kv[0], &kv[1])
		return kv, err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// alloyDBPlan is EXPLAIN q's text.
func alloyDBPlan(ctx context.Context, t *testing.T, pg *pgx.Conn, q string) string {
	t.Helper()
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

// alloyDBVersionAfter is whether a is a later dotted version than b; a
// part that is not a number compares as not later.
func alloyDBVersionAfter(a, b string) bool {
	x, y := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(x) || i < len(y); i++ {
		var p, q int
		if i < len(x) {
			if _, err := fmt.Sscanf(x[i], "%d", &p); err != nil || fmt.Sprint(p) != x[i] {
				return false
			}
		}
		if i < len(y) {
			if _, err := fmt.Sscanf(y[i], "%d", &q); err != nil || fmt.Sprint(q) != y[i] {
				return false
			}
		}
		if p != q {
			return p > q
		}
	}
	return false
}

// TestAlloyDBExtensions2311Postgres14 (#2311): PostgreSQL 14's page
// extensions, contrib versions, plugins and CREATE EXTENSION rights.
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/CreateUser, google.logging.v2.LoggingServiceV2/ListLogEntries
func TestAlloyDBExtensions2311Postgres14(t *testing.T) {
	alloyDBCheck2311(t, New(t), alloydbpb.DatabaseVersion_POSTGRES_14, false)
}

// TestAlloyDBExtensions2311Postgres15 (#2311): PostgreSQL 15's.
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/CreateUser, google.logging.v2.LoggingServiceV2/ListLogEntries
func TestAlloyDBExtensions2311Postgres15(t *testing.T) {
	alloyDBCheck2311(t, New(t), alloydbpb.DatabaseVersion_POSTGRES_15, false)
}

// TestAlloyDBExtensions2311Postgres16 (#2311): PostgreSQL 16's, the
// flagged extensions refused until UpdateInstance sets their flags.
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/UpdateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/CreateUser, google.logging.v2.LoggingServiceV2/ListLogEntries
func TestAlloyDBExtensions2311Postgres16(t *testing.T) {
	alloyDBCheck2311(t, New(t), alloydbpb.DatabaseVersion_POSTGRES_16, true)
}

// TestAlloyDBExtensions2311Postgres17 (#2311): PostgreSQL 17's.
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/CreateUser, google.logging.v2.LoggingServiceV2/ListLogEntries
func TestAlloyDBExtensions2311Postgres17(t *testing.T) {
	alloyDBCheck2311(t, New(t), alloydbpb.DatabaseVersion_POSTGRES_17, false)
}

// TestAlloyDBExtensions2311Postgres18 (#2311): PostgreSQL 18's.
// covers: google.cloud.alloydb.v1.AlloyDBAdmin/CreateCluster, google.cloud.alloydb.v1.AlloyDBAdmin/CreateInstance, google.cloud.alloydb.v1.AlloyDBAdmin/CreateUser, google.logging.v2.LoggingServiceV2/ListLogEntries
func TestAlloyDBExtensions2311Postgres18(t *testing.T) {
	alloyDBCheck2311(t, New(t), alloydbpb.DatabaseVersion_POSTGRES_18, false)
}
