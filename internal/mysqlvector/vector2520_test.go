package mysqlvector

import (
	"strings"
	"testing"
)

// TestApproxDistanceOuterRefs2520 (#2520): in a subquery, an unqualified
// column that the block's one table does not have is an outer block's (a
// correlated reference), which only the server can tell, so the call goes
// to mysql.cloudsql_vector_search_in with the block's tables and then each
// outer block's that the subquery sees. A qualifier that names an outer
// table takes it by name.
func TestApproxDistanceOuterRefs2520(t *testing.T) {
	const ad = "approx_distance(embedding, v, 'distance_measure=cosine')"
	for _, c := range []struct {
		q, targets string
		want       []string
	}{
		// The issue's case: embedding is books', not likes'.
		{"SELECT title FROM books WHERE id IN (SELECT book_id FROM likes ORDER BY approx_distance(embedding, @v, 'distance_measure=l2_squared') LIMIT 5)",
			`[{"c":"embedding","s":[{"b":[{"t":"likes"}]},{"b":[{"t":"books"}]}]}]`, []string{"0, 'distance_measure=l2_squared', 5"}},
		// A scalar subquery in the select list, EXISTS, a comparison.
		{"SELECT (SELECT id FROM t ORDER BY " + ad + " LIMIT 1) FROM u",
			`[{"c":"embedding","s":[{"b":[{"t":"t"}]},{"b":[{"t":"u"}]}]}]`, []string{"0, 'distance_measure=cosine', 1"}},
		{"SELECT 1 FROM vec.u WHERE EXISTS (SELECT 1 FROM t WHERE " + ad + " < 0.5 LIMIT 2)",
			`[{"c":"embedding","s":[{"b":[{"t":"t"}]},{"b":[{"d":"vec","t":"u"}]}]}]`, []string{"0, 'distance_measure=cosine', 2"}},
		// Two levels: each outer block in turn.
		{"SELECT 1 FROM a WHERE x IN (SELECT y FROM b WHERE z IN (SELECT w FROM c ORDER BY " + ad + " LIMIT 3))",
			`[{"c":"embedding","s":[{"b":[{"t":"c"}]},{"b":[{"t":"b"}]},{"b":[{"t":"a"}]}]}]`, []string{"0, 'distance_measure=cosine', 3"}},
		// A derived table does not see the FROM clause it is in, but sees
		// the blocks around it (MySQL 8.0.14 and later).
		{"SELECT * FROM u WHERE id IN (SELECT id FROM (SELECT id FROM t ORDER BY " + ad + " LIMIT 5) s) LIMIT 100",
			`[{"c":"embedding","s":[{"b":[{"t":"t"}]},{"b":[{"t":"u"}]}]}]`, []string{"0, 'distance_measure=cosine', 5"}},
		{"SELECT * FROM u WHERE id IN (SELECT s.id FROM w, ((SELECT id FROM t ORDER BY " + ad + " LIMIT 5)) s)",
			`[{"c":"embedding","s":[{"b":[{"t":"t"}]},{"b":[{"t":"u"}]}]}]`, []string{"0, 'distance_measure=cosine', 5"}},
		// A LATERAL one sees it.
		{"SELECT 1 FROM u, LATERAL (SELECT id FROM t ORDER BY " + ad + " LIMIT 2) s",
			`[{"c":"embedding","s":[{"b":[{"t":"t"}]},{"b":[{"t":"u"}]}]}]`, []string{"0, 'distance_measure=cosine', 2"}},
		// A block whose only table is a derived table without the column:
		// the outer block's.
		{"SELECT 1 FROM u WHERE id IN (SELECT id FROM (SELECT 1) AS d (id) ORDER BY " + ad + " LIMIT 2)",
			`[{"c":"embedding","s":[{"b":[]},{"b":[{"t":"u"}]}]}]`, []string{"0, 'distance_measure=cosine', 2"}},
		// The outer call and the inner one: the server counts the calls
		// each resolved table has.
		{"SELECT " + ad + " d FROM books WHERE id IN (SELECT book_id FROM likes ORDER BY " + ad + " LIMIT 5) LIMIT 3",
			`[{"t":"books"},{"c":"embedding","s":[{"b":[{"t":"likes"}]},{"b":[{"t":"books"}]}]}]`,
			[]string{"0, 'distance_measure=cosine', 3", "1, 'distance_measure=cosine', 5"}},
	} {
		targets, got := runtimeDecisions(t, c.q)
		if targets != c.targets || strings.Join(got, " | ") != strings.Join(c.want, " | ") {
			t.Errorf("%q:\n targets %s, decisions %q;\n want    %s, %q", c.q, targets, got, c.targets, c.want)
		}
		if out, _, _ := RewriteVectorSQL(c.q); strings.Contains(out, "mysql.cloudsql_vector_search(") {
			t.Errorf("%q: a name-decided search beside the server's: %s", c.q, out)
		}
	}
	// Decided by name: no outer block, an outer block of no table, a
	// derived table that does not see its FROM clause, a UNION's other
	// SELECT, a derived table whose column list names the column, and a
	// qualifier, an outer table's included.
	for _, c := range []struct {
		q    string
		want []string
	}{
		{"SELECT 1 FROM books ORDER BY " + ad + " LIMIT 4", []string{"NULL, 'books', 'distance_measure=cosine', 4, 1"}},
		{"SELECT (SELECT id FROM t ORDER BY " + ad + " LIMIT 1) FROM DUAL", []string{"NULL, 't', 'distance_measure=cosine', 1, 1"}},
		{"SELECT s.id FROM u JOIN (SELECT id FROM t ORDER BY " + ad + " LIMIT 9) AS s ON u.id = s.id",
			[]string{"NULL, 't', 'distance_measure=cosine', 9, 1"}},
		{"SELECT id FROM u UNION ALL (SELECT id FROM t ORDER BY " + ad + " LIMIT 5)",
			[]string{"NULL, 't', 'distance_measure=cosine', 5, 1"}},
		{"(SELECT id FROM t ORDER BY " + ad + " LIMIT 5) UNION (SELECT id FROM u)",
			[]string{"NULL, 't', 'distance_measure=cosine', 5, 1"}},
		{"SELECT 1 FROM u WHERE id IN (SELECT id FROM (SELECT 1, 2) AS d (id, embedding) ORDER BY " + ad + " LIMIT 2)",
			[]string{"NULL, NULL, 'distance_measure=cosine', 2, 1"}},
		{"SELECT 1 FROM books b WHERE id IN (SELECT book_id FROM likes ORDER BY approx_distance(b.embedding, v, 'distance_measure=cosine') LIMIT 5)",
			[]string{"NULL, 'books', 'distance_measure=cosine', 5, 1"}},
		{"SELECT 1 FROM vec.books WHERE id IN (SELECT book_id FROM likes l ORDER BY approx_distance(vec.books.embedding, v, 'distance_measure=cosine') LIMIT 5)",
			[]string{"'vec', 'books', 'distance_measure=cosine', 5, 1"}},
		{"SELECT 1 FROM books WHERE id IN (SELECT book_id FROM likes ORDER BY approx_distance(likes.embedding, v, 'distance_measure=cosine') LIMIT 5)",
			[]string{"NULL, 'likes', 'distance_measure=cosine', 5, 1"}},
		// A derived table does not see the FROM clause it is in, so an
		// alias there is not its own.
		{"SELECT 1 FROM books b, (SELECT id FROM t ORDER BY approx_distance(b.embedding, v, 'distance_measure=cosine') LIMIT 5) s",
			[]string{"NULL, NULL, 'distance_measure=cosine', 5, 1"}},
	} {
		if got := decisions(t, c.q); strings.Join(got, " | ") != strings.Join(c.want, " | ") {
			t.Errorf("%q: decisions %q; want %q", c.q, got, c.want)
		}
		if targets, _ := runtimeDecisions(t, c.q); targets != "" {
			t.Errorf("%q: server-resolved targets %s, want none", c.q, targets)
		}
	}
}
