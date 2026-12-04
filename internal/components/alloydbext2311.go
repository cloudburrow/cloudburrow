package components

import (
	_ "embed"
	"encoding/base64"
	"sort"
	"strings"
)

// The rest of AlloyDB's extensions page on the PostgreSQL engine (#2311).
// Google's page (docs.cloud.google.com/alloydb/docs/reference/extensions,
// re-read 2026-11-30, "Last updated 2026-11-17") lists each extension's
// "Latest supported version" and says "All of these extensions are
// available on every AlloyDB instance". The extensions image
// (AlloyDBExtBuild) adds, after #2302's, each third-party release below
// at the page's version, built from its source archive pinned by hash:
//
//	anon 1.3.2, hypopg 1.3.2, ip4r 2.4, orafce 4.13, pg_background 1.4,
//	pg_bigm 1.2, pg_ivm 1.11, pg_partman 5.4.3, pg_proctab 0.0.10,
//	pg_repack 1.5.3, pg_similarity 1.0, pg_squeeze 1.9,
//	pg_wait_sampling 1.1, pgfincore 1.4, pgtap 1.3.4, pgtt 4.6.0,
//	plproxy 2.12.0, postgresql-hll (hll) 2.20, prefix 1.2.0, rum 1.3,
//	temporal_tables 1.2.2, tds_fdw 2.0.5,
//
// and the logical decoding plugins wal2json and decoderbufs ("AlloyDB
// supports the following plugins used by the pglogical extension"; they
// are plugins, not extensions, so decoderbufs' control file is left out).
//
// Where no release of Google's version builds on every PostgreSQL version
// 14 to 18, the library is the next release's and the extension's SQL is
// Google's version's, which its library still serves (each C function the
// older script names is in the newer library): hypopg's 1.3.2 is a
// version its repository's master had between 1.3.1 and 1.4.0 (the
// commit before "Start working on version 1.4.0"), whose C does not build
// on 16 and later, so the library is 1.4.5's and the SQL that commit's;
// pg_ivm 1.11 does not build on 18, so the library is 1.12's with its
// 1.11 scripts. pg_background's v1.5 tag, the first that builds on 18,
// still makes 1.4; pg_similarity's 1.0 is the last commit before the page
// (2025-05-29), its 2013 tag building on none of 16 to 18; pg_proctab's
// 0.0.10 and pgfincore's 1.4 are untagged, so they are the last commits
// at those versions (pg_proctab's builds on 17, pgfincore's on 18).
//
// Contrib modules: the page lists one version for each, which is
// PostgreSQL 15's contrib. A server of 16 to 18 makes the page's version,
// its control file's default_version lowered to it and the update
// scripts past it removed, as #2302 did for pgcrypto on 18, so ALTER
// EXTENSION UPDATE cannot go past Google's "latest supported version"
// either (AlloyDBContribCaps). PostgreSQL 14's contrib is older than the
// page for btree_gist (1.6), pageinspect (1.9) and pg_stat_statements
// (1.9), so 14's image builds those three from PostgreSQL 15's contrib
// (alloydbcontrib14.go). UNVERIFIED (re-read 2026-12-01): that AlloyDB's
// 14 and 16 to 18 servers make the page's contrib versions; the page
// gives one version for every database version, and AlloyDB Omni's pages
// give none.
//
// plv8 3.2.3 and rdkit 4.8.0 are built into an image over the PostGIS
// image (AlloyDBPLV8RDKitBuild, #2315). Not built: oracle_fdw 1.2 (it
// needs Oracle's Instant
// Client, under Oracle's licence, which only the user may accept).
// AlloyDB's own, whose source Google does not publish, are CloudBurrow's,
// built into the google_ml_integration image (alloydbgoogle/, #2317):
// alloydb_scann, google_columnar_engine, google_db_advisor, bigquery_fdw,
// google_plan_management, parameterized_views (with
// parameterized_secure_views, the extensions page's name for it) and
// external_search_fdw (17 and 18).
//
// Every source is under a licence that lets it be downloaded and
// compiled into the local image, as PostGIS's (#2310) is; none is in this
// repository, which has only the archives' addresses and hashes:
// PostgreSQL licence (anon, hypopg, ip4r, pg_bigm, pg_ivm, pg_partman,
// pg_wait_sampling, pgtap, prefix, rum, tds_fdw, pg_squeeze), BSD
// (pg_proctab, pg_repack, pg_similarity, pgfincore, temporal_tables,
// wal2json), 0BSD (orafce), ISC (pgtt, plproxy), Apache-2.0 (hll), MIT
// (decoderbufs) and GPL-3.0 (pg_background). tds_fdw links alpine's
// FreeTDS and decoderbufs its protobuf-c, which stay in the image.
//
// CREATE EXTENSION: "Only database users who are members of the
// alloydbsuperuser role can run the CREATE EXTENSION command". Every
// extension the page lists is marked trusted in its control file, so a
// member who is not PostgreSQL's superuser creates even those PostgreSQL
// reserves to superusers (as google_ml_integration's is, #2285), and
// CloudBurrow's alloydb_extensions library (alloydbext2311.c.in), preloaded
// on every server, refuses CREATE EXTENSION to a role that is not a
// member, and an extension whose flag is off to anyone: anon
// (alloydb.enable_anon), pg_bigm (alloydb.enable_pg_bigm), pg_squeeze
// (alloydb.enable_pg_squeeze) and pg_wait_sampling
// (alloydb.enable_pg_wait_sampling), "Before you can use CREATE EXTENSION
// to enable this extension, you must first set the database flag ... to
// the value on". It also lets a member "use the command LOAD
// 'auto_explain'" and LOAD 'pg_hint_plan' "to load this extension for one
// session", which PostgreSQL allows superusers alone.
// postgis_tiger_geocoder's control file says superuser = false, so its
// script runs as the member, and its ALTER DATABASE ... SET search_path
// needs the database's owner: the hook runs that one statement (the
// current database, search_path with tiger appended) as the bootstrap
// superuser while a member's CREATE or ALTER EXTENSION runs the script
// (#2320; UNVERIFIED, re-read 2026-11-30 at docs.cloud.google.com/alloydb/docs/reference/extensions: how AlloyDB allows it).

