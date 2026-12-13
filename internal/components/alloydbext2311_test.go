package components

import (
	"encoding/base64"
	"strings"
	"testing"
)

// TestAlloyDBExtBuild2311: every version's extensions image builds the
// page's other extensions from their archives, pinned by hash; lowers
// hypopg and pg_ivm to Google's versions on every version, and on 16 to
// 18 the contrib modules past the page; marks the page's extensions
// trusted; and compiles the hook from its source.
func TestAlloyDBExtBuild2311(t *testing.T) {
	wantCaps := map[string]string{
		"POSTGRES_14": "hypopg=1.3.2 pg_ivm=1.11",
		"POSTGRES_15": "hypopg=1.3.2 pg_ivm=1.11",
		"POSTGRES_16": "earthdistance=1.1 fuzzystrmatch=1.1 hypopg=1.3.2 pageinspect=1.11 pg_buffercache=1.3 pg_ivm=1.11",
		"POSTGRES_17": "amcheck=1.3 earthdistance=1.1 fuzzystrmatch=1.1 hypopg=1.3.2 ltree=1.2 pageinspect=1.11 pg_buffercache=1.3 pg_ivm=1.11 pg_stat_statements=1.10",
		"POSTGRES_18": "amcheck=1.3 btree_gist=1.7 citext=1.6 earthdistance=1.1 fuzzystrmatch=1.1 hypopg=1.3.2 isn=1.2 lo=1.1 ltree=1.2 " +
			"pageinspect=1.11 pg_buffercache=1.3 pg_freespacemap=1.2 pg_ivm=1.11 pg_stat_statements=1.10 pgcrypto=1.3 postgres_fdw=1.1",
	}
	for v, caps := range wantCaps {
		_, args, ok := AlloyDBExtBuild(v)
		if !ok {
			t.Fatalf("%s: no image", v)
		}
		got := map[string]string{}
		for _, a := range args {
			if k, val, ok := strings.Cut(a, "="); ok {
				got[k] = val
			}
		}
		if got["ALLOYDB_EXT_CAPS"] != caps {
			t.Errorf("%s caps %q, want %q", v, got["ALLOYDB_EXT_CAPS"], caps)
		}
		src := got["ALLOYDB_EXT_SOURCES"]
		for n := range AlloyDBMoreExtVersions {
			if !strings.Contains(" "+src, " "+n+"=https://") {
				t.Errorf("%s: no source for %s", v, n)
			}
		}
		for _, want := range []string{"wal2json=https://github.com/eulerto/wal2json/archive/refs/tags/wal2json_2_6.tar.gz@",
			"hypopg_sql=https://github.com/HypoPG/hypopg/archive/1a5766274d40525ea8d4a994cd739b1f5ecfb5a2.tar.gz@",
			"anon=https://gitlab.com/dalibo/postgresql_anonymizer/-/archive/1.3.2/postgresql_anonymizer-1.3.2.tar.gz@4a7238e7"} {
			if !strings.Contains(src, want) {
				t.Errorf("%s: sources lack %s", v, want)
			}
		}
		trusted := " " + got["ALLOYDB_EXT_TRUSTED"] + " "
		for _, n := range []string{"pg_stat_statements", "pg_cron", "pglogical", "anon", "hll", "uuid-ossp", "tds_fdw"} {
			if !strings.Contains(trusted, " "+n+" ") {
				t.Errorf("%s: %s not trusted", v, n)
			}
		}
		if hook, err := base64.StdEncoding.DecodeString(got["ALLOYDB_EXT_HOOK"]); err != nil || !strings.Contains(string(hook), "ProcessUtility_hook") ||
			!strings.Contains(string(hook), `"alloydbsuperuser"`) {
			t.Errorf("%s: hook %v", v, err)
		}
	}
	for _, want := range []string{"sha256sum -c -", "rm \"$ext/decoderbufs.control\"", "hypopg--1.3.2.sql", "MODULES = alloydb_extensions",
		"apk del --no-network .alloydb-ext2311-build", "trusted = true"} {
		if !strings.Contains(AlloyDBExtDockerfile, want) {
			t.Errorf("the Dockerfile lacks %q", want)
		}
	}
}

