package components

import (
	"strings"
	"testing"
)

// TestAlloyDBExtBuild2302: every PostgreSQL version AlloyDB supports has
// an extensions image of Google's pg_hint_plan release for it, with
// pg_textsearch on 17 and 18 only and pgcrypto's default set to 1.3 on
// 18 alone (a #2311 cap); the tag changes with its inputs.
func TestAlloyDBExtBuild2302(t *testing.T) {
	tags := map[string]bool{}
	for v, hint := range map[string]string{"POSTGRES_14": "REL14_1_4_2", "POSTGRES_15": "REL15_1_5_0", "POSTGRES_16": "REL16_1_6_0",
		"POSTGRES_17": "REL17_1_7_0", "POSTGRES_18": "REL18_1_8_0"} {
		tag, args, ok := AlloyDBExtBuild(v)
		a := strings.Join(args, " ")
		if !ok || !strings.HasPrefix(tag, "dev.local/cloudburrow-alloydb-postgres:"+strings.TrimPrefix(v, "POSTGRES_")+"-ext-") ||
			!strings.Contains(a, "BASE="+CloudSQLVersionImages[v]) || !strings.Contains(a, "/"+hint+".tar.gz") ||
			!strings.Contains(a, "pg_cron/archive/refs/tags/v1.6.7") || !strings.Contains(a, "REL2_4_8") || !strings.Contains(a, "v0.8.5") {
			t.Errorf("%s: %s %v", v, tag, args)
		}
		text := v == "POSTGRES_17" || v == "POSTGRES_18"
		if strings.Contains(a, "PG_TEXTSEARCH_URL=") != text || strings.Contains(a, "pgcrypto=1.3") != (v == "POSTGRES_18") {
			t.Errorf("%s: %v", v, args)
		}
		if _, ok := AlloyDBExtVersions(v)["pg_textsearch"]; ok != text {
			t.Errorf("%s: versions %v", v, AlloyDBExtVersions(v))
		}
		tags[tag] = true
	}
	if len(tags) != 5 {
		t.Errorf("tags %v", tags)
	}
	for _, v := range []string{"POSTGRES_13", "MYSQL_8_0", ""} {
		if _, _, ok := AlloyDBExtBuild(v); ok {
			t.Errorf("%s has an extensions image", v)
		}
	}
	if !strings.Contains(AlloyDBExtDockerfile, "sha256sum -c -") || !strings.Contains(AlloyDBExtDockerfile, "OPTFLAGS=") {
		t.Error("the Dockerfile checks each release's hash and builds pgvector for any CPU")
	}
}

// TestWithAlloyDBExtensions2302: the image's libraries are preloaded
// after the server's, once each, with their flags on (auto_explain's
// alloydb.enable_auto_explain among them, #2311 round 5).
func TestWithAlloyDBExtensions2302(t *testing.T) {
	b := Backend{Args: []string{"postgres", "-c", "shared_preload_libraries=pg_stat_statements", "-c", "work_mem=4MB"}}
	got := WithAlloyDBExtensions(b, "dev.local/x:1", "POSTGRES_17", []SQLInstanceFlag{{Name: "alloydb.enable_pg_cron", Value: "on"},
		{Name: "alloydb.enable_pglogical", Value: "off"}, {Name: "alloydb.logical_decoding", Value: "ON"}, {Name: "alloydb.enable_auto_explain", Value: "on"}})
	if got.Image != "dev.local/x:1" || got.PullPolicy != "Never" ||
		strings.Join(got.Args, " ") != "postgres -c work_mem=4MB -c shared_preload_libraries=pg_stat_statements,pg_cron,auto_explain,pg_textsearch,alloydb_extensions,pg_squeeze,alloydb_tqf,pg_prewarm,alloydb_insights_explain "+
			"-c cron.host=/var/run/postgresql -c wal_level=logical -c "+alloyDBOutputPlugins+" -c "+alloyDBNoAutoprewarm {
		t.Errorf("%s %v", got.Image, got.Args)
	}
	// #2311: the hook and pg_squeeze, and the output plugins, with no
	// flags too.
	if got := WithAlloyDBExtensions(Backend{}, "dev.local/x:1", "POSTGRES_14", nil); got.Image != "dev.local/x:1" ||
		strings.Join(got.Args, " ") != "postgres -c shared_preload_libraries=alloydb_extensions,pg_squeeze,pg_prewarm,alloydb_insights_explain -c "+alloyDBOutputPlugins+" -c "+alloyDBNoAutoprewarm {
		t.Errorf("14 with no flags: %v", got.Args)
	}
}