//go:embed alloydbext2311.c.in
var alloyDBExtHook string

// alloyDBMoreExtReleases are #2311's source archives by name: the
// extensions, Google's versions, and the logical decoding plugins.
var alloyDBMoreExtReleases = map[string]ExtRelease{
	"anon":             {"gitlab.com/dalibo/postgresql_anonymizer", "1.3.2", "4a7238e71cf6ea4cf492cdc4bd3fd9b76bbdc4053d5dd696ba3fe1fa2ab3c318"},
	"hypopg":           {"HypoPG/hypopg", "1.4.5", "9d1981af0c55ac75ab4e2648e0050ee626c1af4c68b24259e3c744ff5211ce49"},
	"hypopg_sql":       {"HypoPG/hypopg", "1a5766274d40525ea8d4a994cd739b1f5ecfb5a2", "ce46a139f7cba4bfc7e4aa827bb91b494648816a922efe8877320fe22935ba95"},
	"ip4r":             {"RhodiumToad/ip4r", "2.4.3", "b49157a38b520c919a327637bfa6478b9985d9ec7c78b47c68595ba0271371a1"},
	"orafce":           {"orafce/orafce", "VERSION_4_13_5", "abc9ebe18c19a4bc0bf5761ed54795365691efc8aa997e737d0be4b2dfd279cd"},
	"pg_background":    {"vibhorkum/pg_background", "v1.5", "a898417576be779deee9e001d14c4988708062b6993047bc885a5abb8bbdb110"},
	"pg_bigm":          {"pgbigm/pg_bigm", "v1.2-20250903", "4d4fb48161e3f9e99207851299379c83b3e5d1d3c1a07c35f6a3153d577b3142"},
	"pg_ivm":           {"sraoss/pg_ivm", "v1.12", "29ecb5754e2507bac95210ac7e9a29869471f1b8c9872acfd3786f4666c0fbf3"},
	"pg_partman":       {"pgpartman/pg_partman", "v5.4.3", "c52e3b8cf80d306468f48fbdb1905e4c2574bf8362240af57aebbbf9e18c6fe2"},
	"pg_proctab":       {"markwkm/pg_proctab", "2dd5bde351a895b76471e92456a89afe97db78be", "8428fc6ac29232afa4bf1eb21332ff45df38dcdaf48f1bb56202380a3a94f3c7"},
	"pg_repack":        {"reorg/pg_repack", "ver_1.5.3", "9439892c0b7c7575677f61133e5692f3e8cfd5c6688c5db4fb202320c668c745"},
	"pg_similarity":    {"eulerto/pg_similarity", "33b022d57231dfd067aa6cef501777714de5c73e", "23a83146700d6f8635a529a9321dfce1843cfb3aa083933796d5fde249d2c883"},
	"pg_squeeze":       {"cybertec-postgresql/pg_squeeze", "REL1_9_6", "aca998bff37dbf75a2c8429d6a4275e4b64c0bfbc1032667a667435c83ef2f1e"},
	"pg_wait_sampling": {"postgrespro/pg_wait_sampling", "v1.1.11", "7ecd40b02292cfa1ff43efe27c9742fc107f8b51ff8522f0f021067f8d5e8d95"},
	"pgfincore":        {"klando/pgfincore", "4a41bb2fb00ee7c63432aa57f58e93bf1829fa3b", "d438a754acdba96a21ffed068401da3fe21a5ebc802a700fdf21bed224f71737"},
	"pgtap":            {"theory/pgtap", "v1.3.4", "d2c951afb296a001d21785611a8e966e3f8fa3f5bfbd929396a5130c0152f314"},
	"pgtt":             {"darold/pgtt", "v4.6", "9d70ebaa0ef091990dd6ec1446e0e7b894507718249cbf07eaaedf384b66bcbe"},
	"plproxy":          {"plproxy/plproxy", "v2.12.0", "32f6771dbc6aaa06ebaa4f51dde9314f92621a557bcb4a5f4ba68d728f3d37f1"},
	"hll":              {"citusdata/postgresql-hll", "v2.20", "c78c7bde66bfd3b5873db85baf481cc798513ce87a5e3685625c8ad55b5be1ca"},
	"prefix":           {"dimitri/prefix", "v1.2.11", "3ed7588cfb2f1c7a29b6a682a4bc4fc3d7a4b4c8dbacae04f4b4aea01fc5eed9"},
	"rum":              {"postgrespro/rum", "1.3.15", "e79b3a67df9821bc0d86fd463dac7249f1729d9dd04f77db767e2815098247b8"},
	"temporal_tables":  {"arkhipov/temporal_tables", "v1.2.2", "85517266748a438ab140147cb70d238ca19ad14c5d7acd6007c520d378db662e"},
	"tds_fdw":          {"tds-fdw/tds_fdw", "v2.0.5", "66c67152e72868ae45f3b4be18d81223eb76f7fc2092bd7c4e68eecffe704250"},
	"wal2json":         {"eulerto/wal2json", "wal2json_2_6", "18b4bdec28c74a8fc98a11c72de38378a760327ef8e5e42e975b0029eb96ba0d"},
	"decoderbufs":      {"debezium/postgres-decoderbufs", "v3.7.1.Final", "d39797d2e1de0f1c8e9aac1513b889d8b7a53a3791c3608476f2283445140dca"},
}

