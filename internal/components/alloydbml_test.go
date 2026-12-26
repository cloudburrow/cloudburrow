package components

import (
	"archive/tar"
	"bytes"
	"io"
	"strings"
	"testing"
)

// TestAlloyDBMLBuild2285: every PostgreSQL version has a
// google_ml_integration image, tagged by its major, whether it is built
// over pgAudit's image, the extension's version and a hash of what it is
// built from; its build context holds the Dockerfile and the extension's
// sources, with no GPL-family licence.
func TestAlloyDBMLBuild2285(t *testing.T) {
	for v, img := range CloudSQLVersionImages {
		if !strings.HasPrefix(v, "POSTGRES_") {
			continue
		}
		tag, args, ok := AlloyDBMLBuild(v, img)
		major := strings.TrimPrefix(v, "POSTGRES_")
		if !ok || !strings.HasPrefix(tag, "dev.local/cloudburrow-alloydb-postgres:"+major+"-ml1.6.5-") || len(args) != 1 || args[0] != "BASE="+img {
			t.Errorf("%s: %s %v %v", v, tag, args, ok)
		}
		over, _, _ := AlloyDBMLBuild(v, "dev.local/pgaudit:x")
		if !strings.HasPrefix(over, "dev.local/cloudburrow-alloydb-postgres:"+major+"-pgaudit-ml1.6.5-") || over == tag {
			t.Errorf("%s over pgAudit: %s", v, over)
		}
	}
	if _, _, ok := AlloyDBMLBuild("MYSQL_8_0", "x"); ok {
		t.Error("a MySQL version has no google_ml_integration image")
	}
	ctx, err := AlloyDBMLContext()
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(ctx))
	got := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		got[h.Name] = string(b)
	}
	for _, n := range []string{"Dockerfile", "google_ml/Makefile", "google_ml/google_ml_http.c", "google_ml/google_ml_integration.control",
		"google_ml/google_ml_integration--1.6.5.sql"} {
		if got[n] == "" {
			t.Errorf("the context has no %s (%v)", n, len(got))
		}
	}
	for n, b := range got {
		if strings.Contains(b, "GNU General Public License") || strings.Contains(b, "GNU Lesser General") {
			t.Errorf("%s is GPL-family", n)
		}
	}
	if !strings.Contains(got["google_ml/google_ml_integration.control"], "default_version = '1.6.5'") {
		t.Errorf("control = %s", got["google_ml/google_ml_integration.control"])
	}
	b := WithAlloyDBML(Backend{Image: "x", Args: []string{"postgres", "-c", "a=b"}}, "dev.local/ml", "http://gw/t", "alloydb-s", "p", "us-central1", 32)
	if b.Image != "dev.local/ml" || b.PullPolicy != "Never" || strings.Join(b.Args, " ") !=
		"postgres -c a=b -c shared_preload_libraries=google_ml_integration,alloydb_scann,google_columnar_engine,google_plan_management,parameterized_views -c cloudburrow.ml_gateway=http://gw/t/servers/alloydb-s -c cloudburrow.ml_server=alloydb-s -c cloudburrow.ml_project=p -c cloudburrow.ml_location=us-central1 -c cloudburrow.ml_vcpus=32" {
		t.Errorf("WithAlloyDBML = %+v", b)
	}
	// After what the server preloads (#2286): Query insights' and pgAudit's.
	b = WithAlloyDBML(Backend{Args: []string{"postgres", "-c", "shared_preload_libraries=pg_stat_statements,pgaudit", "-c", "a=b"}}, "", "g", "s", "p", "l", 2)
	if got := strings.Join(b.Args, " "); !strings.HasPrefix(got, "postgres -c a=b -c shared_preload_libraries=pg_stat_statements,pgaudit,google_ml_integration,alloydb_scann,google_columnar_engine,google_plan_management,parameterized_views -c ") {
		t.Errorf("WithAlloyDBML over preloads = %s", got)
	}
	for _, n := range []string{"google_ml/google_ml_proxy.c",
		// AlloyDB's own extensions (#2317), and the Dockerfile's build of them.
		"google/Makefile", "google/versions.sh", "google/alloydb_scann.c", "google/alloydb_scann.control", "google/alloydb_scann--0.1.3.sql",
		"google/google_columnar_engine.c", "google/google_columnar_engine.control", "google/google_columnar_engine--10.6.sql",
		"google/google_db_advisor.control", "google/google_db_advisor--1.1.sql",
		"google/bigquery_fdw.c", "google/bigquery_fdw.control", "google/bigquery_fdw--1.1.sql"} {
		if got[n] == "" {
			t.Errorf("the context has no %s", n)
		}
	}
	if !strings.Contains(got["Dockerfile"], "make -C /tmp/google ") || !strings.Contains(got["Dockerfile"], "sh /tmp/google/versions.sh") {
		t.Errorf("the Dockerfile does not build alloydbgoogle: %s", got["Dockerfile"])
	}
	for _, c := range []string{"alloydb_scann", "google_columnar_engine", "google_db_advisor", "bigquery_fdw"} {
		if !strings.Contains(got["google/"+c+".control"], "trusted = true") {
			t.Errorf("%s is not trusted: alloydbsuperuser's members could not create it", c)
		}
	}
}

