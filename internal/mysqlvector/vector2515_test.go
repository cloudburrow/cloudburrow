package mysqlvector

import (
	"regexp"
	"strings"
	"testing"
)

var searchIn = regexp.MustCompile(`mysql\.cloudsql_vector_search_in\(DATABASE\(\), '((?:[^']|'')*)', ([0-9]+), (.*?), (NULL|-?[0-9]+)\), 1\) <> 0, NULL, `)

// runtimeDecisions lists the server-resolved decisions RewriteVectorSQL
// adds to q, as "call index, options, limit", and the targets they share.
func runtimeDecisions(t *testing.T, q string) (targets string, got []string) {
	t.Helper()
	out, _, err := RewriteVectorSQL(q)
	if err != nil {
		t.Fatalf("RewriteVectorSQL(%q): %v", q, err)
	}
	for _, m := range searchIn.FindAllStringSubmatch(out, -1) {
		if targets != "" && m[1] != targets {
			t.Errorf("%q: two target lists, %s and %s", q, targets, m[1])
		}
		targets = strings.ReplaceAll(m[1], "''", "'")
		got = append(got, m[2]+", "+m[3]+", "+m[4])
	}
	return targets, got
}

// TestApproxDistanceJoins2515 (#2515): in a join, an unqualified embedding
// column belongs to the table that has it, which only the server knows, so
// the connector passes the column and each scope's tables to
// mysql.cloudsql_vector_search_in; a qualified column, or a block of one
// table, is still decided by name.
func TestApproxDistanceJoins2515(t *testing.T) {
	const ad = "approx_distance(embedding, v, 'distance_measure=cosine')"
	for _, c := range []struct {
		q, targets string
		want       []string
	}{
		// The issue's case: the column is the second table's.
		{"SELECT b.title FROM authors a JOIN books b ON a.id = b.author_id ORDER BY " + ad + " LIMIT 4",
			`[{"c":"embedding","s":[{"b":[{"t":"authors"},{"t":"books"}]}]}]`, []string{"0, 'distance_measure=cosine', 4"}},
		// Comma joins, a database, quoted names, a select-list call.
		{"SELECT approx_distance(`embedding`, v, 'distance_measure=cosine') d FROM authors, `vec`.`books` ORDER BY d LIMIT 3",
			`[{"c":"embedding","s":[{"b":[{"t":"authors"},{"d":"vec","t":"books"}]}]}]`, []string{"0, 'distance_measure=cosine', 3"}},
		// Parenthesised and outer joins.
		{"SELECT 1 FROM (authors LEFT JOIN books USING (id)) CROSS JOIN shelves ORDER BY " + ad + " LIMIT 2",
			`[{"c":"embedding","s":[{"b":[{"t":"authors"},{"t":"books"},{"t":"shelves"}]}]}]`, []string{"0, 'distance_measure=cosine', 2"}},
		// A derived table can have the column too: the server is told.
		{"SELECT 1 FROM (SELECT * FROM x) s JOIN books ON s.id = books.id ORDER BY " + ad + " LIMIT 2",
			`[{"c":"embedding","s":[{"b":[{"t":"books"}],"x":1}]}]`, []string{"0, 'distance_measure=cosine', 2"}},
		// A subquery's join: the outer block is the next scope.
		{"SELECT * FROM shelves WHERE id IN (SELECT a.id FROM authors a JOIN books b ON a.id = b.id ORDER BY " + ad + " LIMIT 5)",
			`[{"c":"embedding","s":[{"b":[{"t":"authors"},{"t":"books"}]},{"b":[{"t":"shelves"}]}]}]`, []string{"0, 'distance_measure=cosine', 5"}},
		// Two calls: the server counts both, a qualified one included; the
		// second, on a known table, keeps the first's wrapper for its key.
		{"SELECT " + ad + " d FROM authors a JOIN books b ON a.id = b.id ORDER BY approx_distance(b.embedding, v, 'distance_measure=cosine') LIMIT 3",
			`[{"c":"embedding","s":[{"b":[{"t":"authors"},{"t":"books"}]}]},{"t":"books"}]`,
			[]string{"0, 'distance_measure=cosine', 3", "1, 'distance_measure=cosine', 3"}},
		// No table b: that call has no base table, a key of its own.
		{"SELECT " + ad + " d, approx_distance(b.embedding, v, 'distance_measure=cosine') e, approx_distance(books.embedding, v, 'distance_measure=cosine') f FROM authors JOIN books ON 1 LIMIT 3",
			`[{"c":"embedding","s":[{"b":[{"t":"authors"},{"t":"books"}]}]},{},{"t":"books"}]`,
			[]string{"0, 'distance_measure=cosine', 3", "1, 'distance_measure=cosine', 3", "2, 'distance_measure=cosine', 3"}},
	} {
		targets, got := runtimeDecisions(t, c.q)
		if targets != c.targets || strings.Join(got, " | ") != strings.Join(c.want, " | ") {
			t.Errorf("%q:\n targets %s, decisions %q;\n want    %s, %q", c.q, targets, got, c.targets, c.want)
		}
		if out, _, _ := RewriteVectorSQL(c.q); strings.Contains(out, "mysql.cloudsql_vector_search(") {
			t.Errorf("%q: a name-decided search beside the server's: %s", c.q, out)
		}
	}
	// Decided by name: a qualified column, a block of one table, and a
	// derived table or CTE whose column list leaves the column out.
	for _, c := range []struct {
		q    string
		want []string
	}{
		{"SELECT 1 FROM authors a JOIN books b ON a.id = b.id ORDER BY approx_distance(b.embedding, v, 'distance_measure=cosine') LIMIT 4",
			[]string{"NULL, 'books', 'distance_measure=cosine', 4, 1"}},
		{"SELECT 1 FROM books ORDER BY " + ad + " LIMIT 4", []string{"NULL, 'books', 'distance_measure=cosine', 4, 1"}},
		{"SELECT 1 FROM (SELECT id FROM x) AS s (id) JOIN books USING (id) ORDER BY " + ad + " LIMIT 4",
			[]string{"NULL, 'books', 'distance_measure=cosine', 4, 1"}},
		{"WITH c (id, name) AS (SELECT 1, 2) SELECT 1 FROM books JOIN c USING (id) ORDER BY " + ad + " LIMIT 4",
			[]string{"NULL, 'books', 'distance_measure=cosine', 4, 1"}},
	} {
		if got := decisions(t, c.q); strings.Join(got, " | ") != strings.Join(c.want, " | ") {
			t.Errorf("%q: decisions %q; want %q", c.q, got, c.want)
		}
		if targets, _ := runtimeDecisions(t, c.q); targets != "" {
			t.Errorf("%q: server-resolved targets %s, want none", c.q, targets)
		}
	}
	// The statement around the calls is kept byte for byte.
	q := "SELECT /* j */ b.id FROM authors a JOIN books b ON a.id = b.id ORDER BY approx_distance(embedding, v, 'distance_measure=cosine') LIMIT 4 -- end"
	out, _, _ := RewriteVectorSQL(q)
	want := `SELECT /* j */ b.id FROM authors a JOIN books b ON a.id = b.id ORDER BY IF(cloudsql_vector_first() <> 0 AND cloudsql_vector_note(mysql.cloudsql_vector_search_in(DATABASE(), '[{"c":"embedding","s":[{"b":[{"t":"authors"},{"t":"books"}]}]}]', 0, 'distance_measure=cosine', 4), 1) <> 0, NULL, approx_distance(embedding, v, 'distance_measure=cosine')) LIMIT 4 -- end`
	if out != want {
		t.Errorf("RewriteVectorSQL(%q) =\n%q; want\n%q", q, out, want)
	}
}