// AlloyDBMoreExtVersions are #2311's extensions at Google's versions, on
// every database version: pg_extension's extversion after CREATE
// EXTENSION, which for each is the page's.
var AlloyDBMoreExtVersions = map[string]string{
	"anon": "1.3.2", "hypopg": "1.3.2", "ip4r": "2.4", "orafce": "4.13", "pg_background": "1.4", "pg_bigm": "1.2",
	"pg_ivm": "1.11", "pg_partman": "5.4.3", "pg_proctab": "0.0.10", "pg_repack": "1.5.3", "pg_similarity": "1.0",
	"pg_squeeze": "1.9", "pg_wait_sampling": "1.1", "pgfincore": "1.4", "pgtap": "1.3.4", "pgtt": "4.6.0",
	"plproxy": "2.12.0", "hll": "2.20", "prefix": "1.2.0", "rum": "1.3", "temporal_tables": "1.2.2", "tds_fdw": "2.0.5",
}

// AlloyDBContribVersions are the PostgreSQL contrib modules the page
// lists, at its versions.
var AlloyDBContribVersions = map[string]string{
	"amcheck": "1.3", "autoinc": "1.0", "bloom": "1.0", "btree_gin": "1.3", "btree_gist": "1.7", "citext": "1.6",
	"cube": "1.5", "dblink": "1.2", "dict_int": "1.0", "earthdistance": "1.1", "fuzzystrmatch": "1.1", "hstore": "1.8",
	"insert_username": "1.0", "intagg": "1.1", "intarray": "1.5", "isn": "1.2", "lo": "1.1", "ltree": "1.2",
	"moddatetime": "1.0", "pageinspect": "1.11", "pg_buffercache": "1.3", "pg_freespacemap": "1.2", "pg_prewarm": "1.2",
	"pg_stat_statements": "1.10", "pg_trgm": "1.6", "pg_visibility": "1.2", "pgcrypto": "1.3", "pgrowlocks": "1.2",
	"pgstattuple": "1.5", "plpgsql": "1.0", "postgres_fdw": "1.1", "refint": "1.0", "sslinfo": "1.2", "tablefunc": "1.0",
	"tcn": "1.0", "tsm_system_rows": "1.0", "tsm_system_time": "1.0", "unaccent": "1.1", "uuid-ossp": "1.1",
}

