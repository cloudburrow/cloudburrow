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
		ps[1].Label != "Time range" || ps[1].Selected != "1h" || len(ps[1].Options) != 6 {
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
	top, _ := spannerTopN([]spannerDBReport{{"a", rep("1", 1)}, {"b", rep("2", 2)}}, spannerRangeAt(context.Background(), now))
	if len(top) != 2 || top[0].db != "b" || len(top[0].ddl) != 1 || top[1].db != "a" || len(top[1].ddl) != 0 {
		t.Errorf("top %+v %+v", top[0], top[1])
	}
}

// TestSpannerInsightsCustomRange (#2388 round 3): a custom time range's
// From and To boxes, its bounds, and the table its age picks.
func TestSpannerInsightsCustomRange(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	ctx := console.WithSectionPick(context.Background(), "range", spannerCustomRange)
	// no bounds yet: the last hour
	r := spannerRangeAt(ctx, now)
	if r.ID != spannerCustomRange || !r.End.Equal(now) || !r.Start.Equal(now.Add(-time.Hour)) || r.Grain != "MINUTE" {
		t.Fatalf("custom with no bounds = %+v", r)
	}
	ps := spannerInsightsPickers(ctx, nil, false)
	if len(ps) != 3 || ps[1].Key != "from" || ps[1].Input != "datetime-local" || ps[2].Key != "to" {
		t.Fatalf("custom pickers %+v", ps)
	}
	at := func(from, to string) spannerRange {
		c := console.WithSectionPick(console.WithSectionPick(ctx, "from", from), "to", to)
		return spannerRangeAt(c, now)
	}
	r = at("2026-12-02T09:30", "2026-12-02T10:00")
	if !r.Start.Equal(time.Date(2026, 12, 2, 9, 30, 0, 0, time.UTC)) || !r.End.Equal(time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)) ||
		r.Grain != "MINUTE" || len(spannerPoints(r, now)) != 30 {
		t.Errorf("3 hours ago = %+v (%d points)", r, len(spannerPoints(r, now)))
	}
	if !r.in(time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)) || r.in(time.Date(2026, 12, 2, 9, 30, 0, 0, time.UTC)) {
		t.Error("an interval ending at To is in, one ending at From is not")
	}
	if r := at("2026-11-30T00:00", "2026-11-30T12:00"); r.Grain != "10MINUTE" {
		t.Errorf("2 days ago = %+v", r)
	}
	if r := at("2026-11-10T00:00", "2026-11-12T00:00"); r.Grain != "HOUR" {
		t.Errorf("3 weeks ago = %+v", r)
	}
	// From before the hourly tables' 30 days, To in the future, From after To
	if r := at("2026-01-01T00:00", "2027-01-01T00:00"); !r.Start.Equal(now.Add(-30*24*time.Hour)) || !r.End.Equal(now) {
		t.Errorf("clamped = %+v", r)
	}
	if r := at("2026-12-02T11:00", "2026-12-02T10:00"); !r.Start.Equal(r.End.Add(-time.Hour)) {
		t.Errorf("From after To = %+v", r)
	}
}

// TestSpannerTransactionInsightsFilter (#2388 round 3): the Filter's
// properties and Lock insights' View transactions value.
func TestSpannerTransactionInsightsFilter(t *testing.T) {
	a := &spannerTxnAgg{fp: "42", tag: "app=checkout", read: []string{"Singers.FirstName"}, written: []string{"Albums.Title"}, deleted: []string{"Songs"}}
	if got := a.tables(); len(got) != 3 || got[0] != "Albums" || got[1] != "Singers" || got[2] != "Songs" {
		t.Errorf("tables affected = %v", got)
	}
	for _, tc := range []struct {
		f    string
		want bool
	}{
		{"", true},
		{"Table.column = Singers.FirstName", true},
		{"table.column = albums.title", true},
		{"Table.column Read = Albums.Title", false},
		{"Table.column Written: Title", true},
		{"Tables affected = Songs", true},
		{"Transaction tag: checkout AND Fingerprint = 42", true},
		{"Transaction tag: checkout and Fingerprint = 43", false},
		{"FirstName", true},
		{"nothing", false},
	} {
		f, want := tc.f, tc.want
		conds, err := spannerTxnFilter(f)
		if err != nil {
			t.Fatalf("%q: %v", f, err)
		}
		got := true
		for _, c := range conds {
			got = got && c.match(a)
		}
		if got != want {
			t.Errorf("%q matched %v, want %v", f, got, want)
		}
	}
	if _, err := spannerTxnFilter("Colour: red"); err == nil {
		t.Error("an unknown property is refused")
	}
	if got := spannerTxnFilterValue("Singers.SingerInfo"); got != "Table.column = Singers.SingerInfo" {
		t.Errorf("column filter = %q", got)
	}
	if got := spannerTxnFilterValue("Singers._exists"); got != "Tables affected = Singers" {
		t.Errorf("row filter = %q", got)
	}
	// the slowest first, over the range
	now := time.Now().UTC().Truncate(time.Minute)
	rep := spannerfront.SysStatsReport{TxnTop: map[string][]spannerfront.SysStatsTxnRow{"MINUTE": {
		{IntervalEnd: now, Fingerprint: "1", Commits: 2, TotalLatency: 0.2},
		{IntervalEnd: now, Fingerprint: "2", Commits: 1, TotalLatency: 0.5},
		{IntervalEnd: now.Add(-2 * time.Hour), Fingerprint: "3", Commits: 1, TotalLatency: 9},
	}}}
	aggs := spannerTxnAggs([]spannerDBReport{{"db", rep}}, spannerRangeAt(context.Background(), now))
	if len(aggs) != 2 || aggs[0].fp != "2" || aggs[1].fp != "1" || aggs[1].avgLatency() != 0.1 {
		t.Errorf("aggs %+v %+v", aggs[0], aggs[1])
	}
}
