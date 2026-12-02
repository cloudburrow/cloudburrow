package spannerfront

import (
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestPlanSeekCountAsSpannerHasIt (#2029): a Scan with a Seek Condition
// carries "Seek Count" {total: its executions, unit: times}; a full scan
// and a scan on the map side of a Distributed Cross Apply carry none, as
// in Spanner's PROFILE captures (planstats.go).
func TestPlanSeekCountAsSpannerHasIt(t *testing.T) {
	sc := docsSchema(false)
	for _, c := range []struct {
		sql string
		// each Table or Index Scan's Seek Count, by scan_target, "" for none
		want map[string]string
	}{
		{"SELECT SingerId FROM Singers", map[string]string{"Singers": ""}},
		{"SELECT LastName FROM Singers WHERE SingerId = 1", map[string]string{"Singers": "2"}},
		// the index seeks; the back join's base table, on the Distributed
		// Cross Apply's map side, has no Seek Count
		{"SELECT s.SongName, s.Duration FROM Songs@{FORCE_INDEX=SongsBySongName} AS s WHERE STARTS_WITH(s.SongName, 'B')",
			map[string]string{"SongsBySongName": "2", "Songs": ""}},
	} {
		root := planRoot(t, sc, c.sql)
		nodes, byOp := planNodes(root)
		p := &builtPlan{root: root, nodes: nodes, byOp: byOp}
		st := &planStats{rows: map[*planOp]int64{}, execs: map[*planOp]int64{}, scanned: map[*planOp]int64{}, cum: map[*planOp]time.Duration{}}
		for o := range byOp {
			st.rows[o], st.execs[o], st.cum[o] = 1, 2, time.Millisecond
		}
		applyExecutionStats(p, st, time.Now(), time.Now())
		got := map[string]string{}
		for o, n := range byOp {
			es := n.GetExecutionStats().AsMap()
			sc, has := es["Seek Count"].(map[string]any)
			if !isTableOrIndexScan(o) {
				if has {
					t.Errorf("%s: %s has a Seek Count; only a Scan does", c.sql, o.name)
				}
				continue
			}
			if has {
				if sc["unit"] != "times" {
					t.Errorf("%s: Seek Count unit %v, want times", c.sql, sc["unit"])
				}
				got[o.meta["scan_target"]] = sc["total"].(string)
			} else {
				got[o.meta["scan_target"]] = ""
			}
		}
		for k, v := range c.want {
			if g, ok := got[k]; !ok || g != v {
				t.Errorf("%s: %s's Seek Count %q (present %v), want %q", c.sql, k, g, ok, v)
			}
		}
	}
}

// TestOptimizerVersion (#2029): the query option's version, latest and
// default as Google names them, the default 8, and INVALID_ARGUMENT for
// a version out of range, as Manage the query optimizer documents.
func TestOptimizerVersion(t *testing.T) {
	for in, want := range map[string]string{
		"": "8", "latest": "9", "LATEST_VERSION": "9", "default_version": "8", "1": "1", "7": "7", "9": "9", " 6 ": "6",
	} {
		got, err := optimizerVersion(&spannerpb.ExecuteSqlRequest{QueryOptions: &spannerpb.ExecuteSqlRequest_QueryOptions{OptimizerVersion: in}})
		if err != nil || got != want {
			t.Errorf("optimizerVersion(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{"10", "0", "-1", "abc", "8.0"} {
		_, err := optimizerVersion(&spannerpb.ExecuteSqlRequest{QueryOptions: &spannerpb.ExecuteSqlRequest_QueryOptions{OptimizerVersion: in}})
		if status.Code(err) != codes.InvalidArgument || !strings.Contains(err.Error(), "Query optimizer version: "+in+" is not supported") {
			t.Errorf("optimizerVersion(%q) = %v; want INVALID_ARGUMENT, Query optimizer version: %s is not supported", in, err, in)
		}
	}
	root := planRoot(t, docsSchema(false), "SELECT SingerId FROM Singers")
	nodes, byOp := planNodes(root)
	p := &builtPlan{root: root, nodes: nodes, byOp: byOp}
	for opt, want := range map[string]string{"": "8", "latest": "9", "7": "7"} {
		req := &spannerpb.ExecuteSqlRequest{Sql: "SELECT 1", QueryOptions: &spannerpb.ExecuteSqlRequest_QueryOptions{OptimizerVersion: opt}}
		if got := queryStats(req, optimizerInEffect{}, p, time.Millisecond, time.Millisecond, 1, 1, true).AsMap()["optimizer_version"]; got != want {
			t.Errorf("query stats optimizer_version for %q = %v, want %s", opt, got, want)
		}
	}
}
