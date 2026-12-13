package mysqlvector

import (
	"database/sql"
	"testing"
)

// TestVectorPreviewProcedures2666 (#2666): the Preview procedures
// mysql.create_vector_index, mysql.alter_vector_index and
// mysql.drop_vector_index, as work-with-vectors-preview gives them (read
// 2026-12-13), reach the server as the client wrote them, and their OK has
// the MUTATIONS triggers follow the indexes, as a CREATE VECTOR INDEX's
// does; a call of another procedure, or one in a comment or a string,
// does not.
func TestVectorPreviewProcedures2666(t *testing.T) {
	for _, q := range []string{
		"CALL mysql.create_vector_index('vectorIndex', 'dbname.books', 'embedding', 'index_type=BRUTE_FORCE, distance_measure=L2_SQUARED')",
		"call MYSQL.Create_Vector_Index('vectorIndex',\n 'db.books', 'embedding', 'index_type=TREE_SQ, distance_measure=l2_squared')",
		"/* rebuild */ CALL `mysql`.`alter_vector_index`('db.vectorIndex', '')",
		"CALL mysql . drop_vector_index ('db.vectorIndex')",
		"-- drop it\nCALL mysql.drop_vector_index('db.vectorIndex');",
	} {
		out, changed, err := RewriteVectorSQL(q)
		if err != nil || changed || out != q {
			t.Errorf("RewriteVectorSQL(%q) = %q, %v, %v; want it unchanged", q, out, changed, err)
		}
		if !armsVectorTriggers(q) || armOf(q, out) == nil {
			t.Errorf("%q does not arm the MUTATIONS triggers", q)
		}
	}
	for _, q := range []string{
		"CALL mysql.create_vector_indexes('a', 'b.c', 'd', '')",
		"CALL other.create_vector_index('a', 'b.c', 'd', '')",
		"CALL create_vector_index('a', 'b.c', 'd', '')",
		"SELECT 'CALL mysql.drop_vector_index(1)'",
		"/* CALL mysql.drop_vector_index('db.i') */ SELECT 1",
		"SELECT * FROM mysql.vector_indexes",
	} {
		if armsVectorTriggers(q) {
			t.Errorf("%q arms the MUTATIONS triggers", q)
		}
	}
}

// TestVectorTreeMemory2666: a renamed Preview index keeps the memory its
// type takes (#2666), and a GA index's is num_leaves * dimensions * 8.
func TestVectorTreeMemory2666(t *testing.T) {
	for _, c := range []struct {
		config string
		valid  bool
		want   int64
	}{
		{"", false, 10 * 3 * 8},
		{`{"INDEX_TYPE": {"value": "TREE_SQ", "source": "D"}}`, true, 10 * 3 * 8},
		{`{"INDEX_TYPE": {"value": "BRUTE_FORCE", "source": "C"}, "cloudsql_preview": {"options": "", "index_memory": 12000}}`, true, 12000},
		{`not json`, true, 10 * 3 * 8},
	} {
		if got := vectorTreeMemory(10, 3, sql.NullString{String: c.config, Valid: c.valid}); got != c.want {
			t.Errorf("vectorTreeMemory(10, 3, %q) = %d, want %d", c.config, got, c.want)
		}
	}
}
