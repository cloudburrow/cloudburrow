package mysqlvector

import (
	"strings"
	"testing"
)

// TestRewriteApproxDistance2463 (#2463): the connector adds the search
// decision, once per statement, to the first approx_distance call.
func TestRewriteApproxDistance2463(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"SELECT id, approx_distance(embedding, string_to_vector('[1,2]'), 'distance_measure=l2_squared') d FROM books ORDER BY d LIMIT 5",
			"SELECT id, IF(cloudsql_vector_first() <> 0 AND cloudsql_vector_note(mysql.cloudsql_vector_search(DATABASE(), NULL, 'books', 'distance_measure=l2_squared', 5, 1), 1) <> 0, NULL, approx_distance(embedding, string_to_vector('[1,2]'), 'distance_measure=l2_squared')) d FROM books"},
		{"select approx_distance(e, ?, ?) from `vec`.`t` limit 3, ?",
			"IF(cloudsql_vector_first() <> 0 AND cloudsql_vector_note(mysql.cloudsql_vector_search(DATABASE(), 'vec', 't', NULL, -1, 1), 1) <> 0, NULL, approx_distance(e, ?, ?)) from"},
		{"SELECT approx_distance(e, q, 'distance_measure=cosine'), APPROX_DISTANCE(e, q, 'distance_measure=cosine') FROM t",
			"cloudsql_vector_note(mysql.cloudsql_vector_search(DATABASE(), NULL, 't', 'distance_measure=cosine', NULL, 2), 1) <> 0, NULL, approx_distance(e, q, 'distance_measure=cosine')), APPROX_DISTANCE(e, q, 'distance_measure=cosine') FROM t"},
		{"SELECT approx_distance(e, f(a, b), 'distance_measure=cosine') FROM t LIMIT 20000",
			"cloudsql_vector_note(mysql.cloudsql_vector_search(DATABASE(), NULL, 't', 'distance_measure=cosine', 20000, 1), 1) <> 0, NULL, approx_distance(e, f(a, b), 'distance_measure=cosine')) FROM t LIMIT 20000"},
	} {
		got, changed, err := RewriteVectorSQL(c.in)
		if err != nil || !changed || !strings.Contains(got, c.want) {
			t.Errorf("RewriteVectorSQL(%q) = %q, %v, %v; want it to contain %q", c.in, got, changed, err, c.want)
		}
	}
	for _, q := range []string{"SELECT 'approx_distance(a, b, c)' FROM t", "SELECT approx_distance(a, b) FROM t", "SELECT 1 /* approx_distance(a,b,c) */"} {
		if got, changed, err := RewriteVectorSQL(q); changed || err != nil || got != q {
			t.Errorf("RewriteVectorSQL(%q) = %q, %v, %v; want it unchanged", q, got, changed, err)
		}
	}
	if got, _, _ := RewriteVectorSQL("SELECT * FROM information_schema.innodb_vector_indexes_memory"); got != "SELECT * FROM mysql.cloudsql_innodb_vector_indexes_memory" {
		t.Errorf("innodb_vector_indexes_memory: %q", got)
	}
}