// TestAlloyDBGoogleExtensionsHash2317: the image's tag changes with
// alloydbgoogle's sources, so an instance rebuilds it when they change.
func TestAlloyDBGoogleExtensionsHash2317(t *testing.T) {
	tag, _, ok := AlloyDBMLBuild("POSTGRES_17", "dev.local/base:1")
	if !ok {
		t.Fatal("no image for POSTGRES_17")
	}
	names, err := alloyDBGoogleSources()
	if err != nil || len(names) < 12 {
		t.Fatalf("alloydbgoogle's sources %v, %v", names, err)
	}
	saved := alloyDBGoogleFiles
	defer func() { alloyDBGoogleFiles = saved }()
	alloyDBGoogleFiles = alloyDBMLFiles // no alloydbgoogle/ directory
	if other, _, _ := AlloyDBMLBuild("POSTGRES_17", "dev.local/base:1"); other == tag {
		t.Errorf("the tag %s does not depend on alloydbgoogle's sources", tag)
	}
}

// TestAlloyDBAIIfGreedy3265: ai.if's generateContent request asks for
// greedy decoding (generationConfig temperature 0), so the same statement
// gets the same answer; without it the local endpoint sampled at
// temperature 1.0 with a random seed and main run 50607470846 answered
// 'The Moon is larger than the Earth.' true. Every ai.if form, and the
// optimized ai.if's baseline labels, call the model as llm_if through
// google_ml._generate, which is what attaches the config; ai.generate
// keeps the model's own defaults.
func TestAlloyDBAIIfGreedy3265(t *testing.T) {
	b, err := alloyDBMLFiles.ReadFile("alloydbml/google_ml_integration--1.6.5.sql")
	if err != nil {
		t.Fatal(err)
	}
	sql := string(b)
	const cfg = `CREATE FUNCTION google_ml._generation_config(fn text) RETURNS json LANGUAGE sql IMMUTABLE AS $$
  SELECT CASE fn WHEN 'llm_if' THEN json_build_object('temperature', 0) END $$;`
	if !strings.Contains(sql, cfg) {
		t.Errorf("google_ml._generation_config is not greedy for llm_if alone; want\n%s", cfg)
	}
	i := strings.Index(sql, "CREATE FUNCTION google_ml._generate(")
	if i < 0 {
		t.Fatal("no google_ml._generate")
	}
	gen := sql[i:]
	gen = gen[:strings.Index(gen, "END $$;")]
	for _, want := range []string{
		"cfg json := google_ml._generation_config(fn);",
		"body := body || jsonb_build_object('generationConfig', cfg);",
		"resp := google_ml._call(fn, counted, m, body::json,",
	} {
		if !strings.Contains(gen, want) {
			t.Errorf("google_ml._generate does not send its generationConfig: no %q in\n%s", want, gen)
		}
	}
	// Every ai.if call reaches the model as llm_if through _generate.
	if n := strings.Count(sql, "google_ml._generate('llm_if', "); n != 4 {
		t.Errorf("%d ai.if model calls through google_ml._generate('llm_if', ...), want 4 (text, array, cursor, optimized baseline)", n)
	}
	if strings.Count(sql, "'llm_if'") != strings.Count(sql, "google_ml._generate('llm_if', ")+1 {
		t.Error("an ai.if model call bypasses google_ml._generate and its generationConfig")
	}
	if strings.Contains(sql, "WHEN 'llm_generate'") {
		t.Error("ai.generate must keep the model's own sampling defaults")
	}
}
