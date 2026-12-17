package components

import (
	"strings"
	"testing"
)

// TestCloudSQLMySQL97SQL3027: the 9.7 SQL is made from 8.0/8.4's with
// every edit applied, keeps no loadable string_to_vector or
// vector_to_string (mysqld 9.7's own), has the KNN functions in init (no
// cloudsql_vector needed) and keeps them when cloudsql_vector is off.
func TestCloudSQLMySQL97SQL3027(t *testing.T) {
	initSQL, on, off, err := cloudSQLMySQL97SQL()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range cloudSQLMySQL97KNN {
		if !strings.Contains(string(initSQL), "CREATE FUNCTION IF NOT EXISTS "+f+" RETURNS REAL SONAME 'cloudsql_vector.so';") {
			t.Errorf("init lacks %s", f)
		}
		if strings.Contains(string(off), "DROP FUNCTION IF EXISTS "+f+";") {
			t.Errorf("off drops %s", f)
		}
	}
	for _, f := range cloudSQLMySQL97Builtins {
		for name, s := range map[string][]byte{"init": initSQL, "on": on, "off": off} {
			if strings.Contains(strings.ToLower(string(s)), "function if not exists "+f) || strings.Contains(string(s), "DROP FUNCTION IF EXISTS "+f+";") {
				t.Errorf("%s names the loadable %s", name, f)
			}
		}
	}
	for _, want := range []string{"IF v_type <> 'vector' OR", "mysql.cloudsql_vector_pk_parts(v_db, in_table)", "mysql.cloudsql_vector_pk_parts(v_db, v_tbl)",
		"SET v_vec = 0;", "more than one vector embedding column in a table with a vector index", "a vector index on a table with more than one vector embedding column",
		"FUNCTION mysql.cloudsql_vector_pk_parts"} {
		if !strings.Contains(string(on), want) {
			t.Errorf("on lacks %q", want)
		}
	}
	for _, gone := range []string{"v_type <> 'varbinary'", "`(4))", "COLUMN_COMMENT LIKE 'cloudsql\\_vector VECTOR(%');"} {
		if strings.Contains(string(on), gone) {
			t.Errorf("on still has %q", gone)
		}
	}
	if !strings.Contains(string(off), "DROP FUNCTION IF EXISTS mysql.cloudsql_vector_pk_parts;") || !strings.Contains(string(off), "DROP FUNCTION IF EXISTS approx_distance;") {
		t.Errorf("off: %s", off)
	}
	if tag, _, ok := CloudSQLMySQLMLBuild("MYSQL_9_7"); !ok || !strings.Contains(tag, ":9.7-ml-") {
		t.Errorf("CloudSQLMySQLMLBuild(MYSQL_9_7) = %q, %v", tag, ok)
	}
}
