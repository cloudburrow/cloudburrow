package spannerfront

import (
	"testing"
	"time"

	"cloud.google.com/go/spanner/apiv1/spannerpb"
)

// TestPlanScansAsSpannerDrawsThem checks the shape of Spanner's captured
// PROFILE plans (planscan.go): a Filter Scan with seekable_key_size over
// every Table and Index Scan, the Seek Condition on the Scan and the
// Residual Condition on the Filter Scan, call_type only on the local
// Distributed Union, and distribution_table only on the global one.
func TestPlanScansAsSpannerDrawsThem(t *testing.T) {
	sc := docsSchema(false)
	for _, c := range []struct {
		sql      string
		seekable []string // each Filter Scan's seekable_key_size, in node order
	}{
		{"SELECT SingerId FROM Singers", []string{"0"}},
		{"SELECT LastName FROM Singers WHERE SingerId = 1", []string{"1"}},
		{"SELECT LastName FROM Singers WHERE FirstName LIKE 'A%'", []string{"0"}},
		// a range on the index's first key column bounds one column
		{"SELECT SingerId, FirstName FROM Singers@{FORCE_INDEX=SingersByFirstLastName} WHERE STARTS_WITH(FirstName, 'A')", []string{"1"}},
		// equalities on two key columns, then a range on the third
		{"SELECT SongName FROM Songs WHERE SingerId = 1 AND AlbumId = 2 AND TrackId > 3", []string{"3"}},
		{"SELECT SongName FROM Songs WHERE SingerId = 1 AND AlbumId > 2", []string{"2"}},
		// a back join: the index's seek, then the base table's by its whole key
		{"SELECT s.SongName, s.Duration FROM Songs@{FORCE_INDEX=SongsBySongName} AS s WHERE STARTS_WITH(s.SongName, 'B')", []string{"1", "3"}},
	} {
		nodes, _ := planFor(t, sc, c.sql)
		var got []string
		for i, n := range nodes {
			md := n.GetMetadata().GetFields()
			switch n.GetDisplayName() {
			case "Filter Scan":
				got = append(got, md["seekable_key_size"].GetStringValue())
				for _, l := range n.GetChildLinks() {
					if l.GetType() == "Seek Condition" {
						t.Errorf("%s: Filter Scan %d has the Seek Condition; Spanner puts it on the Scan", c.sql, i)
					}
				}
			case "Scan":
				st := md["scan_type"].GetStringValue()
				if st != "TableScan" && st != "IndexScan" {
					continue
				}
				if p := parentOf(nodes, int32(i)); p == nil || p.GetDisplayName() != "Filter Scan" {
					t.Errorf("%s: Scan %d is not under a Filter Scan", c.sql, i)
				}
			case "Distributed Union":
				ct, dt := md["call_type"].GetStringValue(), md["distribution_table"].GetStringValue()
				if (ct == "" && dt == "") || (ct != "" && (ct != "Local" || dt != "")) {
					t.Errorf("%s: Distributed Union %d has call_type %q and distribution_table %q", c.sql, i, ct, dt)
				}
			case "Distributed Cross Apply":
				if _, ok := md["distribution_table"]; ok {
					t.Errorf("%s: Distributed Cross Apply has a distribution_table", c.sql)
				}
			}
		}
		if len(got) != len(c.seekable) {
			t.Errorf("%s: seekable_key_size %v, want %v\n%s", c.sql, got, c.seekable, planTree(nodes))
			continue
		}
		for i := range got {
			if got[i] != c.seekable[i] {
				t.Errorf("%s: seekable_key_size %v, want %v\n%s", c.sql, got, c.seekable, planTree(nodes))
				break
			}
		}
		// a second numbering of the same plan changes nothing
		root := planRoot(t, sc, c.sql)
		a, _ := planNodes(root)
		b, _ := planNodes(root)
		if planTree(a) != planTree(b) || len(a) != len(b) {
			t.Errorf("%s: planNodes is not idempotent", c.sql)
		}
	}
	// the Seek Condition is the Scan's, and the Residual Condition the
	// Filter Scan's
	nodes, _ := planFor(t, sc, "SELECT LastName FROM Singers WHERE SingerId = 1 AND LastName = 'X'")
	for _, n := range nodes {
		types := map[string]bool{}
		for _, l := range n.GetChildLinks() {
			types[l.GetType()] = true
		}
		switch n.GetDisplayName() {
		case "Scan":
			if !types["Seek Condition"] || types["Residual Condition"] {
				t.Errorf("Scan's links %v, want the Seek Condition", types)
			}
		case "Filter Scan":
			if !types["Residual Condition"] || types["Seek Condition"] {
				t.Errorf("Filter Scan's links %v, want the Residual Condition", types)
			}
		}
	}
}

