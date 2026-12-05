package sqladmin

import (
	"regexp"
	"strings"
	"testing"
)

var searchDecision = regexp.MustCompile(`mysql\.cloudsql_vector_search\(DATABASE\(\), (.*?), ([0-9]+)\), 1\) <> 0, NULL, `)

// decisions lists the search decisions RewriteVectorSQL adds to q, as
// "db, table, options, limit, calls".
func decisions(t *testing.T, q string) []string {
	t.Helper()
	out, changed, err := RewriteVectorSQL(q)
	if err != nil {
		t.Fatalf("RewriteVectorSQL(%q): %v", q, err)
	}
	var got []string
	for _, m := range searchDecision.FindAllStringSubmatch(out, -1) {
		got = append(got, m[1]+", "+m[2])
	}
	if changed != (len(got) > 0) {
		t.Errorf("RewriteVectorSQL(%q) = %q, changed %v", q, out, changed)
	}
	return got
}

// TestApproxDistanceGoogleExamples2509 (#2509): every approx_distance
// example of docs.cloud.google.com/sql/docs/mysql/search-filter-vector-embeddings
// and understand-example-embedding-workflow (read 2026-12-03), copied
// verbatim, names its base table and LIMIT in the search decision, so it
// searches the index: the ORDER BY form after FROM (Google's main example)
// as well as the select-list form.
func TestApproxDistanceGoogleExamples2509(t *testing.T) {
	for _, c := range []struct {
		name, q string
		want    []string
	}{
		{"ANN, ordering by distance", `# Ordering by distance
SELECT title
FROM books
ORDER BY approx_distance(embedding, string_to_vector('[1,2,3]'), 'distance_measure=l2_squared')
LIMIT 4;`, []string{"NULL, 'books', 'distance_measure=l2_squared', 4, 1"}},
		{"ANN, selecting the distance value", `# Selecting the distance value
SELECT
  approx_distance(
    embedding_name,
    string_to_vector('[1,2,3]'),
    'distance_measure=cosine,num_leaves_to_search=3')
    dist
FROM table
ORDER BY dist
LIMIT limit_value;`, []string{"NULL, 'table', 'distance_measure=cosine,num_leaves_to_search=3', NULL, 1"}},
		{"ANN tab 2, ordering by distance", `# Ordering by distance
SELECT title
FROM books
ORDER BY approx_distance(embedding, string_to_vector('[1,2,3]'),
                         'distance_measure=l2_squared')
LIMIT 4;`, []string{"NULL, 'books', 'distance_measure=l2_squared', 4, 1"}},
		{"ANN tab 2, selecting the distance value", `# Selecting the distance value
SELECT
    approx_distance
        (embedding, string_to_vector('[1,2,3]'),
         'distance_measure=l2_squared') dist
FROM table
ORDER BY dist
LIMIT 4;`, []string{"NULL, 'table', 'distance_measure=l2_squared', 4, 1"}},
		{"filter", `SELECT id FROM products WHERE price < 100
ORDER BY approx_distance(embedding, @query_vector,'distance_measure=cosine')
LIMIT 11;`, []string{"NULL, 'products', 'distance_measure=cosine', 11, 1"}},
		{"iterative filtering", `EXPLAIN FORMAT=TREE
SELECT * FROM t1 WHERE next_id BETWEEN 15 AND 100
ORDER BY approx_distance(embedding, string_to_vector('[1,2,3]'), 'distance_measure=l2_squared')
LIMIT 10;`, []string{"NULL, 't1', 'distance_measure=l2_squared', 10, 1"}},
		{"example walkthrough, ORDER BY", `SELECT title
FROM books
ORDER BY approx_distance(embedding, string_to_vector('[1,2,3]'), 'distance_measure=l2_squared')
LIMIT 4;`, []string{"NULL, 'books', 'distance_measure=l2_squared', 4, 1"}},
		{"example walkthrough, select list", `SELECT approx_distance(embedding, string_to_vector('[1,2,3]'), 'distance_measure=cosine') dist
FROM books
ORDER BY dist
LIMIT 4;`, []string{"NULL, 'books', 'distance_measure=cosine', 4, 1"}},
		{"embedding workflow", `select id, name from items order by approx_distance(complaint_embedding , @query_vector,'distance_measure=cosine') limit 10;`,
			[]string{"NULL, 'items', 'distance_measure=cosine', 10, 1"}},
	} {
		got := decisions(t, c.q)
		if strings.Join(got, " | ") != strings.Join(c.want, " | ") {
			t.Errorf("%s: decisions %q; want %q", c.name, got, c.want)
		}
	}
}

