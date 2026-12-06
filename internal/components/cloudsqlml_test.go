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
	// #2429: 1.4.2 and 1.4.3, the update between them, Cloud SQL's control
	// file, and none of AlloyDB's 1.6.5 SQL.
	if !strings.Contains(have["google_ml/google_ml_integration--1.4.3.sql"], "Cannot invoke % if ''cloudsql.enable_google_ml_integration'' is off.") ||
		have["google_ml/google_ml_integration--1.4.2.sql"] != have["google_ml/google_ml_integration--1.4.3.sql"] ||
		have["google_ml/google_ml_integration--1.4.2--1.4.3.sql"] == "" ||
		have["google_ml/google_ml_http.c"] == "" || have["google_ml/Makefile"] == "" ||
		!strings.Contains(have["google_ml/google_ml_integration.control"], "default_version = '1.4.3'") ||
		have["google_ml/google_ml_integration--"+AlloyDBMLVersion+".sql"] != "" {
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

// TestCloudSQLMySQLMLBuild2428: MySQL 8.0 and 8.4 have an image of their
// own version's, whose context has the loadable function, its SQL and the
// entrypoint; 5.7 and PostgreSQL have none. The server keeps its
// arguments and gets the gateway's settings in its environment.
func TestCloudSQLMySQLMLBuild2428(t *testing.T) {
	for v, major := range map[string]string{"MYSQL_8_0": "8.0", "MYSQL_8_0_41": "8.0", "MYSQL_8_4": "8.4"} {
		tag, args, ok := CloudSQLMySQLMLBuild(v)
		base := CloudSQLVersionImages["MYSQL_"+strings.ReplaceAll(major, ".", "_")]
		if !ok || !strings.HasPrefix(tag, "dev.local/cloudburrow-cloudsql-mysql:"+major+"-ml-") || len(args) != 1 || args[0] != "BASE="+base {
			t.Errorf("%s: %q %v %v", v, tag, args, ok)
		}
	}
	for _, v := range []string{"MYSQL_5_7", "MYSQL_5_6", "POSTGRES_17", "SQLSERVER_2022_STANDARD"} {
		if _, _, ok := CloudSQLMySQLMLBuild(v); ok {
			t.Errorf("%s has a MySQL ML image", v)
		}
	}
	ctx, err := CloudSQLMySQLMLContext()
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
	if !strings.Contains(have["cloudsql_ml.c"], "cloudsql_ml_call(") || strings.Contains(have["cloudsql_ml.c"], "#include <mysql") ||
		!strings.Contains(have["init.sql"], "FUNCTION mysql.ml_embedding(") || !strings.Contains(have["init.sql"], "FUNCTION mysql.ml_predict_row(") ||
		!strings.Contains(have["entrypoint.sh"], "--init-file=") || !strings.Contains(have["Dockerfile"], "ENTRYPOINT") {
		t.Errorf("the build context lacks its files: %d files", len(have))
	}
	// mysqld's --init-file is under /var/lib/mysql, which a host's
	// AppArmor profile for mysqld lets it read; /etc/cloudsql-ml is not
	// (main run 47593152474: OS errno 13 at a restart).
	if !strings.Contains(have["entrypoint.sh"], "init=/var/lib/mysql/") || strings.Contains(have["entrypoint.sh"], `--init-file="$start"`) {
		t.Errorf("entrypoint.sh's --init-file is not under /var/lib/mysql")
	}
	// init.sql is read by mysqld's --init-file, which ends a statement at
	// every semicolon: one statement a line, none with a semicolon inside.
	for _, l := range strings.Split(strings.TrimSpace(have["init.sql"]), "\n") {
		if strings.Count(l, ";") != 1 || !strings.HasSuffix(l, ";") {
			t.Errorf("init.sql line is not one statement: %s", l)
		}
	}
	b := Backend{Image: CloudSQLMySQL80Image, Args: []string{"mysqld", "--datadir=/var/lib/mysql/data"}, Env: map[string]string{"MYSQL_ROOT_PASSWORD": "x"}}
	got := WithCloudSQLMySQLML(b, "dev.local/m:1", "http://gw/tok", "srv", "proj", "europe-west1")
	if got.Image != "dev.local/m:1" || got.PullPolicy != "Never" || strings.Join(got.Args, " ") != "mysqld --datadir=/var/lib/mysql/data" ||
		got.Env["CLOUDSQL_ML_GATEWAY"] != "http://gw/tok" || got.Env["CLOUDSQL_ML_SERVER"] != "srv" || got.Env["CLOUDSQL_ML_PROJECT"] != "proj" ||
		got.Env["CLOUDSQL_ML_REGION"] != "europe-west1" || got.Env["MYSQL_ROOT_PASSWORD"] != "x" {
		t.Errorf("WithCloudSQLMySQLML: %+v", got)
	}
	if _, ok := b.Env["CLOUDSQL_ML_GATEWAY"]; ok {
		t.Error("WithCloudSQLMySQLML changed the backend's own environment")
	}
}

// TestCloudSQLMLScript2429: Cloud SQL's 1.4.x script has the surface
// Google's Cloud SQL pages document and none of AlloyDB AI's.
func TestCloudSQLMLScript2429(t *testing.T) {
	s, err := CloudSQLMLScript()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"CREATE FUNCTION public.embedding(", "CREATE FUNCTION public.ml_predict_row(",
		"CREATE PROCEDURE google_ml.create_model(", "CREATE PROCEDURE google_ml.alter_model(", "CREATE PROCEDURE google_ml.drop_model(",
		"CREATE FUNCTION google_ml.list_model(", "CREATE PROCEDURE google_ml.create_sm_secret(", "CREATE PROCEDURE google_ml.alter_sm_secret(",
		"CREATE PROCEDURE google_ml.drop_sm_secret(", "CREATE FUNCTION google_ml.embedding(model_id varchar(100), contents text)",
		"CREATE FUNCTION google_ml.predict_row(model_id varchar(100), request_body json)", "CREATE VIEW google_ml.model_info_view",
		"'textembedding-gecko@001'", "IF m.model_type NOT IN ('text_embedding', 'generic') THEN", "'cloudsql_service_agent_iam'",
		"Failed to connect to remote host: Connection refused.", "CREATE FUNCTION google_ml._cloudsql_call(", "TO cloudsqlsuperuser",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("the script lacks %q", want)
		}
	}
	for _, not := range []string{"CREATE SCHEMA ai", "CREATE FUNCTION ai.", "CREATE PROCEDURE ai.", "alloydb", "model_batch_in_transform_fn text DEFAULT", "model_qualified_name_of",
		"google_ml.generate_model_request_url", "google_ml.vertexai_", "'gemini-", "_require('enable_model_support', true",
		"google_ml.embedding(model_id varchar(100), content text)", "CREATE FUNCTION google_ml.image_embedding"} {
		if strings.Contains(s, not) {
			t.Errorf("the script has %q", not)
		}
	}
	if !strings.HasPrefix(s, "-- CloudBurrow's google_ml_integration 1.4.x for Cloud SQL") {
		t.Errorf("the script starts %q", s[:80])
	}
}
