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
// page's, but for 14's three older contrib modules.
func TestAlloyDBExtWant2311(t *testing.T) {
	if w := AlloyDBContribWant("POSTGRES_14"); w["pg_stat_statements"] != "1.9" || w["btree_gist"] != "1.6" || w["pageinspect"] != "1.9" || w["citext"] != "1.6" {
		t.Errorf("14: %v", w)
	}
	if w := AlloyDBContribWant("POSTGRES_18"); w["pg_stat_statements"] != "1.10" || w["btree_gist"] != "1.7" || w["pageinspect"] != "1.11" {
		t.Errorf("18: %v", w)
	}
	if len(AlloyDBContribCaps("POSTGRES_15")) != 0 || len(AlloyDBContribCaps("POSTGRES_14")) != 0 {
		t.Error("14 and 15's contrib is at or below the page's")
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
// pg_bigm and pg_wait_sampling with their flags on.
func TestAlloyDBMorePreloads2311(t *testing.T) {
	libs, _ := AlloyDBExtPreloads("POSTGRES_15", []SQLInstanceFlag{{Name: "alloydb.enable_anon", Value: "on"},
		{Name: "alloydb.enable_pg_bigm", Value: "off"}, {Name: "alloydb.enable_pg_wait_sampling", Value: "on"}, {Name: "alloydb.enable_pg_squeeze", Value: "off"}})
	if got := strings.Join(libs, ","); got != "alloydb_extensions,anon,pg_wait_sampling,pg_squeeze" {
		t.Errorf("preloads %s", got)
	}
}