// TestAlloyDBExtWant2311: the versions the compat tests expect: the
// page's on every version, 14's btree_gist, pageinspect and
// pg_stat_statements among them.
func TestAlloyDBExtWant2311(t *testing.T) {
	for _, v := range []string{"POSTGRES_14", "POSTGRES_18"} {
		if w := AlloyDBContribWant(v); w["pg_stat_statements"] != "1.10" || w["btree_gist"] != "1.7" || w["pageinspect"] != "1.11" || w["citext"] != "1.6" {
			t.Errorf("%s: %v", v, w)
		}
	}
	if len(AlloyDBContribCaps("POSTGRES_15")) != 0 || len(AlloyDBContribCaps("POSTGRES_14")) != 0 {
		t.Error("14 and 15's contrib is at or below the page's")
	}
}

// TestAlloyDBContrib14Args2311: 14's image alone gets PostgreSQL 15.19's
// source, pinned by hash, and the compat header; its RUN builds the three
// modules with the header, checks each edit to pg_stat_statements, and
// does nothing without the source.
func TestAlloyDBContrib14Args2311(t *testing.T) {
	args := func(v string) map[string]string {
		_, a, ok := AlloyDBExtBuild(v)
		if !ok {
			t.Fatalf("%s: no image", v)
		}
		got := map[string]string{}
		for _, x := range a {
			if k, val, ok := strings.Cut(x, "="); ok {
				got[k] = val
			}
		}
		return got
	}
	got := args("POSTGRES_14")
	if want := "https://github.com/postgres/postgres/archive/refs/tags/REL_15_19.tar.gz@f33933546ed137632db5cb631e1061ee40b19a48b8bac0d266d04e293714c79b"; got["ALLOYDB_CONTRIB15"] != want {
		t.Errorf("14's ALLOYDB_CONTRIB15 %q, want %q", got["ALLOYDB_CONTRIB15"], want)
	}
	h, err := base64.StdEncoding.DecodeString(got["ALLOYDB_CONTRIB14_H"])
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"InitMaterializedSRF", "errdetail_relkind_not_supported", "BTPageGetOpaque", "HashPageGetOpaque",
		"MarkGUCPrefixReserved", "shmem_request_hook_type", "PG_VERSION_NUM < 150000"} {
		if !strings.Contains(string(h), want) {
			t.Errorf("the header lacks %s", want)
		}
	}
	for _, v := range []string{"POSTGRES_15", "POSTGRES_16", "POSTGRES_17", "POSTGRES_18"} {
		if a := args(v); a["ALLOYDB_CONTRIB15"] != "" || a["ALLOYDB_CONTRIB14_H"] != "" {
			t.Errorf("%s gets 15's contrib", v)
		}
	}
	for _, want := range []string{"ARG ALLOYDB_CONTRIB15=", `if [ -n "$ALLOYDB_CONTRIB15" ]`, `"$top/contrib/btree_gist" "$top/contrib/pageinspect" "$top/contrib/pg_stat_statements"`,
		`PG_CPPFLAGS="-include /tmp/pg15/alloydbcontrib14.h" install`, "grep -q '^\tpgss_shmem_request();$'",
		`test "$(grep -c 'bufusage->temp_blk_.*_time' "$f")" = 0`} {
		if !strings.Contains(AlloyDBExtDockerfile, want) {
			t.Errorf("the Dockerfile lacks %q", want)
		}
	}
	// 15's contrib is installed before the caps and the trusted marks.
	if i, j := strings.Index(AlloyDBExtDockerfile, "ALLOYDB_CONTRIB15%@*"), strings.Index(AlloyDBExtDockerfile, "for c in $ALLOYDB_EXT_CAPS"); i < 0 || j < 0 || i > j {
		t.Error("15's contrib is not built before the caps")
	}
}

