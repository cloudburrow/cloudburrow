package spannerfront

import (
	"strings"
	"testing"

	"cloud.google.com/go/spanner/apiv1/spannerpb"
)

// TestPlanJoinUsingSeeks (#2340): a join written USING (col) plans as the
// same join written ON left.col = right.col: the inner side seeks on the
// join keys, and a Hash or Merge Join has the keys as its Condition. Real
// Spanner plans both forms the same way. NATURAL is not in Spanner's
// grammar and stays refused.
func TestPlanJoinUsingSeeks(t *testing.T) {
	for _, pg := range []bool{false, true} {
		sc := docsSchema(pg)
		for _, c := range []struct{ using, on string }{
			{"SELECT a.AlbumTitle FROM Singers AS s JOIN Albums AS a USING (SingerId)",
				"SELECT a.AlbumTitle FROM Singers AS s JOIN Albums AS a ON s.SingerId = a.SingerId"},
			{"SELECT so.SongName FROM Albums AS a INNER JOIN Songs AS so USING (SingerId, AlbumId)",
				"SELECT so.SongName FROM Albums AS a INNER JOIN Songs AS so ON a.SingerId = so.SingerId AND a.AlbumId = so.AlbumId"},
			// no aliases: the tables' names qualify the keys
			{"SELECT AlbumTitle FROM Singers JOIN Albums USING (SingerId)",
				"SELECT AlbumTitle FROM Singers JOIN Albums ON Singers.SingerId = Albums.SingerId"},
			{"SELECT a.AlbumTitle FROM Singers AS s LEFT JOIN Albums AS a USING (SingerId)",
				"SELECT a.AlbumTitle FROM Singers AS s LEFT JOIN Albums AS a ON s.SingerId = a.SingerId"},
			{"SELECT a.AlbumTitle FROM Singers AS s RIGHT JOIN Albums AS a USING (SingerId)",
				"SELECT a.AlbumTitle FROM Singers AS s RIGHT JOIN Albums AS a ON s.SingerId = a.SingerId"},
			{"SELECT a.AlbumTitle FROM Singers AS s FULL JOIN Albums AS a USING (SingerId)",
				"SELECT a.AlbumTitle FROM Singers AS s FULL JOIN Albums AS a ON s.SingerId = a.SingerId"},
			{"SELECT a.AlbumTitle FROM Singers AS s JOIN@{JOIN_METHOD=HASH_JOIN} Albums AS a USING (SingerId)",
				"SELECT a.AlbumTitle FROM Singers AS s JOIN@{JOIN_METHOD=HASH_JOIN} Albums AS a ON s.SingerId = a.SingerId"},
			// a chain: the second USING's left key is the first table's
			{"SELECT so.SongName FROM Singers AS s JOIN Albums AS a USING (SingerId) JOIN Songs AS so USING (SingerId, AlbumId)",
				"SELECT so.SongName FROM Singers AS s JOIN Albums AS a ON s.SingerId = a.SingerId JOIN Songs AS so ON s.SingerId = so.SingerId AND a.AlbumId = so.AlbumId"},
			// after a FULL join, USING's column is COALESCE(left, right);
			// after a RIGHT join, the right side's
			{"SELECT so.SongName FROM Singers AS s FULL JOIN Albums AS a USING (SingerId) JOIN Songs AS so USING (SingerId)",
				"SELECT so.SongName FROM Singers AS s FULL JOIN Albums AS a ON s.SingerId = a.SingerId JOIN Songs AS so ON COALESCE(s.SingerId, a.SingerId) = so.SingerId"},
			{"SELECT so.SongName FROM Singers AS s RIGHT JOIN Albums AS a USING (SingerId) LEFT JOIN Songs AS so USING (SingerId)",
				"SELECT so.SongName FROM Singers AS s RIGHT JOIN Albums AS a ON s.SingerId = a.SingerId LEFT JOIN Songs AS so ON a.SingerId = so.SingerId"},
		} {
			u, o := c.using, c.on
			if pg {
				if strings.Contains(u, "@{") {
					continue
				}
				u, o = strings.ToLower(u), strings.ToLower(o)
			}
			un, _ := planFor(t, sc, u)
			on, _ := planFor(t, sc, o)
			if got, want := shapeOf(un), shapeOf(on); got != want {
				t.Errorf("pg=%v %s\nplans as\n%s\nwant the ON form's\n%s", pg, u, got, want)
			}
		}
	}
	for _, sql := range []string{"SELECT * FROM Singers NATURAL JOIN Albums"} {
		if _, _, err := parseQuerySQL(sql, false); err == nil {
			t.Errorf("%s: parsed; Spanner's grammar has no NATURAL join", sql)
		}
	}
}

