package mysqlvector

import (
	"strings"
	"testing"
)

func TestRewriteVectorIndex2460(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"CREATE VECTOR INDEX vectorIndex ON dbname.books(embeddings) DISTANCE_MEASURE = L2_SQUARED;",
			"CALL mysql.cloudsql_vector_create_index(DATABASE(), 'dbname', 'books', 'embeddings', 'vectorIndex', 'L2_SQUARED', NULL)"},
		{"ALTER TABLE t1 ADD VECTOR INDEX index1(j) USING SCANN QUANTIZER = SQ8 DISTANCE_MEASURE = l2_squared NUM_LEAVES = 10",
			"CALL mysql.cloudsql_vector_create_index(DATABASE(), NULL, 't1', 'j', 'index1', 'L2_SQUARED', 10)"},
		{"create vector index `my idx` on `d`.`t``x`(`e`) using scann distance_measure=cosine quantizer=sq8",
			"CALL mysql.cloudsql_vector_create_index(DATABASE(), 'd', 't`x', 'e', 'my idx', 'COSINE', NULL)"},
		{"CREATE VECTOR INDEX i ON t(e) DISTANCE_MEASURE DOT_PRODUCT NUM_LEAVES 3",
			"CALL mysql.cloudsql_vector_create_index(DATABASE(), NULL, 't', 'e', 'i', 'DOT_PRODUCT', 3)"},
		{"CREATE VECTOR INDEX i ON t(e) DISTANCE_MEASURE = COSINE /* x */",
			"CALL mysql.cloudsql_vector_create_index(DATABASE(), NULL, 't', 'e', 'i', 'COSINE', NULL)"},
		// The views.
		{"SELECT * FROM information_schema.innodb_vector_indexes",
			"SELECT * FROM mysql.cloudsql_innodb_vector_indexes"},
		{"select index_name from `information_schema`.`INNODB_ALL_VECTOR_INDEXES` where 1",
			"select index_name from mysql.cloudsql_innodb_all_vector_indexes where 1"},
	} {
		got, changed, err := RewriteVectorSQL(c.in)
		if err != nil || !changed || got != c.want {
			t.Errorf("RewriteVectorSQL(%q) = %q, %v, %v; want %q", c.in, got, changed, err, c.want)
		}
	}
	for _, q := range []string{
		"SELECT 'information_schema.innodb_vector_indexes'",
		"SELECT * FROM information_schema.innodb_vector_indexes_memory_x",
		"DROP INDEX vectorIndex ON books",
		"ALTER TABLE books DROP INDEX vectorIndex",
	} {
		if got, changed, err := RewriteVectorSQL(q); changed || err != nil || got != q {
			t.Errorf("RewriteVectorSQL(%q) = %q, %v, %v; want it unchanged", q, got, changed, err)
		}
	}
	for _, c := range []struct {
		in   string
		code uint16
		msg  string
	}{
		{"CREATE VECTOR INDEX i ON t(e) USING SCANN", 1064, "DISTANCE_MEASURE is required"},
		{"CREATE VECTOR INDEX i ON t(e) DISTANCE_MEASURE = EUCLID", 1231, "'EUCLID'"},
		{"CREATE VECTOR INDEX i ON t(e) QUANTIZER = SQ4 DISTANCE_MEASURE = COSINE", 1235, "SQ8 is the only supported value"},
		{"CREATE VECTOR INDEX i ON t(e) DISTANCE_MEASURE = COSINE NUM_LEAVES = 0", 1231, "NUM_LEAVES"},
		{"CREATE VECTOR INDEX i ON t(e) DISTANCE_MEASURE = COSINE DISTANCE_MEASURE = COSINE", 1064, "syntax"},
		{"CREATE VECTOR INDEX i ON t(e, f) DISTANCE_MEASURE = COSINE", 1064, "syntax"},
		{"ALTER TABLE t ADD COLUMN x INT, ADD VECTOR INDEX i(e) DISTANCE_MEASURE = COSINE", 1064, "syntax"},
		{"CREATE TABLE t (id INT PRIMARY KEY, e VECTOR(3) USING VARBINARY) PARTITION BY HASH(id) PARTITIONS 2", 1235, "partitioning"},
		{"CREATE TABLE t (id INT PRIMARY KEY, e VECTOR(3) USING VARBINARY GENERATED ALWAYS AS (string_to_vector('[1,2,3]')))", 1235, "generated"},
		{"CREATE TABLE t (id INT PRIMARY KEY, e VECTOR(3) USING VARBINARY AS (x))", 1235, "generated"},
	} {
		_, _, err := RewriteVectorSQL(c.in)
		if err == nil || err.Code != c.code || !strings.Contains(err.Message, c.msg) {
			t.Errorf("RewriteVectorSQL(%q) error = %v; want %d %q", c.in, err, c.code, c.msg)
		}
	}
	// The vector column's CHECK is named after its table, so a second
	// vector column in a later statement is a duplicate constraint name.
	for _, c := range []struct{ in, name string }{
		{"CREATE TABLE IF NOT EXISTS db1.`bo``oks` (e VECTOR(1) USING VARBINARY)", "`bo``oks_cloudsql_vector`"},
		{"CREATE TEMPORARY TABLE t (e VECTOR(1) USING VARBINARY)", "`t_cloudsql_vector`"},
		{"ALTER TABLE " + strings.Repeat("a", 64) + " ADD e VECTOR(1) USING VARBINARY", "`" + strings.Repeat("a", 48) + "_cloudsql_vector`"},
	} {
		got, _, err := RewriteVectorSQL(c.in)
		if err != nil || !strings.Contains(got, "CONSTRAINT "+c.name+" CHECK") {
			t.Errorf("RewriteVectorSQL(%q) = %q, %v; want constraint %s", c.in, got, err, c.name)
		}
	}
}
