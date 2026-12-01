//go:build compat

package compat

import (
	"context"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	databasepb "cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"

	"github.com/cloudburrow/cloudburrow/internal/localclient"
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

// usingNullsDB creates a database whose USING column K is NULL in some rows
// of JL and JR, and JC's key: JL (Id, K) has K 1, 2, NULL; JR has K 2, 3,
// NULL; JC has K 1, 2, 3.
func usingNullsDB(t *testing.T, ctx context.Context, addr, project, dbID string, pg bool) *spanner.Client {
	t.Helper()
	parent := spannerDatabase(t, ctx, addr, project, "cb-plans", dbID+"seed",
		`CREATE TABLE Seed (Id INT64 NOT NULL) PRIMARY KEY (Id)`)
	parent = parent[:strings.LastIndex(parent, "/databases/")]
	dbAdmin, err := database.NewDatabaseAdminClient(ctx, spannerOpts(addr)...)
	if err != nil {
		t.Fatalf("NewDatabaseAdminClient: %v", err)
	}
	defer dbAdmin.Close()
	ddl := []string{
		`CREATE TABLE JL (Id INT64 NOT NULL, K INT64) PRIMARY KEY (Id)`,
		`CREATE TABLE JR (Id INT64 NOT NULL, K INT64) PRIMARY KEY (Id)`,
		`CREATE TABLE JC (K INT64 NOT NULL, V STRING(MAX)) PRIMARY KEY (K)`,
	}
	req := &databasepb.CreateDatabaseRequest{Parent: parent, CreateStatement: "CREATE DATABASE " + dbID, ExtraStatements: ddl}
	if pg {
		ddl = []string{
			`CREATE TABLE jl (id bigint NOT NULL, k bigint, PRIMARY KEY (id))`,
			`CREATE TABLE jr (id bigint NOT NULL, k bigint, PRIMARY KEY (id))`,
			`CREATE TABLE jc (k bigint NOT NULL, v varchar, PRIMARY KEY (k))`,
		}
		req = &databasepb.CreateDatabaseRequest{Parent: parent, CreateStatement: `CREATE DATABASE "` + dbID + `"`,
			DatabaseDialect: databasepb.DatabaseDialect_POSTGRESQL}
	}
	op, err := dbAdmin.CreateDatabase(ctx, req)
	if err != nil {
		t.Fatalf("CreateDatabase %s: %v", dbID, err)
	}
	if _, err := op.Wait(ctx); err != nil {
		t.Fatalf("CreateDatabase %s wait: %v", dbID, err)
	}
	db := parent + "/databases/" + dbID
	t.Cleanup(func() {
		a, err := database.NewDatabaseAdminClient(context.Background(), spannerOpts(addr)...)
		if err == nil {
			_ = a.DropDatabase(context.Background(), &databasepb.DropDatabaseRequest{Database: db})
			a.Close()
		}
	})
	if pg {
		up, err := dbAdmin.UpdateDatabaseDdl(ctx, &databasepb.UpdateDatabaseDdlRequest{Database: db, Statements: ddl})
		if err != nil {
			t.Fatalf("UpdateDatabaseDdl: %v", err)
		}
		if err := up.Wait(ctx); err != nil {
			t.Fatalf("UpdateDatabaseDdl wait: %v", err)
		}
	}
	client, err := localclient.Spanner(ctx, db, spannerOpts(addr)...)
	if err != nil {
		t.Fatalf("spanner.NewClient: %v", err)
	}
	t.Cleanup(client.Close)
	name := func(s string) string {
		if pg {
			return strings.ToLower(s)
		}
		return s
	}
	k := func(v int64, ok bool) spanner.NullInt64 { return spanner.NullInt64{Int64: v, Valid: ok} }
	ms := []*spanner.Mutation{
		spanner.Insert(name("JL"), []string{name("Id"), name("K")}, []any{int64(1), k(1, true)}),
		spanner.Insert(name("JL"), []string{name("Id"), name("K")}, []any{int64(2), k(2, true)}),
		spanner.Insert(name("JL"), []string{name("Id"), name("K")}, []any{int64(3), k(0, false)}),
		spanner.Insert(name("JR"), []string{name("Id"), name("K")}, []any{int64(1), k(2, true)}),
		spanner.Insert(name("JR"), []string{name("Id"), name("K")}, []any{int64(2), k(3, true)}),
		spanner.Insert(name("JR"), []string{name("Id"), name("K")}, []any{int64(3), k(0, false)}),
		spanner.Insert(name("JC"), []string{name("K"), name("V")}, []any{int64(1), "one"}),
		spanner.Insert(name("JC"), []string{name("K"), name("V")}, []any{int64(2), "two"}),
		spanner.Insert(name("JC"), []string{name("K"), name("V")}, []any{int64(3), "three"}),
	}
	if _, err := client.Apply(ctx, ms); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	return client
}

// TestSpannerQueryPlansJoinUsingMergedColumn (#2340): after a RIGHT or FULL
// join, a USING column is the merged one (Google's query syntax page, USING
// clause: the second table's values after a RIGHT OUTER JOIN, the left and
// right values coalesced after a FULL OUTER JOIN; the first table's after
// INNER and LEFT). With NULL keys the forms differ, so PROFILE's row counts
// show which column a later USING join, or an unqualified WHERE, reads:
// each query returns its rows, every operator counts the same rows as the
// query written with ON and the merged column spelled out, and the
// topmost join and the root count the rows the query returns.
//
// covers: google.spanner.v1.Spanner/ExecuteSql, google.spanner.v1.Spanner/ExecuteStreamingSql
func TestSpannerQueryPlansJoinUsingMergedColumn(t *testing.T) {
	h := New(t)
	addr := h.Endpoint(EnvSpanner)
	t.Setenv("SPANNER_EMULATOR_HOST", addr)
	ctx := h.Context()
	for _, pg := range []bool{false, true} {
		dialect, dbID := "GoogleSQL", "usingnullsgsql"
		if pg {
			dialect, dbID = "PostgreSQL", "usingnullspg"
		}
		t.Run(dialect, func(t *testing.T) {
			client := usingNullsDB(t, ctx, addr, h.Project(), dbID, pg)
			sql := func(s string) string {
				if pg {
					return strings.ToLower(s)
				}
				return s
			}
			for _, c := range []struct {
				name, using, on string
				rows            int64
				// pgRefused: the PostgreSQL dialect refuses a reference to a
				// FULL JOIN's merged USING column (measured on the emulator,
				// PLAN and PROFILE alike: "Column reference is unsupported in
				// this context"; even SELECT k FROM jl FULL JOIN jr USING (k))
				pgRefused bool
			}{
				// COALESCE(JL.K, JR.K) is 1, 2, NULL, 3, NULL: JC matches 1, 2, 3
				// (JL.K alone would match 2)
				{"full then inner", "SELECT JC.V FROM JL FULL JOIN JR USING (K) JOIN JC USING (K)",
					"SELECT JC.V FROM JL FULL JOIN JR ON JL.K = JR.K JOIN JC ON COALESCE(JL.K, JR.K) = JC.K", 3, true},
				{"full then left", "SELECT JC.V FROM JL FULL JOIN JR USING (K) LEFT JOIN JC USING (K)",
					"SELECT JC.V FROM JL FULL JOIN JR ON JL.K = JR.K LEFT JOIN JC ON COALESCE(JL.K, JR.K) = JC.K", 5, true},
				// JR.K is 2, 3, NULL: JC matches 2 and 3 (JL.K alone, 2)
				{"right then inner", "SELECT JC.V FROM JL RIGHT JOIN JR USING (K) JOIN JC USING (K)",
					"SELECT JC.V FROM JL RIGHT JOIN JR ON JL.K = JR.K JOIN JC ON JR.K = JC.K", 2, false},
				// JL.K is 1, 2, NULL: JC matches 1 and 2
				{"left then inner", "SELECT JC.V FROM JL LEFT JOIN JR USING (K) JOIN JC USING (K)",
					"SELECT JC.V FROM JL LEFT JOIN JR ON JL.K = JR.K JOIN JC ON JL.K = JC.K", 2, false},
				// an unqualified K after a FULL join is the merged column: 3
				// comes from JR alone
				{"full, where", "SELECT JR.Id FROM JL FULL JOIN JR USING (K) WHERE K = 3",
					"SELECT JR.Id FROM JL FULL JOIN JR ON JL.K = JR.K WHERE COALESCE(JL.K, JR.K) = 3", 1, true},
				// after a RIGHT join, an unqualified K is JR's
				{"right, where", "SELECT JR.Id FROM JL RIGHT JOIN JR USING (K) WHERE K = 3",
					"SELECT JR.Id FROM JL RIGHT JOIN JR ON JL.K = JR.K WHERE JR.K = 3", 1, false},
				// a WHERE on the padded side filters the joined rows: JR's
				// rows that match no JL row (K 3 and NULL)
				{"right, where padded", "SELECT JR.Id FROM JL RIGHT JOIN JR USING (K) WHERE JL.Id IS NULL",
					"SELECT JR.Id FROM JL RIGHT JOIN JR ON JL.K = JR.K WHERE JL.Id IS NULL", 2, false},
				{"full, where padded", "SELECT JR.Id FROM JL FULL JOIN JR USING (K) WHERE JL.Id IS NULL",
					"SELECT JR.Id FROM JL FULL JOIN JR ON JL.K = JR.K WHERE JL.Id IS NULL", 2, false},
			} {
				using, on := sql(c.using), sql(c.on)
				if pg && c.pgRefused {
					const msg = "Column reference is unsupported in this context"
					_, err := client.Single().AnalyzeQuery(ctx, spanner.Statement{SQL: using})
					if spanner.ErrCode(err) != codes.InvalidArgument || !strings.Contains(err.Error(), msg) {
						t.Errorf("%s: PLAN %q: %v, want InvalidArgument %q", c.name, using, err, msg)
					}
					_, err = client.Single().QueryWithStats(ctx, spanner.Statement{SQL: using}).Next()
					if spanner.ErrCode(err) != codes.InvalidArgument || !strings.Contains(err.Error(), msg) {
						t.Errorf("%s: PROFILE %q: %v, want InvalidArgument %q", c.name, using, err, msg)
					}
					continue
				}
				profile := func(q string) planView {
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
					if n != c.rows {
						t.Errorf("%s: %q returned %d rows, want %d", c.name, q, n, c.rows)
					}
					pp := planView{nodes: it.QueryPlan.GetPlanNodes()}
					wellFormed(t, c.name+" (PROFILE)", pp)
					profiledAsSpanner(t, c.name+" (PROFILE)", pp, it.QueryStats)
					if statInt(pp.nodes[0], "rows") != c.rows {
						t.Errorf("%s: %q: the root counts %d rows, want %d:\n%s", c.name, q, statInt(pp.nodes[0], "rows"), c.rows, pp)
					}
					return pp
				}
				pu, po := profile(using), profile(on)
				if joinPlanShape(pu) != joinPlanShape(po) {
					t.Errorf("%s: the USING form plans as\n%s\nthe ON form as\n%s", c.name, joinPlanShape(pu), joinPlanShape(po))
					continue
				}
				top := true
				for i, n := range pu.nodes {
					if n.GetKind() != sppb.PlanNode_RELATIONAL {
						continue
					}
					if statInt(n, "rows") != statInt(po.nodes[i], "rows") {
						t.Errorf("%s: node %d (%s) counts %d rows for USING, %d for ON", c.name, i, n.GetDisplayName(), statInt(n, "rows"), statInt(po.nodes[i], "rows"))
					}
					name := n.GetDisplayName()
					if top && strings.Contains(c.name, "then") && (strings.HasSuffix(name, "Apply") || strings.HasSuffix(name, "Join")) {
						top = false
						if statInt(n, "rows") != c.rows {
							t.Errorf("%s: the topmost join, %s %d, counts %d rows, want %d:\n%s", c.name, name, i, statInt(n, "rows"), c.rows, pu)
						}
					}
				}
			}
		})
	}
}