// shapeOf is a plan's operators, scan targets, seekable key sizes and link
// types, without the conditions' text (which names the keys either way).
func shapeOf(nodes []*spannerpb.PlanNode) string {
	var b strings.Builder
	for _, n := range nodes {
		if n.GetKind() != spannerpb.PlanNode_RELATIONAL {
			continue
		}
		md := n.GetMetadata().GetFields()
		b.WriteString(n.GetDisplayName())
		for _, k := range []string{"scan_type", "scan_target", "Full scan", "seekable_key_size", "join_type", "call_type"} {
			if v := md[k].GetStringValue(); v != "" {
				b.WriteString(" " + k + "=" + v)
			}
		}
		for _, l := range n.GetChildLinks() {
			b.WriteString(" [" + l.GetType() + "]")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// TestPlanJoinUsingMergedKeys (#2340): the rows each operator counts for a
// USING join read its columns as Spanner merges them (Google's query
// syntax page, USING clause): the first table's after an INNER or LEFT
// join, the second's after a RIGHT join, COALESCE(left, right) after a
// FULL join. The counts keep the join's USING clause, so an unqualified
// USING column in the WHERE clause names the merged column, and a WHERE
// condition stays above a RIGHT or FULL join, whose padded side it would
// otherwise filter before the join.
func TestPlanJoinUsingMergedKeys(t *testing.T) {
	sc := docsSchema(false)
	rowsOf := func(sql string) map[string][]string {
		_, root := planFor(t, sc, sql)
		out := map[string][]string{}
		var walk func(o *planOp)
		walk = func(o *planOp) {
			out[o.name] = append(out[o.name], o.rows)
			for _, k := range o.kids {
				if k.rel != nil {
					walk(k.rel)
				}
			}
		}
		walk(root)
		return out
	}
	has := func(list []string, sub string) bool {
		for _, s := range list {
			if strings.Contains(s, sub) {
				return true
			}
		}
		return false
	}
	for _, c := range []struct {
		sql, op string
		want    []string // in that operator's rows SQL
		not     []string // in no operator's rows SQL
	}{
		{"SELECT so.SongName FROM Singers AS s FULL JOIN Albums AS a USING (SingerId) JOIN Songs AS so USING (SingerId)", "Cross Apply",
			[]string{"FROM Singers AS s FULL OUTER JOIN Albums AS a USING (SingerId) INNER JOIN Songs AS so USING (SingerId)", "COALESCE(s.SingerId, a.SingerId) = so.SingerId"}, nil},
		{"SELECT so.SongName FROM Singers AS s RIGHT JOIN Albums AS a USING (SingerId) JOIN Songs AS so USING (SingerId)", "Cross Apply",
			[]string{"(a.SingerId = so.SingerId)"}, []string{"s.SingerId = so.SingerId"}},
		{"SELECT so.SongName FROM Singers AS s LEFT JOIN Albums AS a USING (SingerId) JOIN Songs AS so USING (SingerId)", "Cross Apply",
			[]string{"(s.SingerId = so.SingerId)"}, nil},
		// an unqualified USING column in WHERE: the counts keep USING, so
		// it names the merged column, never an ambiguous CROSS JOIN's
		{"SELECT AlbumTitle FROM Singers JOIN Albums USING (SingerId) WHERE SingerId = 1", "Cross Apply",
			[]string{"FROM Singers INNER JOIN Albums USING (SingerId) WHERE (SingerId = 1)"}, []string{"CROSS JOIN Albums WHERE (SingerId = 1)"}},
		// WHERE over a FULL join filters the joined rows: a Filter above it
		{"SELECT AlbumTitle FROM Singers FULL JOIN Albums USING (SingerId) WHERE SingerId = 1", "Filter",
			[]string{"FROM Singers FULL OUTER JOIN Albums USING (SingerId) WHERE (SingerId = 1)"}, []string{"FROM Singers WHERE (SingerId = 1)"}},
		{"SELECT AlbumTitle FROM Singers AS s RIGHT JOIN Albums AS a USING (SingerId) WHERE s.FirstName IS NULL", "Filter",
			[]string{"FROM Singers AS s RIGHT OUTER JOIN Albums AS a USING (SingerId) WHERE (s.FirstName IS NULL)"}, []string{"FROM Singers AS s WHERE"}},
	} {
		got := rowsOf(c.sql)
		for _, w := range c.want {
			if !has(got[c.op], w) {
				t.Errorf("%s: no %s counts %q; its counts: %q", c.sql, c.op, w, got[c.op])
			}
		}
		for _, n := range c.not {
			for op, list := range got {
				if has(list, n) {
					t.Errorf("%s: %s counts %q: %q", c.sql, op, n, list)
				}
			}
		}
	}
}