// AlloyDBContribCaps are the contrib modules whose version of version's
// contrib is past the page's, at the page's version, which the image
// lowers them to: PostgreSQL 16's earthdistance, fuzzystrmatch,
// pageinspect and pg_buffercache, 17's amcheck, ltree and
// pg_stat_statements too, and 18's btree_gist, citext, isn, lo,
// pg_freespacemap, postgres_fdw and pgcrypto as well.
func AlloyDBContribCaps(version string) map[string]string {
	var names []string
	switch version {
	case "POSTGRES_18":
		names = append(names, "btree_gist", "citext", "isn", "lo", "pg_freespacemap", "postgres_fdw", "pgcrypto")
		fallthrough
	case "POSTGRES_17":
		names = append(names, "amcheck", "ltree", "pg_stat_statements")
		fallthrough
	case "POSTGRES_16":
		names = append(names, "earthdistance", "fuzzystrmatch", "pageinspect", "pg_buffercache")
	}
	caps := map[string]string{}
	for _, n := range names {
		caps[n] = AlloyDBContribVersions[n]
	}
	return caps
}

// AlloyDBContribWant are the page's contrib modules' versions on
// version's server: the page's on every version, 14's three older ones
// built from 15's contrib (alloyDBContrib14Args).
func AlloyDBContribWant(version string) map[string]string {
	want := map[string]string{}
	for n, v := range AlloyDBContribVersions {
		want[n] = v
	}
	return want
}

// alloyDBExtTrusted are the extensions the image marks trusted, so that
// alloydbsuperuser's members create them: every one the page lists that
// the image has (one it lacks on a version, pg_textsearch on 14 to 16, is
// passed over).
func alloyDBExtTrusted() string {
	names := []string{"pg_cron", "pg_hint_plan", "pglogical", "vector", "pg_textsearch"}
	for n := range AlloyDBContribVersions {
		names = append(names, n)
	}
	for n := range AlloyDBMoreExtVersions {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, " ")
}

// alloyDBMoreExtArgs are the build arguments of #2311's RUN: the
// archives, the versions to lower extensions to (hypopg's and pg_ivm's,
// and version's contrib caps), the extensions to mark trusted, the
// hook's C source, the server release's auto_explain.c Query insights'
// library is built from (alloyDBInsightsExplainArgs) and, on 14, 15's
// contrib (alloyDBContrib14Args).
func alloyDBMoreExtArgs(version string) []string {
	var src []string
	for _, n := range sortedReleaseNames(alloyDBMoreExtReleases) {
		r := alloyDBMoreExtReleases[n]
		src = append(src, n+"="+r.URL()+"@"+r.SHA256)
	}
	caps := map[string]string{"hypopg": "1.3.2", "pg_ivm": "1.11"}
	for n, v := range AlloyDBContribCaps(version) {
		caps[n] = v
	}
	var cs []string
	for n, v := range caps {
		cs = append(cs, n+"="+v)
	}
	sort.Strings(cs)
	args := []string{"ALLOYDB_EXT_SOURCES=" + strings.Join(src, " "), "ALLOYDB_EXT_CAPS=" + strings.Join(cs, " "),
		"ALLOYDB_EXT_TRUSTED=" + alloyDBExtTrusted(), "ALLOYDB_EXT_HOOK=" + base64.StdEncoding.EncodeToString([]byte(alloyDBExtHook))}
	args = append(args, alloyDBInsightsExplainArgs(version)...)
	return append(args, alloyDBContrib14Args(version)...)
}

