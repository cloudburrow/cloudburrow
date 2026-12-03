package main

import (
	"context"
	"testing"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/spannerfront"
)

// TestSpannerInsightsPickers (#2388 round 2): the dashboards' Databases
// list and Time range, and the table and points each range reads.
func TestSpannerInsightsPickers(t *testing.T) {
	ctx := context.Background()
	ps := spannerInsightsPickers(ctx, []string{"a", "b"}, true)
	if len(ps) != 2 || ps[0].Label != "Databases" || ps[0].Selected != spannerAllDatabases || len(ps[0].Options) != 3 ||
		ps[1].Label != "Time range" || ps[1].Selected != "1h" || len(ps[1].Options) != 5 {
		t.Fatalf("pickers %+v %+v", ps[0], ps[1])
	}
	if got := spannerChosenDatabases(ctx, []string{"a", "b"}); len(got) != 2 {
		t.Errorf("all databases = %v", got)
	}
	ctx = console.WithSectionPick(console.WithSectionPick(ctx, "database", "b"), "range", "7d")
	if got := spannerChosenDatabases(ctx, []string{"a", "b"}); len(got) != 1 || got[0] != "b" {
		t.Errorf("chosen = %v", got)
	}
	if got := spannerChosenDatabases(console.WithSectionPick(context.Background(), "database", "gone"), []string{"a"}); len(got) != 1 || got[0] != "a" {
		t.Errorf("a database that is gone = %v", got)
	}
	r := spannerRangeOf(ctx)
	if r.Grain != "HOUR" || len(spannerPoints(r, time.Now())) != 7*24 {
		t.Errorf("7 days = %+v", r)
	}
	if ps := spannerInsightsPickers(ctx, nil, false); len(ps) != 1 || ps[0].Selected != "7d" {
		t.Errorf("a database's pickers %+v", ps)
	}
	// TopN over two databases' reports, by CPU
	now := time.Now().UTC().Truncate(time.Minute)
	rep := func(fp string, cpu float64) spannerfront.SysStatsReport {
		return spannerfront.SysStatsReport{Top: map[string][]spannerfront.SysStatsRow{"MINUTE": {{IntervalEnd: now, Fingerprint: fp, Text: "q" + fp,
			QueryType: "QUERY", Executions: 1, TotalCPU: cpu}}},
			Recommendations: map[string][]string{"2": {"CREATE INDEX x ON T(c)"}}}
	}
	top, _ := spannerTopN([]spannerDBReport{{"a", rep("1", 1)}, {"b", rep("2", 2)}}, spannerRanges[0], now.Add(-time.Hour))
	if len(top) != 2 || top[0].db != "b" || len(top[0].ddl) != 1 || top[1].db != "a" || len(top[1].ddl) != 0 {
		t.Errorf("top %+v %+v", top[0], top[1])
	}
}
