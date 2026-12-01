//go:build compat

package compat

import (
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/api/iterator"
)

// joinPlanShape is a plan's relational operators with the metadata that says
// how they read (scan target, full scan, seekable key size, join type) and
// their links' types, without the conditions' text.
func joinPlanShape(p planView) string {
	var b strings.Builder
	for _, n := range p.nodes {
		if n.GetKind() != sppb.PlanNode_RELATIONAL {
			continue
		}
		b.WriteString(n.GetDisplayName())
		for _, k := range []string{"scan_type", "scan_target", "Full scan", "seekable_key_size", "join_type", "call_type"} {
			if v := md(n, k); v != "" {
				b.WriteString(" " + k + "=" + strings.ToLower(v))
			}
		}
		for _, l := range n.GetChildLinks() {
			b.WriteString(" [" + l.GetType() + "]")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// TestSpannerQueryPlansJoinUsing (#2340) drives the official Go client's
// AnalyzeQuery (PLAN) and QueryWithStats (PROFILE) over joins written
// USING (col) and the same joins written ON left.col = right.col, INNER,
// LEFT, RIGHT and FULL, in both dialects: Spanner plans both forms the
// same way, so the USING form's inner side seeks on the join keys (a Seek
// Condition, seekable_key_size of the keys) as the ON form's does, a Hash
// Join has the keys as its Condition, and both return the same rows.
//
// covers: google.spanner.v1.Spanner/ExecuteSql, google.spanner.v1.Spanner/ExecuteStreamingSql
func TestSpannerQueryPlansJoinUsing(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvSpanner)
	t.Setenv("SPANNER_EMULATOR_HOST", addr)
	ctx := h.Context()
	for _, pg := range []bool{false, true} {
		dialect, dbID := "GoogleSQL", "plansusinggsql"
		if pg {
			dialect, dbID = "PostgreSQL", "plansusingpg"
		}
		t.Run(dialect, func(t *testing.T) {
			client := plansDB(t, ctx, addr, h.Project(), dbID, pg)
			sql := func(s string) string {
				if pg {
					return strings.ToLower(s)
				}
				return s
			}
			for _, c := range []struct {
				name, using, on string
				rows            int64
				seekKeys        string // the seeking scan's seekable_key_size; "" for a hash join
			}{
				{"inner", "SELECT a.AlbumTitle FROM Singers AS s JOIN Albums AS a USING (SingerId)",
					"SELECT a.AlbumTitle FROM Singers AS s JOIN Albums AS a ON s.SingerId = a.SingerId", 7, "1"},
				{"inner, two keys", "SELECT so.SongName FROM Albums AS a INNER JOIN Songs AS so USING (SingerId, AlbumId)",
					"SELECT so.SongName FROM Albums AS a INNER JOIN Songs AS so ON a.SingerId = so.SingerId AND a.AlbumId = so.AlbumId", 9, "2"},
				{"inner, no aliases", "SELECT AlbumTitle FROM Singers JOIN Albums USING (SingerId)",
					"SELECT AlbumTitle FROM Singers JOIN Albums ON Singers.SingerId = Albums.SingerId", 7, "1"},
				{"left", "SELECT a.AlbumTitle FROM Singers AS s LEFT JOIN Albums AS a USING (SingerId)",
					"SELECT a.AlbumTitle FROM Singers AS s LEFT JOIN Albums AS a ON s.SingerId = a.SingerId", 8, "1"},
				{"right", "SELECT a.AlbumTitle FROM Singers AS s RIGHT JOIN Albums AS a USING (SingerId)",
					"SELECT a.AlbumTitle FROM Singers AS s RIGHT JOIN Albums AS a ON s.SingerId = a.SingerId", 7, ""},
				{"full", "SELECT a.AlbumTitle FROM Singers AS s FULL JOIN Albums AS a USING (SingerId)",
					"SELECT a.AlbumTitle FROM Singers AS s FULL JOIN Albums AS a ON s.SingerId = a.SingerId", 8, ""},
				{"chain", "SELECT so.SongName FROM Singers AS s JOIN Albums AS a USING (SingerId) JOIN Songs AS so USING (SingerId, AlbumId)",
					"SELECT so.SongName FROM Singers AS s JOIN Albums AS a ON s.SingerId = a.SingerId JOIN Songs AS so ON s.SingerId = so.SingerId AND a.AlbumId = so.AlbumId", 9, "2"},
			} {
				using, on := sql(c.using), sql(c.on)
				plan := func(q string) planView {
					p, err := client.Single().AnalyzeQuery(ctx, spanner.Statement{SQL: q})
					if err != nil {
						t.Fatalf("%s: AnalyzeQuery %q: %v", c.name, q, err)
					}
					pv := planView{nodes: p.GetPlanNodes()}
					wellFormed(t, c.name+" (PLAN)", pv)
					return pv
				}
				pu, po := plan(using), plan(on)
				if joinPlanShape(pu) != joinPlanShape(po) {
					t.Errorf("%s: the USING form plans as\n%s\nthe ON form as\n%s", c.name, joinPlanShape(pu), joinPlanShape(po))
				}
				if c.seekKeys != "" {
					sk := pu.seeking()
					if len(sk) == 0 || md(pu.parent(sk[len(sk)-1].GetIndex()), "seekable_key_size") != c.seekKeys {
						t.Errorf("%s: want the inner side's Scan to seek %s key column(s):\n%s", c.name, c.seekKeys, pu)
					}
				} else {
					hj := pu.named("Hash Join")
					if len(hj) != 1 || !pu.linkTypes(hj[0])["Condition"] {
						t.Errorf("%s: want a Hash Join with the keys as its Condition:\n%s", c.name, pu)
					}
				}
				profile := func(q string) (int64, planView) {
					it := client.Single().QueryWithStats(ctx, spanner.Statement{SQL: q})
					var n int64
					for {
						_, err := it.Next()
						if err == iterator.Done {
							break
						}
						if err != nil {
							t.Fatalf("%s: QueryWithStats %q: %v", c.name, q, err)
						}
						n++
					}
					pp := planView{nodes: it.QueryPlan.GetPlanNodes()}
					wellFormed(t, c.name+" (PROFILE)", pp)
					profiledAsSpanner(t, c.name+" (PROFILE)", pp, it.QueryStats)
					return n, pp
				}
				nu, ppu := profile(using)
				no, ppo := profile(on)
				if nu != c.rows || no != c.rows {
					t.Errorf("%s: PROFILE returned %d rows (USING) and %d (ON), want %d", c.name, nu, no, c.rows)
				}
				if joinPlanShape(ppu) != joinPlanShape(ppo) {
					t.Errorf("%s: PROFILE: the USING form plans as\n%s\nthe ON form as\n%s", c.name, joinPlanShape(ppu), joinPlanShape(ppo))
				}
				for i := range ppu.nodes {
					if i < len(ppo.nodes) && ppu.nodes[i].GetKind() == sppb.PlanNode_RELATIONAL && statInt(ppu.nodes[i], "rows") != statInt(ppo.nodes[i], "rows") {
						t.Errorf("%s: PROFILE node %d (%s) returns %d rows for USING, %d for ON", c.name, i, ppu.nodes[i].GetDisplayName(),
							statInt(ppu.nodes[i], "rows"), statInt(ppo.nodes[i], "rows"))
					}
				}
			}
		})
	}
}