func sortedReleaseNames(m map[string]ExtRelease) []string {
	var out []string
	for n := range m {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// alloyDBMoreExtRun is #2311's RUN, after #2302's. Each archive is
// checked against its hash, built with make -j and installed; hypopg's
// 1.3.2 SQL replaces 1.4.5's, and its ExecutorEnd hook clears its
// EXPLAIN flag after the hooks before it rather than before them, so
// Query insights' auto_explain (alloydb_insights_explain, which logs every
// plan, #2261) can still
// name a hypothetical index in an EXPLAIN's plan (upstream clears it first,
// and auto_explain's lookup of the index then fails); anon's SQL and data are its own target's;
// decoderbufs' control file is removed (a plugin, not an extension); on
// 14, 15's btree_gist, pageinspect and pg_stat_statements replace 14's
// (alloyDBContrib14Run). A
// cap sets the control file's default_version and removes each script
// whose target version is past it; trusted sets "trusted = true". The
// hook is compiled from ALLOYDB_EXT_HOOK, and Query insights' library
// from ALLOYDB_INSIGHTS_EXPLAIN (alloyDBInsightsExplainRun). The build tools and sources are
// removed after; FreeTDS (tds_fdw) and protobuf-c (decoderbufs) stay.
const alloyDBMoreExtRun = `ARG ALLOYDB_EXT_SOURCES
ARG ALLOYDB_EXT_CAPS
ARG ALLOYDB_EXT_TRUSTED
ARG ALLOYDB_EXT_HOOK
ARG ALLOYDB_CONTRIB15=
ARG ALLOYDB_CONTRIB14_H=
ARG ALLOYDB_INSIGHTS_EXPLAIN
RUN set -eux; \
    apk add --no-cache freetds protobuf-c; \
    apk add --no-cache --virtual .alloydb-ext2311-build build-base openssl-dev krb5-dev zlib-dev readline-dev lz4-dev zstd-dev libxml2-dev libxslt-dev icu-dev linux-headers flex bison perl freetds-dev protobuf-c-dev pkgconf; \
    for s in $ALLOYDB_EXT_SOURCES; do \
      n="${s%%=*}"; r="${s#*=}"; u="${r%@*}"; h="${r##*@}"; \
      for i in 1 2 3; do wget -q -T 60 -O "/tmp/$n.tar.gz" "$u" && break; rm -f "/tmp/$n.tar.gz"; sleep $((i * 10)); done; echo "$h  /tmp/$n.tar.gz" | sha256sum -c -; \
      mkdir "/tmp/$n"; tar -xzf "/tmp/$n.tar.gz" -C "/tmp/$n" --strip-components=1; rm "/tmp/$n.tar.gz"; \
    done; \
    perl -0pi -e 's/\tisExplain = false;\n\n(\tif \(prev_ExecutorEnd_hook\)\n\t\tprev_ExecutorEnd_hook\(queryDesc\);\n\telse\n\t\tstandard_ExecutorEnd\(queryDesc\);\n)/$1\tisExplain = false;\n/' /tmp/hypopg/hypopg.c; \
    perl -0ne 'exit(/standard_ExecutorEnd\(queryDesc\);\n\tisExplain = false;/ ? 0 : 1)' /tmp/hypopg/hypopg.c; \
    ext="$(pg_config --sharedir)/extension"; \
    for n in hypopg ip4r orafce pg_background pg_bigm pg_ivm pg_partman pg_proctab pg_repack pg_similarity pg_squeeze pg_wait_sampling pgfincore pgtap pgtt plproxy hll prefix rum temporal_tables tds_fdw wal2json decoderbufs; do \
      make -C "/tmp/$n" -j"$(nproc)" USE_PGXS=1 with_llvm=no; \
      make -C "/tmp/$n" USE_PGXS=1 with_llvm=no install; \
    done; \
    make -C /tmp/anon extension; make -C /tmp/anon USE_PGXS=1 with_llvm=no install; \
    cp /tmp/hypopg_sql/hypopg--1.3.1--1.3.2.sql /tmp/hypopg_sql/hypopg--1.3.2.sql "$ext/"; \
    rm "$ext/decoderbufs.control"; \
` + alloyDBContrib14Run + `    newer() { awk -v a="$1" -v b="$2" 'BEGIN { n = split(a, x, "."); m = split(b, y, "."); k = n > m ? n : m; \
      for (i = 1; i <= k; i++) { if ((i <= n && x[i] !~ /^[0-9]+$/) || (i <= m && y[i] !~ /^[0-9]+$/)) exit 1; \
        if (x[i] + 0 != y[i] + 0) exit !(x[i] + 0 > y[i] + 0) } exit 1 }'; }; \
    for c in $ALLOYDB_EXT_CAPS; do \
      e="${c%%=*}"; v="${c#*=}"; ctl="$ext/$e.control"; \
      sed -i "s/^default_version *=.*/default_version = '$v'/" "$ctl"; grep -q "^default_version = '$v'$" "$ctl"; \
      for f in "$ext/$e--"*.sql; do t="${f##*--}"; t="${t%.sql}"; if newer "$t" "$v"; then rm "$f"; fi; done; \
      ls "$ext/$e--"*.sql | grep -q -- "--$v.sql$"; \
    done; \
    for e in $ALLOYDB_EXT_TRUSTED; do \
      ctl="$ext/$e.control"; [ -f "$ctl" ] || continue; \
      sed -i '/^ *trusted *=/d' "$ctl"; echo "trusted = true" >> "$ctl"; \
    done; \
    mkdir /tmp/alloydb_extensions; echo "$ALLOYDB_EXT_HOOK" | base64 -d > /tmp/alloydb_extensions/alloydb_extensions.c; \
    printf 'MODULES = alloydb_extensions\nPG_CONFIG = pg_config\nPGXS := $(shell $(PG_CONFIG) --pgxs)\ninclude $(PGXS)\n' > /tmp/alloydb_extensions/Makefile; \
    make -C /tmp/alloydb_extensions with_llvm=no install; \
` + alloyDBInsightsExplainRun + `    cd /; for s in $ALLOYDB_EXT_SOURCES; do rm -rf "/tmp/${s%%=*}"; done; rm -rf /tmp/alloydb_extensions; \
    apk del --no-network .alloydb-ext2311-build
`

// alloyDBMoreExtPreloads are the libraries #2311's extensions preload:
// alloydb_extensions and pg_squeeze always (its flag needs no restart,
// "Instance restarts: No", so the library is always loaded and the flag
// gates CREATE EXTENSION); anon, pg_bigm and pg_wait_sampling with their
// flags on, each "Instance restarts: Yes" (reference/database-flags,
// read 2026-11-30).
func alloyDBMoreExtPreloads(on map[string]bool) []string {
	preload := []string{"alloydb_extensions"}
	for _, x := range []struct{ flag, lib string }{
		{"alloydb.enable_anon", "anon"},
		{"alloydb.enable_pg_bigm", "pg_bigm"},
		{"alloydb.enable_pg_wait_sampling", "pg_wait_sampling"},
	} {
		if on[x.flag] {
			preload = append(preload, x.lib)
		}
	}
	return append(preload, "pg_squeeze")
}

// alloyDBOutputPlugins are the logical decoding output plugins every
// server allows (output_plugin_libraries, whose default is pgoutput and
// test_decoding alone): the page's wal2json and decoderbufs, pglogical's
// pglogical_output ("AlloyDB includes a number of plugins used by the
// pglogical extension") and pg_squeeze's own.
const alloyDBOutputPlugins = "output_plugin_libraries=pgoutput,test_decoding,pglogical_output,wal2json,decoderbufs,pg_squeeze"