// TestExtReleaseURL2311: a tag's, a commit's and a GitLab project's
// archive addresses.
func TestExtReleaseURL2311(t *testing.T) {
	for r, want := range map[ExtRelease]string{
		{"pgvector/pgvector", "v0.8.5", ""}:                                    "https://github.com/pgvector/pgvector/archive/refs/tags/v0.8.5.tar.gz",
		{"markwkm/pg_proctab", "2dd5bde351a895b76471e92456a89afe97db78be", ""}: "https://github.com/markwkm/pg_proctab/archive/2dd5bde351a895b76471e92456a89afe97db78be.tar.gz",
		{"gitlab.com/dalibo/postgresql_anonymizer", "1.3.2", ""}:               "https://gitlab.com/dalibo/postgresql_anonymizer/-/archive/1.3.2/postgresql_anonymizer-1.3.2.tar.gz",
	} {
		if got := r.URL(); got != want {
			t.Errorf("%v: %s, want %s", r, got, want)
		}
	}
}

// TestAlloyDBMorePreloads2311: the hook and pg_squeeze always; anon,
// pg_bigm and pg_wait_sampling with their flags on; pg_prewarm always (#2311 round 4);
// Query insights' alloydb_insights_explain last, always (round 5).
func TestAlloyDBMorePreloads2311(t *testing.T) {
	libs, _ := AlloyDBExtPreloads("POSTGRES_15", []SQLInstanceFlag{{Name: "alloydb.enable_anon", Value: "on"},
		{Name: "alloydb.enable_pg_bigm", Value: "off"}, {Name: "alloydb.enable_pg_wait_sampling", Value: "on"}, {Name: "alloydb.enable_pg_squeeze", Value: "off"}})
	if got := strings.Join(libs, ","); got != "alloydb_extensions,anon,pg_wait_sampling,pg_squeeze,pg_prewarm,alloydb_insights_explain" {
		t.Errorf("preloads %s", got)
	}
}

// TestAlloyDBInsightsExplain2311: every version's image builds Query
// insights' library from its own release's auto_explain.c, pinned, with
// the names and the plan line changed and each change checked (#2311
// round 5).
func TestAlloyDBInsightsExplain2311(t *testing.T) {
	for v, tag := range map[string]string{"POSTGRES_14": "REL_14_24", "POSTGRES_15": "REL_15_19", "POSTGRES_16": "REL_16_15",
		"POSTGRES_17": "REL_17_11", "POSTGRES_18": "REL_18_6"} {
		_, args, ok := AlloyDBExtBuild(v)
		if !ok {
			t.Fatalf("%s: no build", v)
		}
		want := "ALLOYDB_INSIGHTS_EXPLAIN=https://raw.githubusercontent.com/postgres/postgres/" + tag + "/contrib/auto_explain/auto_explain.c@" +
			alloyDBAutoExplainSources[v].SHA256
		n := 0
		for _, a := range args {
			if a == want {
				n++
			}
		}
		if n != 1 || len(alloyDBAutoExplainSources[v].SHA256) != 64 {
			t.Errorf("%s: %d of %s in %v", v, n, want, args)
		}
	}
	for _, want := range []string{"ARG ALLOYDB_INSIGHTS_EXPLAIN\n", `sha256sum -c -; \`, `'s/"auto_explain/"alloydb_insights_explain/g'`,
		`'s/ms  plan:\\n/ms  insights plan:\\n/'`, `test "$(grep -c '"auto_explain' "$f")" = 0`, `grep -q 'ms  insights plan:' "$f"`,
		"MODULES = alloydb_insights_explain", "rm -rf /tmp/alloydb_insights_explain;",
		// Query insights' copy logs nothing inside CREATE/ALTER EXTENSION
		// (#2810): its scripts' statements are not client queries.
		`'s|^#include "commands/explain.h"$|&\n#include "commands/extension.h"|'`,
		`'s/^\t(auto_explain_log_min_duration >= 0 /\t(!creating_extension \&\& auto_explain_log_min_duration >= 0 /'`,
		`test "$(grep -c '(!creating_extension && auto_explain_log_min_duration >= 0 && ' "$f")" = 1`} {
		if !strings.Contains(AlloyDBExtDockerfile, want) {
			t.Errorf("the Dockerfile lacks %q", want)
		}
	}
	// Built while the build tools are installed.
	if i, j := strings.Index(AlloyDBExtDockerfile, "MODULES = alloydb_insights_explain"), strings.Index(AlloyDBExtDockerfile, "apk del --no-network .alloydb-ext2311-build"); i < 0 || j < 0 || i > j {
		t.Error("alloydb_insights_explain is not built before the build tools are removed")
	}
}
