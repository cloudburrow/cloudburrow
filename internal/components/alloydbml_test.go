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
		"postgres -c a=b -c shared_preload_libraries=google_ml_integration,alloydb_scann,google_columnar_engine,google_plan_management,parameterized_views -c cloudburrow.ml_gateway=http://gw/t -c cloudburrow.ml_server=alloydb-s -c cloudburrow.ml_project=p -c cloudburrow.ml_location=us-central1 -c cloudburrow.ml_vcpus=32" {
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
