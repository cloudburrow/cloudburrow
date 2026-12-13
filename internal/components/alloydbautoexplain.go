package components

// auto_explain on AlloyDB's PostgreSQL engine (#2311 round 5). Google's
// extensions page (docs.cloud.google.com/alloydb/docs/reference/
// extensions, re-read 2026-12-02) lists auto_explain 1.0: "Before you can
// use the LOAD command to enable this extension, you must first set the
// database flag alloydb.enable_auto_explain to the value on", or a member
// of alloydbsuperuser can "use the command LOAD 'auto_explain' to load
// this extension for one session". The flags page
// (reference/database-flags and reference/alloydb-flags, read 2026-12-02)
// says alloydb.enable_auto_explain "Controls the availability of the
// auto_explain extension in an AlloyDB instance" (Instance restarts: Yes)
// and lists twelve auto_explain.* flags, none restarting the instance.
//
// So with alloydb.enable_auto_explain on, the server preloads auto_explain
// (AlloyDBExtPreloads), and the instance's auto_explain.* flags, passed
// as the server's settings like every flag, are what it logs by.
//
// Query insights' per-execution figures and plan samples (#2253, #2261)
// come from an EXPLAIN (ANALYZE, BUFFERS) of every execution, which the
// server used to log through auto_explain itself, with its settings
// fixed on the command line; the user's auto_explain flags would then
// either have been overridden or have broken Query insights. The
// extensions image now builds that instrument as a library of its own,
// alloydb_insights_explain: PostgreSQL's own contrib/auto_explain of the
// server's release, with its settings named alloydb_insights_explain.*
// and its log line "duration: ... ms  insights plan:" rather than
// "... plan:", which the collector reads (internal/service/alloydb's
// TelemetryArgs and observeRecord) and never sends to Cloud Logging, while
// the user's auto_explain lines go to postgres.log as the server writes
// them. A server without the extensions image (Omni's, #2207) keeps
// Query insights on auto_explain itself.
//
// Query insights' copy logs nothing while a CREATE or ALTER EXTENSION
// runs its script (PostgreSQL's creating_extension, #2810). The script's
// statements run at auto_explain's nesting level 0 (CREATE EXTENSION is a
// utility statement, which auto_explain does not count), so the copy
// logged each of them, with the whole script as its Query Text: hundreds
// of MB of csvlog a minute for PostGIS's spatial_ref_sys inserts, which
// left the collector minutes behind. They are not client queries: Query
// insights groups pg_stat_statements' top-level statements, and
// pg_stat_statements (pg_stat_statements.track = top) counts a script's
// statements as nested, so they appear on no Query insights page. Google's
// Query insights page (docs.cloud.google.com/alloydb/docs/
// using-query-insights, read 2026-12-13) names no other exclusion. The
// user's own auto_explain keeps PostgreSQL's behaviour, which logs them:
// the flags page gives every auto_explain.* flag PostgreSQL's
// ("Standard default").
//
// PostgreSQL's source is under the PostgreSQL licence; the one file is
// downloaded, pinned by sha256, and built into the local image, never
// vendored.

// AlloyDBInsightsExplain is the library Query insights' plans come from
// on a server of the extensions image, and its settings' prefix.
const AlloyDBInsightsExplain = "alloydb_insights_explain"

// alloyDBAutoExplainSources are contrib/auto_explain/auto_explain.c of each
// version's PostgreSQL release, the server image's (CloudSQLVersionImages:
// 14.24, 15.19, 16.15, 17.11, 18.6).
var alloyDBAutoExplainSources = map[string]ExtRelease{
	"POSTGRES_14": {"postgres/postgres", "REL_14_24", "53867e989db6f6efe0aeb2819ba95f9cb650e557f9f34b03d8dd6e4a144ba713"},
	"POSTGRES_15": {"postgres/postgres", "REL_15_19", "668429dfb366fa6fd7f9cd10faa6756c524931f195e11cd27949552dbdcf8ea0"},
	"POSTGRES_16": {"postgres/postgres", "REL_16_15", "f3924c4989c68809fe84801d97f0a319ea9073c3027c933c2c2c062a2cae800d"},
	"POSTGRES_17": {"postgres/postgres", "REL_17_11", "ec87b02dab5e42e465d916f724666ed59e2dce9154a3b3cff8518feecb739416"},
	"POSTGRES_18": {"postgres/postgres", "REL_18_6", "fb6abcc4708f94f56d2222147b61dff9d64f367f548230baca4997cbd3db1a93"},
}

// alloyDBAutoExplainURL is r's auto_explain.c.
func alloyDBAutoExplainURL(r ExtRelease) string {
	return "https://raw.githubusercontent.com/" + r.Repo + "/" + r.Tag + "/contrib/auto_explain/auto_explain.c"
}

// alloyDBInsightsExplainArgs is the build argument of version's
// auto_explain.c, empty for a version with none.
func alloyDBInsightsExplainArgs(version string) []string {
	r, ok := alloyDBAutoExplainSources[version]
	if !ok {
		return nil
	}
	return []string{"ALLOYDB_INSIGHTS_EXPLAIN=" + alloyDBAutoExplainURL(r) + "@" + r.SHA256}
}

// alloyDBInsightsExplainRun builds alloydb_insights_explain inside
// alloyDBMoreExtRun's RUN, where the build tools are installed: the
// file is checked against its hash, every "auto_explain name (the
// settings, MarkGUCPrefixReserved's or 14's EmitWarningsOnPlaceholders'
// prefix, and 18's module magic) becomes alloydb_insights_explain's, and
// the plan line says "insights plan:", and it logs nothing while
// creating_extension is set (#2810, above); each edit is checked.
const alloyDBInsightsExplainRun = `    u="${ALLOYDB_INSIGHTS_EXPLAIN%@*}"; h="${ALLOYDB_INSIGHTS_EXPLAIN##*@}"; d=/tmp/` + AlloyDBInsightsExplain + `; mkdir "$d"; \
    for i in 1 2 3; do wget -q -T 60 -O "$d/auto_explain.c" "$u" && break; rm -f "$d/auto_explain.c"; sleep $((i * 10)); done; echo "$h  $d/auto_explain.c" | sha256sum -c -; \
    sed -e 's/"auto_explain/"` + AlloyDBInsightsExplain + `/g' -e 's/ms  plan:\\n/ms  insights plan:\\n/' \
        -e 's|^#include "commands/explain.h"$|&\n#include "commands/extension.h"|' \
        -e 's/^\t(auto_explain_log_min_duration >= 0 /\t(!creating_extension \&\& auto_explain_log_min_duration >= 0 /' \
        "$d/auto_explain.c" > "$d/` + AlloyDBInsightsExplain + `.c"; \
    f="$d/` + AlloyDBInsightsExplain + `.c"; test "$(grep -c '"auto_explain' "$f")" = 0; grep -q '"` + AlloyDBInsightsExplain + `.log_min_duration"' "$f"; \
    grep -q '("` + AlloyDBInsightsExplain + `")' "$f"; grep -q 'ms  insights plan:' "$f"; \
    grep -q '^#include "commands/extension.h"$' "$f"; test "$(grep -c '(!creating_extension && auto_explain_log_min_duration >= 0 && ' "$f")" = 1; \
    printf 'MODULES = ` + AlloyDBInsightsExplain + `\nPG_CONFIG = pg_config\nPGXS := $(shell $(PG_CONFIG) --pgxs)\ninclude $(PGXS)\n' > "$d/Makefile"; \
    make -C "$d" with_llvm=no install; rm -rf /tmp/` + AlloyDBInsightsExplain + `; \
`
