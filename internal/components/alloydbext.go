package components

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// AlloyDB's own extensions on the PostgreSQL engine (#2302). Google's
// extensions page (docs.cloud.google.com/alloydb/docs/reference/extensions,
// re-read 2026-11-29, "Last updated 2026-11-17") says "All of these
// extensions are available on every AlloyDB instance"; the PostgreSQL
// images CloudSQLVersionImages names have PostgreSQL's contrib alone. So
// every PostgreSQL-engine server runs an image built here from its
// version's image, pinned by digest, with the releases Google lists
// compiled into it, each pinned by hash:
//
//   - pg_hint_plan: "1.4.2 (PostgreSQL 14) 1.5 (PostgreSQL 15) 1.6.0
//     (PostgreSQL 16) 1.7.0 (PostgreSQL 17) 1.8.0 (PostgreSQL 18)", the
//     releases whose pg_hint_plan.control default_version is each of those;
//   - pg_cron 1.6.7 (its default_version is "1.6");
//   - pglogical 2.4.8;
//   - vector: upstream pgvector 0.8.5, where Google's is "0.8.5.google-1",
//     its own customization, which Google publishes no source of
//     (docs/gaps.md);
//   - pg_textsearch 1.3 (1.3.0), on PostgreSQL 17 and 18 only: "This
//     extension is supported only on database instances running
//     PostgreSQL 17 or higher";
//   - pgcrypto at Google's 1.3: PostgreSQL 18's contrib makes 1.4 by
//     default, so its control file's default_version is set to 1.3, which
//     the contrib's own pgcrypto--1.3.sql installs, as the other contrib
//     modules past the page's version are (AlloyDBContribCaps, #2311).
//
// The page's other extensions and the contrib versions are #2311's
// (alloydbext2311.go).
//
// Each is under a permissive licence (the PostgreSQL licence: pg_cron,
// pglogical, pgvector, pg_textsearch; BSD: pg_hint_plan), downloaded and
// built into the image, never vendored. PostGIS and pgRouting (GPL) are
// built into an image over this one (AlloyDBPostGISBuild, #2310).
//
// Which are loaded follows Google's flags: pg_cron, pg_hint_plan and
// pglogical "you must first set the database flag alloydb.enable_pg_cron
// [alloydb.enable_pg_hint_plan, alloydb.enable_pglogical and
// alloydb.logical_decoding] to the value on", so each is preloaded only
// with its flag on (AlloyDBExtPreloads); pg_textsearch, which must be
// preloaded and has no flag, always is on 17 and 18 ("AlloyDB manages
// shared preload libraries automatically").

// ExtRelease is one extension's source release: the GitHub repository,
// the tag and the hash of GitHub's archive of it.
type ExtRelease struct {
	Repo, Tag, SHA256 string
}

// URL is the archive's address: GitHub's of the tag, or of the commit
// when Tag is one's 40-character hash (#2311), or GitLab's for a Repo
// under gitlab.com/.
func (r ExtRelease) URL() string {
	if p, ok := strings.CutPrefix(r.Repo, "gitlab.com/"); ok {
		return "https://gitlab.com/" + p + "/-/archive/" + r.Tag + "/" + p[strings.LastIndex(p, "/")+1:] + "-" + r.Tag + ".tar.gz"
	}
	if isCommit(r.Tag) {
		return "https://github.com/" + r.Repo + "/archive/" + r.Tag + ".tar.gz"
	}
	return "https://github.com/" + r.Repo + "/archive/refs/tags/" + r.Tag + ".tar.gz"
}

func isCommit(ref string) bool {
	if len(ref) != 40 {
		return false
	}
	_, err := hex.DecodeString(ref)
	return err == nil
}

var (
	pgCronRelease       = ExtRelease{"citusdata/pg_cron", "v1.6.7", "d950bc29155f31017567e23a31d268ff672e98276c0e9d062512fb7870351f03"}
	pglogicalRelease    = ExtRelease{"2ndQuadrant/pglogical", "REL2_4_8", "88bd4d0077169a34bfff2b1a88a46068b037d0c84e188d29e6d08f6d2302dbb3"}
	pgvectorRelease     = ExtRelease{"pgvector/pgvector", "v0.8.5", "6f88a5cbdde31666f4b6c1a6b75c51dcbeffe58f9a7d2b26e502d5a6e5e14d44"}
	pgTextSearchRelease = ExtRelease{"timescale/pg_textsearch", "v1.3.0", "0b86e64106c4426c97b8740a49736314b0a6db522afdd6b29add9fea22bde0e6"}
)

