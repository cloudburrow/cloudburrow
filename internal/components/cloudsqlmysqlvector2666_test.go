package components

import (
	"strings"
	"testing"
)

// TestCloudSQLMySQLVectorPreviewProcedures2666 (#2666): the server's start
// with cloudsql_vector on makes the Preview procedures of
// work-with-vectors-preview (read 2026-12-13), with its argument order,
// and the mysql.vector_indexes dictionary; with it off the procedures go
// and the dictionary stays ("Keeps the data dictionary table entries").
func TestCloudSQLMySQLVectorPreviewProcedures2666(t *testing.T) {
	on, off := string(cloudSQLMySQLVectorOn), string(cloudSQLMySQLVectorOff)
	for _, sig := range []string{
		"PROCEDURE mysql.create_vector_index(IN index_name VARCHAR(64), IN table_name VARCHAR(256), IN column_name VARCHAR(64), IN parameters TEXT)",
		"PROCEDURE mysql.alter_vector_index(IN index_name VARCHAR(256), IN parameters TEXT)",
		"PROCEDURE mysql.drop_vector_index(IN index_name VARCHAR(256))",
	} {
		if !strings.Contains(on, "CREATE DEFINER=`root`@`localhost` "+sig+" SQL SECURITY DEFINER") {
			t.Errorf("vector-on.sql does not make %s", sig)
		}
	}
	for _, p := range []string{"create_vector_index", "alter_vector_index", "drop_vector_index", "cloudsql_vector_preview_options",
		"cloudsql_vector_preview_name", "cloudsql_vector_preview_build", "cloudsql_vector_preview_find", "cloudsql_vector_index_table"} {
		if !strings.Contains(off, "DROP PROCEDURE IF EXISTS mysql."+p+";") {
			t.Errorf("vector-off.sql does not drop mysql.%s", p)
		}
		if !strings.Contains(on, "PROCEDURE mysql."+p+"(") {
			t.Errorf("vector-on.sql does not make mysql.%s", p)
		}
	}
	if !strings.Contains(on, "VIEW mysql.vector_indexes AS SELECT CONCAT(v.db, '.', v.index_name) AS index_name, CONCAT(v.db, '.', v.tbl) AS table_name, v.column_name AS column_name,") {
		t.Error("vector-on.sql does not make mysql.vector_indexes with Google's columns")
	}
	if strings.Contains(off, "mysql.vector_indexes;") {
		t.Error("vector-off.sql drops mysql.vector_indexes, whose entries Google keeps")
	}
	for _, opt := range []string{"'distance_measure'", "'index_type'", "'num_neighbors'", "'num_partitions'", "'num_parititions'",
		"'L2_SQUARED', 'COSINE', 'DOT_PRODUCT'", "'BRUTE_FORCE', 'TREE_SQ', 'TREE_AH'", "IF(in_n < 10000, 'BRUTE_FORCE', 'TREE_SQ')", "in_n < o_parts * 100"} {
		if !strings.Contains(on, opt) {
			t.Errorf("the Preview options lack %s", opt)
		}
	}
}
