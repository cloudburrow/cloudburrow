package components

import (
	"sort"
	"strings"
)

// Only the page's extensions (#2311, round 4). Google's extensions page
// (docs.cloud.google.com/alloydb/docs/reference/extensions, re-read
// 2026-12-02, "Last updated 2026-12-01") says "The following table lists
// all of the extensions supported by AlloyDB". The version's PostgreSQL
// image has more: the contrib modules the page leaves out (adminpack,
// dict_xsyn, file_fdw, old_snapshot, pg_surgery, pg_walinspect, seg, xml2,
// pg_logicalinspect on 18, ...), the procedural languages plperl,
// plpython3u and pltcl and their transforms, and pglogical's
// pglogical_origin. The extensions image's last layer removes the control
// file and scripts of every extension the page does not list, so
// pg_available_extensions has the page's extensions alone and CREATE
// EXTENSION of another answers PostgreSQL's "is not available". The
// libraries stay: some are not extensions (auto_explain, test_decoding,
// the plugins), and none can be made without its control file. The
// images built over this one (PostGIS's, plv8 and rdkit's, pgAudit's,
// google_ml_integration's) add only extensions the page lists, or that
// Google documents on its own pages (AlloyDBGoogleDocumentedExtensions).
// UNVERIFIED (re-read 2026-12-02): whether AlloyDB's
// pg_available_extensions leaves out the extensions it does not support,
// and the wording of its refusal; Google shows neither.

// AlloyDBPageExtensions are the extensions Google's page lists, on any
// database version (postgresql-hll's extension is hll, pgRouting's
// pgrouting; PostGIS's seven are the page's "PostGIS extensions").
// auto_explain is on the page too, but it is a library to LOAD, with no
// control file.
var AlloyDBPageExtensions = []string{
	// AlloyDB-specific.
	"alloydb_scann", "google_columnar_engine", "google_db_advisor", "google_ml_integration", "google_plan_management",
	"parameterized_secure_views",
	// Foreign data wrappers.
	"bigquery_fdw", "external_search_fdw", "oracle_fdw", "postgres_fdw", "tds_fdw",
	// Data types.
	"citext", "cube", "hstore", "ip4r", "isn", "lo", "ltree", "hll",
	// Languages.
	"plpgsql", "plproxy", "plv8",
	// Miscellaneous.
	"amcheck", "anon", "autoinc", "bloom", "btree_gin", "btree_gist", "dblink", "dict_int", "earthdistance",
	"fuzzystrmatch", "hypopg", "insert_username", "intagg", "intarray", "moddatetime", "orafce", "pageinspect",
	"pg_background", "pg_bigm", "pg_buffercache", "pg_cron", "pg_freespacemap", "pg_hint_plan", "pg_ivm", "pg_partman",
	"pg_prewarm", "pg_proctab", "pg_repack", "pg_similarity", "pg_squeeze", "pg_stat_statements", "pg_textsearch",
	"pg_trgm", "pg_visibility", "pg_wait_sampling", "pgaudit", "pgcrypto", "pgfincore", "pglogical", "pgrowlocks",
	"pgrouting", "pgstattuple", "pgtap", "pgtt", "prefix", "rdkit", "refint", "rum", "sslinfo", "tablefunc", "tcn",
	"temporal_tables", "tsm_system_rows", "tsm_system_time", "unaccent", "uuid-ossp", "vector",
	// PostGIS's.
	"postgis", "postgis_raster", "postgis_sfcgal", "postgis_tiger_geocoder", "postgis_topology", "address_standardizer",
	"address_standardizer_data_us",
}

// AlloyDBGoogleDocumentedExtensions are extensions Google's other AlloyDB
// pages tell you to CREATE that the extensions page does not list:
// parameterized_views, which "Manage application data security using
// parameterized secure views" creates (#2317), and vector_assist (#2317).
var AlloyDBGoogleDocumentedExtensions = []string{"parameterized_views", "vector_assist"}

// alloyDBListedExtensions is the extensions image's keep list: the page's
// and those Google documents elsewhere, sorted, space-separated.
func alloyDBListedExtensions() string {
	names := append(append([]string{}, AlloyDBPageExtensions...), AlloyDBGoogleDocumentedExtensions...)
	sort.Strings(names)
	return strings.Join(names, " ")
}

// alloyDBPageOnlyArgs are the build argument of the page-only layer.
func alloyDBPageOnlyArgs() []string {
	return []string{"ALLOYDB_EXT_LISTED=" + alloyDBListedExtensions()}
}

// alloyDBPageOnlyRun removes every extension the page does not list: its
// control file, its scripts, and its secondary control files
// (name--version.control). It prints what it removed, and fails when an
// extension it keeps is one #2302's or #2311's layers were to build and
// is missing (a build that lost one would otherwise pass unnoticed).
const alloyDBPageOnlyRun = `ARG ALLOYDB_EXT_LISTED
RUN set -eu; \
    ext="$(pg_config --sharedir)/extension"; \
    removed=""; \
    for ctl in "$ext"/*.control; do \
      n="$(basename "$ctl" .control)"; \
      case "$n" in *--*) continue ;; esac; \
      case " $ALLOYDB_EXT_LISTED " in *" $n "*) continue ;; esac; \
      rm -f "$ctl" "$ext/$n--"*.sql "$ext/$n--"*.control; \
      removed="$removed $n"; \
    done; \
    echo "not on AlloyDB's extensions page, removed:$removed"; \
    for n in plpgsql pg_cron pglogical vector pg_hint_plan pgcrypto anon hll tds_fdw uuid-ossp; do \
      test -f "$ext/$n.control"; \
    done
`

// alloyDBNoAutoprewarm and alloyDBPrewarmLibrary turn pg_prewarm's
// automatic prewarming off on every server. pg_prewarm "is supported for
// manual prewarming by calling its functions directly. You can't enable
// or configure automatic prewarming features, because you can't configure
// the shared_preload_libraries or pg_prewarm.autoprewarm parameters in
// AlloyDB" (the extensions page). pg_prewarm defines
// pg_prewarm.autoprewarm only when it is preloaded; loaded in a session
// instead, its autoprewarm stays on, and autoprewarm_start_worker()
// starts the prewarming worker. So every server preloads the library with
// the setting off: no worker starts with the server, and
// autoprewarm_start_worker() answers "autoprewarm is disabled", while
// pg_prewarm() itself works. Neither is a flag (reference/database-flags
// lists neither; shared_preload_libraries is system-managed,
// alloydb.systemManagedFlags). UNVERIFIED (re-read 2026-12-02): how
// AlloyDB itself keeps automatic prewarming off.
const (
	alloyDBNoAutoprewarm  = "pg_prewarm.autoprewarm=off"
	alloyDBPrewarmLibrary = "pg_prewarm"
)