// AlloyDBPgHintPlanReleases are pg_hint_plan's releases by database
// version: the versions Google lists.
var AlloyDBPgHintPlanReleases = map[string]ExtRelease{
	"POSTGRES_14": {"ossc-db/pg_hint_plan", "REL14_1_4_2", "2cdfd9b5d388baa5f5b80fc61349711e62fd72988ebb5042f14b4d45c22031f0"},
	"POSTGRES_15": {"ossc-db/pg_hint_plan", "REL15_1_5_0", "564cbbf4820973ffece63fbf76e3c0af62c4ab23543142c7caaa682bc48918be"},
	"POSTGRES_16": {"ossc-db/pg_hint_plan", "REL16_1_6_0", "fc85a9212e7d2819d4ae4ac75817481101833c3cfa9f0fe1f980984e12347d00"},
	"POSTGRES_17": {"ossc-db/pg_hint_plan", "REL17_1_7_0", "06dd306328c67a4248f48403c50444f30959fb61ebe963248dbc2afb396fe600"},
	"POSTGRES_18": {"ossc-db/pg_hint_plan", "REL18_1_8_0", "c3d8aa1e468b6b8371fb09d971152b9ac1610118fbd0c76c7e308e88a1cc0ef7"},
}

// AlloyDBExtVersions are the extension versions (pg_extension's
// extversion after CREATE EXTENSION) the image of each database version
// makes, of #2302's extensions: the versions the tests check
// (test/compat/alloydbextensions2302_test.go). #2311's are
// AlloyDBMoreExtVersions and AlloyDBContribWant.
func AlloyDBExtVersions(version string) map[string]string {
	hint := map[string]string{"POSTGRES_14": "1.4.2", "POSTGRES_15": "1.5", "POSTGRES_16": "1.6.0", "POSTGRES_17": "1.7.0", "POSTGRES_18": "1.8.0"}[version]
	if hint == "" {
		return nil
	}
	v := map[string]string{"pg_hint_plan": hint, "pg_cron": "1.6", "pglogical": "2.4.8", "vector": "0.8.5", "pgcrypto": "1.3"}
	if alloyDBTextSearch(version) {
		v["pg_textsearch"] = "1.3.0"
	}
	return v
}

func alloyDBTextSearch(version string) bool {
	return version == "POSTGRES_17" || version == "POSTGRES_18"
}

