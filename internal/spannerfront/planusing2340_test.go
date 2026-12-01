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
