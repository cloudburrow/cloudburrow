package components

import (
	"archive/tar"
	"bytes"
	"io"
	"strings"
	"testing"
)

func TestCloudSQLMySQLVectorBuild2453(t *testing.T) {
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
	src := have["cloudsql_vector.c"]
	if strings.Contains(src, "#include <mysql") || strings.Contains(src, "#include \"mysql") {
		t.Error("cloudsql_vector.c includes a MySQL header")
	}
	fns := []string{"string_to_vector", "vector_to_string", "vector_distance", "cosine_distance", "dot_product", "l2_squared_distance", "approx_distance",
		"cloudsql_vector_counter", "cloudsql_vector_note", "cloudsql_vector_first"}
	for _, f := range fns {
		if !strings.Contains(src, "bool "+f+"_init(") || !strings.Contains(have["vector-on.sql"], "CREATE FUNCTION IF NOT EXISTS "+f+" RETURNS ") ||
			!strings.Contains(have["vector-off.sql"], "DROP FUNCTION IF EXISTS "+f+";") {
			t.Errorf("%s is not built, made and dropped", f)
		}
	}
	// --init-file ends a statement at every semicolon, except inside a
	// DELIMITER block (#2460: the vector index procedure), which mysqld's
	// bootstrap reader and the mysql client both take, and which must end
	// at its END$$ and DELIMITER ;.
	for _, name := range []string{"vector-on.sql", "vector-off.sql"} {
		block := false
		for _, l := range strings.Split(strings.TrimSpace(have[name]), "\n") {
			switch {
			case l == "DELIMITER $$":
				block = true
				continue
			case block && l == "DELIMITER ;":
				block = false
				continue
			case block:
				if strings.HasPrefix(l, "END") && l != "END$$" && strings.HasSuffix(l, "$$") {
					t.Errorf("%s: a block ends with %q, not END$$", name, l)
				}
				continue
			}
			if strings.Count(l, ";") != 1 || !strings.HasSuffix(l, ";") {
				t.Errorf("%s line is not one statement: %s", name, l)
			}
		}
		if block {
			t.Errorf("%s: a DELIMITER $$ block is not closed with DELIMITER ;", name)
		}
	}
	if !strings.Contains(have["vector-on.sql"], "\nEND$$\nDELIMITER ;") {
		t.Error("vector-on.sql: the procedure does not end with END$$ and DELIMITER ;")
	}
	if !strings.Contains(have["Dockerfile"], "-o /tmp/cloudsql_vector.so /tmp/cloudsql_vector.c -lm") ||
		!strings.Contains(have["entrypoint.sh"], "CLOUDSQL_VECTOR") || !strings.Contains(have["entrypoint.sh"], "vector-off.sql") {
		t.Error("the image does not build or make the vector functions")
	}
	b := Backend{Image: CloudSQLMySQL80Image, Env: map[string]string{"MYSQL_ROOT_PASSWORD": "x"}}
	on := WithCloudSQLMySQLVector(b, "dev.local/m:1", true, 2147483648)
	off := WithCloudSQLMySQLVector(b, "dev.local/m:1", false, 2147483648)
	if on.Image != "dev.local/m:1" || on.PullPolicy != "Never" || on.Env["CLOUDSQL_VECTOR"] != "on" || off.Env["CLOUDSQL_VECTOR"] != "off" ||
		on.Env["MYSQL_ROOT_PASSWORD"] != "x" || on.Env["CLOUDSQL_ML_GATEWAY"] != "" {
		t.Errorf("WithCloudSQLMySQLVector: %+v / %+v", on, off)
	}
	if _, ok := b.Env["CLOUDSQL_VECTOR"]; ok {
		t.Error("WithCloudSQLMySQLVector changed the backend's own environment")
	}
}