// AlloyDBExtDockerfile builds the extensions into BASE. Each release is
// checked against its hash before it is built; PG_TEXTSEARCH_URL ""
// leaves pg_textsearch out. pglogical's SPI apply (pglogical.use_spi)
// points the C library's stdin at a pipe for its COPY, which musl's
// const stdin forbids, so it redirects descriptor 0 instead (dup2), the
// same stream to the COPY that reads stdin. pgvector is built with OPTFLAGS empty (no
// -march=native, so the image runs on any CPU of its architecture), and
// nothing with LLVM bitcode (with_llvm=no). The build tools are removed
// after, so the image adds the extensions' libraries and files. #2311's
// extensions are a second RUN (alloyDBMoreExtRun), which also sets
// pgcrypto's default on 18.
const AlloyDBExtDockerfile = `ARG BASE=postgres
FROM ${BASE}
ARG PG_HINT_PLAN_URL
ARG PG_HINT_PLAN_SHA256
ARG PG_CRON_URL
ARG PG_CRON_SHA256
ARG PGLOGICAL_URL
ARG PGLOGICAL_SHA256
ARG PGVECTOR_URL
ARG PGVECTOR_SHA256
ARG PG_TEXTSEARCH_URL=
ARG PG_TEXTSEARCH_SHA256=
RUN set -eux; \
    apk add --no-cache --virtual .alloydb-ext-build build-base openssl-dev krb5-dev zlib-dev readline-dev libedit-dev lz4-dev zstd-dev libxml2-dev libxslt-dev icu-dev linux-headers flex bison; \
    fetch() { for i in 1 2 3; do wget -q -T 60 -O "/tmp/$1.tar.gz" "$2" && break; rm -f "/tmp/$1.tar.gz"; sleep $((i * 10)); done; echo "$3  /tmp/$1.tar.gz" | sha256sum -c -; mkdir "/tmp/$1"; tar -xzf "/tmp/$1.tar.gz" -C "/tmp/$1" --strip-components=1; rm "/tmp/$1.tar.gz"; }; \
    fetch pg_hint_plan "$PG_HINT_PLAN_URL" "$PG_HINT_PLAN_SHA256"; \
    make -C /tmp/pg_hint_plan USE_PGXS=1 with_llvm=no install; \
    fetch pg_cron "$PG_CRON_URL" "$PG_CRON_SHA256"; \
    make -C /tmp/pg_cron with_llvm=no install; \
    fetch pglogical "$PGLOGICAL_URL" "$PGLOGICAL_SHA256"; \
    f=/tmp/pglogical/pglogical_apply_spi.c; \
    sed -i -e 's/FILE[[:space:]]*\*save_stdin;/int save_stdin;/' \
      -e 's/save_stdin = stdin;/save_stdin = dup(0);/' \
      -e 's/stdin = pglcstate->copy_read_file;/dup2(fileno(pglcstate->copy_read_file), 0); clearerr(stdin);/' \
      -e 's/stdin = save_stdin;/dup2(save_stdin, 0); close(save_stdin); clearerr(stdin);/' "$f"; \
    test "$(grep -c 'dup2(' "$f")" = 2; ! grep -q '[^_]stdin = ' "$f"; \
    make -C /tmp/pglogical USE_PGXS=1 with_llvm=no install; \
    fetch pgvector "$PGVECTOR_URL" "$PGVECTOR_SHA256"; \
    make -C /tmp/pgvector OPTFLAGS= with_llvm=no install; \
    if [ -n "$PG_TEXTSEARCH_URL" ]; then \
      fetch pg_textsearch "$PG_TEXTSEARCH_URL" "$PG_TEXTSEARCH_SHA256"; \
      make -C /tmp/pg_textsearch with_llvm=no install; \
    fi; \
    rm -rf /tmp/pg_hint_plan /tmp/pg_cron /tmp/pglogical /tmp/pgvector /tmp/pg_textsearch; \
    apk del --no-network .alloydb-ext-build
` + alloyDBMoreExtRun + alloyDBTQFRun + alloyDBPageOnlyRun

// AlloyDBExtBuild is what builds version's extensions image: its tag and
// build arguments; ok is false for a version with none.
func AlloyDBExtBuild(version string) (tag string, args []string, ok bool) {
	hint, ok := AlloyDBPgHintPlanReleases[version]
	base := CloudSQLVersionImages[version]
	if !ok || base == "" {
		return "", nil, false
	}
	args = []string{"BASE=" + base,
		"PG_HINT_PLAN_URL=" + hint.URL(), "PG_HINT_PLAN_SHA256=" + hint.SHA256,
		"PG_CRON_URL=" + pgCronRelease.URL(), "PG_CRON_SHA256=" + pgCronRelease.SHA256,
		"PGLOGICAL_URL=" + pglogicalRelease.URL(), "PGLOGICAL_SHA256=" + pglogicalRelease.SHA256,
		"PGVECTOR_URL=" + pgvectorRelease.URL(), "PGVECTOR_SHA256=" + pgvectorRelease.SHA256}
	if alloyDBTextSearch(version) {
		args = append(args, "PG_TEXTSEARCH_URL="+pgTextSearchRelease.URL(), "PG_TEXTSEARCH_SHA256="+pgTextSearchRelease.SHA256)
	}
	// The page's other extensions and contrib versions (#2311), pgcrypto
	// 1.3 on 18 among them.
	args = append(args, alloyDBMoreExtArgs(version)...)
	// Transparent query forwarding's library on 17 and 18 (#2354).
	args = append(args, alloyDBTQFArgs(version)...)
	args = append(args, alloyDBPageOnlyArgs()...)
	h := sha256.New()
	h.Write([]byte(AlloyDBExtDockerfile))
	for _, a := range args {
		h.Write([]byte{0})
		h.Write([]byte(a))
	}
	major := strings.TrimPrefix(version, "POSTGRES_")
	tag = "dev.local/cloudburrow-alloydb-postgres:" + major + "-ext-" + hex.EncodeToString(h.Sum(nil))[:12]
	return tag, args, true
}