// TestPlanExecutionStatsAsSpannerHasThem: cumulative latency and CPU time,
// the coupled scan's rows, scanned_rows and filtered_rows on the Scan, and
// the root's execution timestamps.
func TestPlanExecutionStatsAsSpannerHasThem(t *testing.T) {
	sc := docsSchema(false)
	root := planRoot(t, sc, "SELECT LastName FROM Singers WHERE FirstName LIKE 'A%'")
	nodes, byOp := planNodes(root)
	p := &builtPlan{root: root, nodes: nodes, byOp: byOp}
	var scan, fs *planOp
	for o := range byOp {
		switch o.name {
		case "Scan":
			scan = o
		case "Filter Scan":
			fs = o
		}
	}
	if scan == nil || fs == nil || scan.scanned == "" || scan.rows != fs.rows {
		t.Fatalf("the scan's counts were not coupled: scanned %q rows %q, filter scan rows %q", scan.scanned, scan.rows, fs.rows)
	}
	st := &planStats{rows: map[*planOp]int64{}, execs: map[*planOp]int64{}, scanned: map[*planOp]int64{}, cum: map[*planOp]time.Duration{}}
	for o := range byOp {
		st.rows[o], st.execs[o], st.cum[o] = 1, 1, time.Millisecond
	}
	st.scanned[scan] = 3
	st.cum[scan] = 4 * time.Millisecond
	start := time.Unix(1749891454, 637460000)
	if got := applyExecutionStats(p, st, start, start.Add(5*time.Millisecond)); got != 3 {
		t.Errorf("rows scanned %d, want 3", got)
	}
	es := byOp[scan].GetExecutionStats().AsMap()
	total := func(m map[string]any, k string) string {
		v, _ := m[k].(map[string]any)
		s, _ := v["total"].(string)
		return s
	}
	if total(es, "rows") != "1" || total(es, "scanned_rows") != "3" || total(es, "filtered_rows") != "2" {
		t.Errorf("scan stats %v, want rows 1, scanned_rows 3, filtered_rows 2", es)
	}
	if _, ok := byOp[fs].GetExecutionStats().AsMap()["filtered_rows"]; ok {
		t.Errorf("the Filter Scan has filtered_rows; Spanner puts them on the Scan")
	}
	// every ancestor's latency and CPU time include the scan's
	for o, n := range byOp {
		m := n.GetExecutionStats().AsMap()
		if total(m, "latency") != "4.00" || total(m, "cpu_time") != "4.00" {
			t.Errorf("%s: latency %s, cpu_time %s; want the cumulative 4.00", o.name, total(m, "latency"), total(m, "cpu_time"))
		}
		sum, _ := m["execution_summary"].(map[string]any)
		_, hasStart := sum["execution_start_timestamp"]
		if (o == root) != hasStart {
			t.Errorf("%s: execution_summary %v", o.name, sum)
		}
		if o == root && (sum["execution_start_timestamp"] != "1749891454.637460" || sum["execution_end_timestamp"] != "1749891454.642460") {
			t.Errorf("root execution_summary %v", sum)
		}
		if o.name == "Distributed Union" && total(m, "remote_calls") != "0" {
			t.Errorf("Distributed Union remote_calls %v", m["remote_calls"])
		}
	}
	qs := queryStats(&spannerpb.ExecuteSqlRequest{Sql: "SELECT 1"}, optimizerInEffect{}, p, time.Millisecond, time.Millisecond, 1, 3, true).AsMap()
	if qs["is_graph_query"] != "false" || qs["remote_server_calls"] != "0/0" || qs["rows_scanned"] != "3" {
		t.Errorf("query stats %v", qs)
	}
}

func parentOf(nodes []*spannerpb.PlanNode, i int32) *spannerpb.PlanNode {
	for _, n := range nodes {
		for _, l := range n.GetChildLinks() {
			if l.GetChildIndex() == i {
				return n
			}
		}
	}
	return nil
}

func planRoot(t *testing.T, sc *planSchema, sql string) *planOp {
	t.Helper()
	ps, q, err := parseQuerySQL(sql, sc.pg)
	if err != nil {
		t.Fatal(err)
	}
	b := &planBuilder{ps: ps, schema: sc, ctes: map[string]*sqlCTE{}, cols: map[*sqlExpr]colRef{},
		subPlans: map[*sqlExpr]*planOp{}, orderFor: map[*sqlSelect][]sqlOrder{}}
	root, err := b.buildPlan(q)
	if err != nil {
		t.Fatal(err)
	}
	return root
}