// TestApproxDistanceBlocks2509 (#2509): the decision takes the table and
// LIMIT of the query block the call is in, from SQL tokens: comments,
// strings, quoted identifiers and case do not move it, nor does a FROM in
// a subquery, a function's arguments or another statement.
func TestApproxDistanceBlocks2509(t *testing.T) {
	const ad = "approx_distance(embedding, v, 'distance_measure=cosine')"
	for _, c := range []struct {
		q    string
		want []string
	}{
		// WHERE, both orders of clauses, case.
		{"SELECT id FROM t WHERE " + ad + " < 0.5 LIMIT 3", []string{"NULL, 't', 'distance_measure=cosine', 3, 1"}},
		{"select ID from `my db`.`bo``oks` b order by APPROX_DISTANCE(b.embedding, v, 'distance_measure=cosine') limit 7",
			[]string{"'my db', 'bo`oks', 'distance_measure=cosine', 7, 1"}},
		// Comments and strings that hold FROM, LIMIT or the call itself.
		{"SELECT 'FROM x LIMIT 9' a /* FROM y */ FROM -- FROM z\n t # LIMIT 99\n ORDER BY " + ad + " LIMIT 2",
			[]string{"NULL, 't', 'distance_measure=cosine', 2, 1"}},
		{"SELECT \"approx_distance(a, b, c)\", 'it''s FROM u' FROM t ORDER BY " + ad + " LIMIT 5",
			[]string{"NULL, 't', 'distance_measure=cosine', 5, 1"}},
		{"SELECT 1 FROM t WHERE c = 'x\\' FROM u' ORDER BY " + ad + " LIMIT 4", []string{"NULL, 't', 'distance_measure=cosine', 4, 1"}},
		// An executable comment is code.
		{"SELECT id FROM t /*!80000 ORDER BY " + ad + " LIMIT 6 */", []string{"NULL, 't', 'distance_measure=cosine', 6, 1"}},
		// A FROM inside a function's arguments is not the block's.
		{"SELECT EXTRACT(YEAR FROM d), TRIM(LEADING 'x' FROM s) FROM t ORDER BY " + ad + " LIMIT 8",
			[]string{"NULL, 't', 'distance_measure=cosine', 8, 1"}},
		// The call in a subquery takes the subquery's table and LIMIT.
		{"SELECT * FROM u WHERE id IN (SELECT id FROM (SELECT id FROM t ORDER BY " + ad + " LIMIT 5) s) LIMIT 100",
			[]string{"NULL, 't', 'distance_measure=cosine', 5, 1"}},
		{"SELECT s.id FROM (SELECT id, " + ad + " d FROM t ORDER BY d LIMIT 9) AS s JOIN u ON u.id = s.id LIMIT 2",
			[]string{"NULL, 't', 'distance_measure=cosine', 9, 1"}},
		{"SELECT (SELECT id FROM t ORDER BY " + ad + " LIMIT 1) FROM u", []string{"NULL, 't', 'distance_measure=cosine', 1, 1"}},
		// A call on a derived table or a CTE has no base table.
		{"SELECT id FROM (SELECT * FROM t) s ORDER BY approx_distance(s.embedding, v, 'distance_measure=cosine') LIMIT 3",
			[]string{"NULL, NULL, 'distance_measure=cosine', 3, 1"}},
		{"WITH c AS (SELECT * FROM t) SELECT id FROM c ORDER BY " + ad + " LIMIT 3", []string{"NULL, NULL, 'distance_measure=cosine', 3, 1"}},
		{"WITH c (a) AS (SELECT 1) SELECT id FROM c, t ORDER BY " + ad + " LIMIT 3", []string{"NULL, 't', 'distance_measure=cosine', 3, 1"}},
		// Joins: the qualifier picks the table, by alias or by name.
		{"SELECT b.id FROM authors a JOIN books b ON a.id = b.author_id WHERE a.x = 1 ORDER BY approx_distance(b.embedding, v, 'distance_measure=cosine') LIMIT 4",
			[]string{"NULL, 'books', 'distance_measure=cosine', 4, 1"}},
		{"SELECT 1 FROM authors LEFT OUTER JOIN vec.books USING (id) ORDER BY approx_distance(vec.books.embedding, v, 'distance_measure=cosine') LIMIT 4",
			[]string{"'vec', 'books', 'distance_measure=cosine', 4, 1"}},
		{"SELECT 1 FROM authors, books FORCE INDEX (PRIMARY) ORDER BY approx_distance(books.embedding, v, 'distance_measure=cosine') LIMIT 4",
			[]string{"NULL, 'books', 'distance_measure=cosine', 4, 1"}},
		{"SELECT 1 FROM (authors AS a STRAIGHT_JOIN books PARTITION (p0) bk) ORDER BY approx_distance(bk.embedding, v, 'distance_measure=cosine') LIMIT 4",
			[]string{"NULL, 'books', 'distance_measure=cosine', 4, 1"}},
		// ANSI_QUOTES names.
		{"SELECT 1 FROM \"vec\".\"books\" ORDER BY " + ad + " LIMIT 4", []string{"'vec', 'books', 'distance_measure=cosine', 4, 1"}},
		// UNION: each SELECT is its own block.
		{"SELECT id FROM t ORDER BY id LIMIT 3 UNION ALL (SELECT id FROM u ORDER BY " + ad + " LIMIT 5)",
			[]string{"NULL, 'u', 'distance_measure=cosine', 5, 1"}},
		// Data changes.
		{"UPDATE LOW_PRIORITY t SET x = 1 ORDER BY " + ad + " LIMIT 2", []string{"NULL, 't', 'distance_measure=cosine', 2, 1"}},
		{"DELETE FROM t ORDER BY " + ad + " LIMIT 2", []string{"NULL, 't', 'distance_measure=cosine', 2, 1"}},
		{"INSERT INTO r (id) SELECT id FROM t ORDER BY " + ad + " LIMIT 2", []string{"NULL, 't', 'distance_measure=cosine', 2, 1"}},
		// LIMIT forms.
		{"SELECT id FROM t ORDER BY " + ad + " LIMIT 10 OFFSET 20", []string{"NULL, 't', 'distance_measure=cosine', 10, 1"}},
		{"SELECT id FROM t ORDER BY " + ad + " LIMIT 20, 10", []string{"NULL, 't', 'distance_measure=cosine', 10, 1"}},
		{"SELECT id FROM t ORDER BY " + ad + " LIMIT ?", []string{"NULL, 't', 'distance_measure=cosine', -1, 1"}},
		{"SELECT id FROM t ORDER BY " + ad, []string{"NULL, 't', 'distance_measure=cosine', NULL, 1"}},
		// Options: literals and variables are read; a placeholder is not.
		{"SELECT id FROM t ORDER BY approx_distance(embedding, v, _utf8mb4'distance_measure=L2_SQUARED') LIMIT 3",
			[]string{"NULL, 't', _utf8mb4'distance_measure=L2_SQUARED', 3, 1"}},
		{"SELECT id FROM t ORDER BY approx_distance(embedding, v, @opts) LIMIT 3", []string{"NULL, 't', @opts, 3, 1"}},
		{"SELECT id FROM t ORDER BY approx_distance(embedding, ?, ?) LIMIT 3", []string{"NULL, 't', NULL, 3, 1"}},
		{"SELECT id FROM t ORDER BY approx_distance(embedding, v, CONCAT('distance_measure=', (SELECT m FROM x))) LIMIT 3",
			[]string{"NULL, 't', NULL, 3, 1"}},
		// Two calls on one table count together; calls on two tables
		// get a decision each.
		{"SELECT " + ad + " d FROM t ORDER BY " + ad + " LIMIT 3", []string{"NULL, 't', 'distance_measure=cosine', 3, 2"}},
		{"SELECT (SELECT id FROM t ORDER BY " + ad + " LIMIT 1), (SELECT id FROM u ORDER BY " + ad + " LIMIT 2) FROM DUAL",
			[]string{"NULL, 't', 'distance_measure=cosine', 1, 1", "NULL, 'u', 'distance_measure=cosine', 2, 1"}},
		// The second of two statements.
		{"SELECT 1 FROM x LIMIT 50; SELECT id FROM t ORDER BY " + ad + " LIMIT 3", []string{"NULL, 't', 'distance_measure=cosine', 3, 1"}},
		// A quoted function name is still the function.
		{"SELECT id FROM t ORDER BY `approx_distance` (embedding, v, 'distance_measure=cosine') LIMIT 3",
			[]string{"NULL, 't', 'distance_measure=cosine', 3, 1"}},
	} {
		got := decisions(t, c.q)
		if strings.Join(got, " | ") != strings.Join(c.want, " | ") {
			t.Errorf("%q: decisions %q; want %q", c.q, got, c.want)
		}
	}
	// No call in code: nothing changes.
	for _, q := range []string{
		"SELECT 'ORDER BY approx_distance(a, b, c)' FROM t",
		"SELECT 1 FROM t -- approx_distance(a, b, c)",
		"SELECT 1 FROM t # approx_distance(a, b, c)\n",
		"SELECT `approx_distance(a, b, c)` FROM t",
		"SELECT db.approx_distance(a, b, c) FROM t",
		"SELECT @approx_distance FROM t",
	} {
		if got, changed, err := RewriteVectorSQL(q); changed || err != nil || got != q {
			t.Errorf("RewriteVectorSQL(%q) = %q, %v, %v; want it unchanged", q, got, changed, err)
		}
	}
	// The rest of the statement is kept byte for byte.
	q := "SELECT /*+ NO_ICP(t) */ id FROM t ORDER BY approx_distance(e, v, 'distance_measure=cosine') DESC, id LIMIT 3 -- end"
	out, _, _ := RewriteVectorSQL(q)
	want := "SELECT /*+ NO_ICP(t) */ id FROM t ORDER BY IF(cloudsql_vector_note(mysql.cloudsql_vector_search(DATABASE(), NULL, 't', 'distance_measure=cosine', 3, 1), 1) <> 0, NULL, approx_distance(e, v, 'distance_measure=cosine')) DESC, id LIMIT 3 -- end"
	if out != want {
		t.Errorf("RewriteVectorSQL(%q) =\n%q; want\n%q", q, out, want)
	}
}