// AlloyDBExtPreloads are the libraries a PostgreSQL-engine server of
// version with flags preloads for the extensions image's extensions, and
// the settings they need: pg_cron, pg_hint_plan, pglogical and
// auto_explain with their alloydb.enable_* flag on, pg_textsearch on 17 and 18 always, pg_cron's
// jobs over the server's socket, and wal_level=logical with alloydb.logical_decoding on (pglogical's, and
// logical replication's: "set the database flags alloydb.enable_pglogical
// and alloydb.logical_decoding"); and #2311's: the alloydb_extensions
// hook, pg_squeeze, anon, pg_bigm and pg_wait_sampling
// (alloyDBMoreExtPreloads), the output plugins every server allows
// (alloyDBOutputPlugins), and on 17 and 18 alloydb_tqf, transparent
// query forwarding's (#2354); pg_prewarm; and last Query insights'
// alloydb_insights_explain (alloydbautoexplain.go).
func AlloyDBExtPreloads(version string, flags []SQLInstanceFlag) (preload []string, settings []string) {
	on := map[string]bool{}
	for _, f := range flags {
		on[f.Name] = strings.EqualFold(f.Value, "on")
	}
	for _, x := range []struct{ flag, lib string }{
		{"alloydb.enable_pg_cron", "pg_cron"},
		{"alloydb.enable_pg_hint_plan", "pg_hint_plan"},
		{"alloydb.enable_pglogical", "pglogical"},
		// "Controls the availability of the auto_explain extension"
		// (#2311 round 5, alloydbautoexplain.go).
		{"alloydb.enable_auto_explain", "auto_explain"},
	} {
		if on[x.flag] {
			preload = append(preload, x.lib)
		}
	}
	if alloyDBTextSearch(version) {
		preload = append(preload, "pg_textsearch")
	}
	preload = append(preload, alloyDBMoreExtPreloads(on)...)
	preload = append(preload, alloyDBTQFPreloads(version)...)
	preload = append(preload, alloyDBPrewarmLibrary)
	// Query insights' plans (#2311 round 5), apart from the user's
	// auto_explain.
	preload = append(preload, AlloyDBInsightsExplain)
	if on["alloydb.enable_pg_cron"] {
		// pg_cron runs a job over libpq, by default over TCP to
		// localhost, where every sign-in needs a password (#2208); its
		// socket trusts, as the pod's own connections do.
		settings = append(settings, "cron.host=/var/run/postgresql")
	}
	if on["alloydb.logical_decoding"] {
		settings = append(settings, "wal_level=logical")
	}
	settings = append(settings, alloyDBOutputPlugins, alloyDBNoAutoprewarm)
	return preload, settings
}

// WithAlloyDBExtensions runs b, a PostgreSQL-engine server of version,
// from image, a build of AlloyDBExtBuild's, with AlloyDBExtPreloads'
// libraries preloaded after whatever its arguments preload, and their
// settings.
func WithAlloyDBExtensions(b Backend, image, version string, flags []SQLInstanceFlag) Backend {
	if image != "" {
		b.Image, b.PullPolicy = image, "Never"
	}
	libs, settings := AlloyDBExtPreloads(version, flags)
	if len(libs) == 0 && len(settings) == 0 {
		return b
	}
	preload := []string{}
	var args []string
	for i := 0; i < len(b.Args); i++ {
		if b.Args[i] == "-c" && i+1 < len(b.Args) {
			if v, ok := strings.CutPrefix(b.Args[i+1], "shared_preload_libraries="); ok {
				preload = preload[:0]
				for _, l := range strings.Split(strings.Trim(v, `'"`), ",") {
					if l = strings.TrimSpace(l); l != "" {
						preload = append(preload, l)
					}
				}
				i++
				continue
			}
		}
		args = append(args, b.Args[i])
	}
	have := map[string]bool{}
	for _, l := range preload {
		have[l] = true
	}
	for _, l := range libs {
		if !have[l] {
			preload = append(preload, l)
			have[l] = true
		}
	}
	if len(args) == 0 {
		args = []string{"postgres"}
	}
	if len(preload) > 0 {
		args = append(args, "-c", "shared_preload_libraries="+strings.Join(preload, ","))
	}
	for _, s := range settings {
		args = append(args, "-c", s)
	}
	b.Args = args
	return b
}
