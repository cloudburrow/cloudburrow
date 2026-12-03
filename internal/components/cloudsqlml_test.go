package components

import (
	"archive/tar"
	"bytes"
	"io"
	"strings"
	"testing"
)

// TestCloudSQLMLBuild2420: PostgreSQL 12 and later have an image, of
// version 1.4.3 from the version's own image; older versions and MySQL
// have none.
func TestCloudSQLMLBuild2420(t *testing.T) {
	for _, v := range []string{"POSTGRES_12", "POSTGRES_13", "POSTGRES_17", "POSTGRES_18"} {
		tag, args, ok := CloudSQLMLBuild(v)
		major := strings.TrimPrefix(v, "POSTGRES_")
		if !ok || !strings.HasPrefix(tag, "dev.local/cloudburrow-cloudsql-postgres:"+major+"-ml1.4.3-") ||
			len(args) != 1 || args[0] != "BASE="+CloudSQLVersionImages[v] {
			t.Errorf("%s: %q %v %v", v, tag, args, ok)
		}
	}
	for _, v := range []string{"POSTGRES_9_6", "POSTGRES_10", "POSTGRES_11", "MYSQL_8_0", "SQLSERVER_2022_STANDARD"} {
		if _, _, ok := CloudSQLMLBuild(v); ok {
			t.Errorf("%s has an image", v)
		}
	}
	ctx, err := CloudSQLMLContext()
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(ctx))
	for {
		hd, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		have[hd.Name] = string(b)
	}
	if !strings.Contains(have["cloudsql/cloudsql.sql"], "Cannot invoke % if ''cloudsql.enable_google_ml_integration'' is off.") ||
		have["google_ml/google_ml_integration--"+AlloyDBMLVersion+".sql"] == "" || !strings.Contains(have["Dockerfile"], "1.4.3") {
		t.Errorf("the build context lacks its files: %d files", len(have))
	}
	for n := range have {
		if strings.HasPrefix(n, "google/") {
			t.Errorf("AlloyDB's other extensions are in Cloud SQL's image: %s", n)
		}
	}
}

// TestWithCloudSQLML2420: the server runs the image with the gateway's
// settings and google_ml_integration preloaded after what it preloaded.
func TestWithCloudSQLML2420(t *testing.T) {
	b := Backend{Image: "postgres:17", Args: []string{"postgres", "-c", "shared_preload_libraries=pg_stat_statements", "-c", "max_connections=42"}}
	got := WithCloudSQLML(b, "dev.local/x:1", "http://gw/tok", "srv", "proj", "europe-west1")
	args := strings.Join(got.Args, " ")
	if got.Image != "dev.local/x:1" || got.PullPolicy != "Never" ||
		!strings.Contains(args, "shared_preload_libraries=pg_stat_statements,google_ml_integration") ||
		!strings.Contains(args, "max_connections=42") || !strings.Contains(args, "cloudburrow.ml_gateway=http://gw/tok") ||
		!strings.Contains(args, "cloudburrow.ml_server=srv") || !strings.Contains(args, "cloudburrow.ml_location=europe-west1") ||
		strings.Count(args, "shared_preload_libraries") != 1 {
		t.Errorf("WithCloudSQLML: %s %s", got.Image, args)
	}
}
