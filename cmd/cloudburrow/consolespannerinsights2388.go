package main

// Spanner's Query insights and Lock insights (#2388), as Google's console
// has them (docs.cloud.google.com/spanner/docs/using-query-insights and
// use-lock-and-transaction-insights, re-read 2026-12-02).
//
// Query insights: an instance's dashboard, with its Databases list and
// time range (round 2), the Total CPU Utilization (All queries) and (per
// Query or Request tag) graphs and the TopN queries and tags table, with
// the index advisor's Recommendation; a query's Query Details page, with
// its averages, its index recommendation, the Query plan samples and the
// Query latency, CPU Utilization, Execution count/failed, Rows scanned and
// Rows returned graphs; and a sampled plan, drawn by the query plan
// visualizer Spanner Studio's Explanation tab uses. A database's page has
// the same dashboard for itself.
//
// Lock insights (round 2): the Total lock wait graph (a line a database),
// the Lock wait per row range graph and the Lock Insights table (Row range
// start key, Lock wait (seconds), Lock wait (%)), each row opening its
// Sample lock requests (Sample column name, Lock mode).
//
// The figures are the statistics tables' (SPANNER_SYS.QUERY_STATS_TOP_*,
// LOCK_STATS_*, internal/spannerfront), which the console reads from the
// Spanner front's own path so that reading them is not itself a query they
// count. The time range picks the table: the 1-minute tables up to 6
// hours (their retention), the 10-minute ones up to 4 days, the hourly
// ones past that; a graph has a point an interval.

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	sppb "cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/spannerfront"
)

// spannerInsightsPath is the path segment of a query's Query Details page
// under its database: [instance, database, "queries", fingerprint] and,
// for a sampled plan, [..., sample].
const spannerInsightsPath = "queries"

// spannerInsightsLocks is the path segment of a row range's Sample lock
// requests under its database: [instance, database, "locks", hex key].
const spannerInsightsLocks = "locks"

// spannerRange is one of the time ranges the dashboards offer: the
// statistics table it reads (its grain), its points' spacing, and the
// interval ends it covers, (Start, End].
type spannerRange struct {
	ID, Label  string
	Span       time.Duration
	Grain      string
	Step       time.Duration
	Start, End time.Time
}

// spannerRanges are the preset time ranges; 1 hour is the default ("The
// default is 1 hour"). Google lists no presets ("hours, days, or a custom
// range"), and keeps 30 days: UNVERIFIED (docs re-read 2026-12-02) the
// list. A custom range (round 3) is spannerCustomRange.
var spannerRanges = []spannerRange{
	{ID: "1h", Label: "1 hour", Span: time.Hour, Grain: "MINUTE", Step: time.Minute},
	{ID: "6h", Label: "6 hours", Span: 6 * time.Hour, Grain: "MINUTE", Step: time.Minute},
	{ID: "1d", Label: "1 day", Span: 24 * time.Hour, Grain: "10MINUTE", Step: 10 * time.Minute},
	{ID: "7d", Label: "7 days", Span: 7 * 24 * time.Hour, Grain: "HOUR", Step: time.Hour},
	{ID: "30d", Label: "30 days", Span: 30 * 24 * time.Hour, Grain: "HOUR", Step: time.Hour},
}

// spannerCustomRange is the Time range list's custom choice (round 3), its
// From and To in spick.from and spick.to.
const spannerCustomRange = "custom"

// spannerCustomLayout is a custom range's From and To, in UTC, as a
// datetime-local box writes them.
const spannerCustomLayout = "2006-01-02T15:04"

// spannerRangeOf is the time range the page chose, over the interval ends
// it covers at now.
func spannerRangeOf(ctx context.Context) spannerRange {
	return spannerRangeAt(ctx, time.Now().UTC())
}

func spannerRangeAt(ctx context.Context, now time.Time) spannerRange {
	id := console.SectionPick(ctx, "range")
	if id == spannerCustomRange {
		return spannerCustom(ctx, now)
	}
	r := spannerRanges[0]
	for _, x := range spannerRanges {
		if x.ID == id {
			r = x
		}
	}
	r.End = now
	r.Start = now.Add(-r.Span)
	return r
}

// spannerCustom is the custom range the From and To boxes chose: the last
// hour until both are given; To no later than now, From no earlier than 30
// days ago (the hourly tables' retention) and before To. Its grain is the
// finest whose retention reaches From: the 1-minute tables for 6 hours,
// the 10-minute ones for 4 days, the hourly ones for 30.
func spannerCustom(ctx context.Context, now time.Time) spannerRange {
	end := now
	start := now.Add(-time.Hour)
	if t, err := time.Parse(spannerCustomLayout, console.SectionPick(ctx, "to")); err == nil && t.Before(now) {
		end = t.UTC()
	}
	if t, err := time.Parse(spannerCustomLayout, console.SectionPick(ctx, "from")); err == nil {
		start = t.UTC()
	}
	if oldest := now.Add(-30 * 24 * time.Hour); start.Before(oldest) {
		start = oldest
	}
	if !start.Before(end) {
		start = end.Add(-time.Hour)
	}
	r := spannerRange{ID: spannerCustomRange, Label: "Custom", Span: end.Sub(start), Start: start, End: end}
	switch age := now.Sub(start); {
	case age <= 6*time.Hour:
		r.Grain, r.Step = "MINUTE", time.Minute
	case age <= 4*24*time.Hour:
		r.Grain, r.Step = "10MINUTE", 10*time.Minute
	default:
		r.Grain, r.Step = "HOUR", time.Hour
	}
	return r
}

// in says whether an interval ending at t is in the range.
func (r spannerRange) in(t time.Time) bool { return t.After(r.Start) && !t.After(r.End) }

// minutes is the range's length in minutes.
func (r spannerRange) minutes() float64 { return r.End.Sub(r.Start).Minutes() }

// phrase names the range in a sentence: "the last 1 hour", or a custom
// range's bounds.
func (r spannerRange) phrase() string {
	if r.ID == spannerCustomRange {
		return r.Start.Format("2006-01-02 15:04") + " to " + r.End.Format("2006-01-02 15:04") + " UTC"
	}
	return "the last " + r.Label
}

// spannerAllDatabases is the Databases list's choice of every database.
const spannerAllDatabases = "all"

// spannerInsightsPickers are a dashboard's Databases list (on an
// instance's page) and time range.
func spannerInsightsPickers(ctx context.Context, dbIDs []string, withDatabases bool) []*console.Scope {
	var out []*console.Scope
	if withDatabases {
		db := &console.Scope{Key: "database", Label: "Databases", Selected: spannerAllDatabases, Default: spannerAllDatabases,
			Options: []console.ScopeOption{{ID: spannerAllDatabases, Label: "All databases"}}}
		for _, id := range dbIDs {
			db.Options = append(db.Options, console.ScopeOption{ID: id, Label: id})
			if id == console.SectionPick(ctx, "database") {
				db.Selected = id
			}
		}
		out = append(out, db)
	}
	rng := spannerRangeOf(ctx)
	tr := &console.Scope{Key: "range", Label: "Time range", Selected: rng.ID, Default: spannerRanges[0].ID}
	for _, r := range spannerRanges {
		tr.Options = append(tr.Options, console.ScopeOption{ID: r.ID, Label: r.Label})
	}
	tr.Options = append(tr.Options, console.ScopeOption{ID: spannerCustomRange, Label: "Custom"})
	out = append(out, tr)
	if rng.ID == spannerCustomRange {
		// the custom range's bounds, in UTC
		out = append(out,
			&console.Scope{Key: "from", Label: "From (UTC)", Input: "datetime-local", Selected: rng.Start.Format(spannerCustomLayout)},
			&console.Scope{Key: "to", Label: "To (UTC)", Input: "datetime-local", Selected: rng.End.Format(spannerCustomLayout)})
	}
	return out
}

// spannerChosenDatabases are the databases a dashboard shows: the one the
// Databases list chose, else all of them.
func spannerChosenDatabases(ctx context.Context, dbIDs []string) []string {
	pick := console.SectionPick(ctx, "database")
	for _, id := range dbIDs {
		if id == pick {
			return []string{id}
		}
	}
	return dbIDs
}

// spannerSysStats reads database's statistics from the front.
func (p spannerProvider) spannerSysStats(ctx context.Context, database string, extra url.Values) (*http.Response, error) {
	q := url.Values{"database": {database}}
	for k, v := range extra {
		q[k] = v
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+p.endpoint+spannerfront.SysStatsPath+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("the Spanner front answered %s", resp.Status)
	}
	return resp, nil
}

func (p spannerProvider) spannerReport(ctx context.Context, database string) (spannerfront.SysStatsReport, error) {
	var r spannerfront.SysStatsReport
	resp, err := p.spannerSysStats(ctx, database, nil)
	if err != nil {
		return r, err
	}
	defer resp.Body.Close()
	err = json.NewDecoder(resp.Body).Decode(&r)
	return r, err
}

// spannerPoints are the range's interval ends, oldest first.
func spannerPoints(rng spannerRange, now time.Time) []time.Time {
	if rng.End.IsZero() {
		rng.End = now
	}
	end := rng.End.UTC().Truncate(rng.Step)
	n := max(int(rng.Span/rng.Step), 1)
	out := make([]time.Time, n)
	for i := range out {
		out[i] = end.Add(time.Duration(i-n+1) * rng.Step)
	}
	return out
}

// spannerSeries is a chart of v over the range's points, a gap where an
// interval has no row.
func spannerSeries(label, unit string, minutes []time.Time, v map[time.Time]float64) console.ChartSeries {
	s := console.ChartSeries{Label: label, Unit: unit}
	for _, m := range minutes {
		pt := console.ChartPoint{At: m.Format(time.RFC3339)}
		if x, ok := v[m]; ok {
			x := x
			pt.Value = &x
		}
		s.Points = append(s.Points, pt)
	}
	return s
}

// spannerQueryAgg is a fingerprint's rows over the range.
type spannerQueryAgg struct {
	db, fp, text, tag, typ             string
	ddl                                []string
	exec, failed                       int64
	cpu, latency, rows, bytes, scanned float64
	scannedN                           int64
	byMinute                           map[time.Time]spannerfront.SysStatsRow
}

func (a *spannerQueryAgg) add(r spannerfront.SysStatsRow) {
	n := float64(r.Executions)
	a.exec += r.Executions
	a.failed += r.Failed
	a.cpu += r.TotalCPU
	a.latency += r.TotalLatency
	a.rows += r.AvgRows * n
	a.bytes += r.AvgBytes * n
	if r.AvgScanned != nil {
		a.scanned += *r.AvgScanned * n
		a.scannedN += r.Executions
	}
	a.byMinute[r.IntervalEnd.UTC()] = r
}

// spannerDBReport is one database's report.
type spannerDBReport struct {
	id string
	r  spannerfront.SysStatsReport
}

// spannerTopN is the range's TopN queries and tags over the databases'
// reports, by CPU, at most 100, and their total CPU.
func spannerTopN(reps []spannerDBReport, rng spannerRange) ([]*spannerQueryAgg, float64) {
	by := map[string]*spannerQueryAgg{}
	var total float64
	for _, rep := range reps {
		for _, row := range rep.r.Top[rng.Grain] {
			if !rng.in(row.IntervalEnd) {
				continue
			}
			key := rep.id + "/" + row.QueryType + "/" + row.Fingerprint
			a := by[key]
			if a == nil {
				a = &spannerQueryAgg{db: rep.id, fp: row.Fingerprint, text: row.Text, tag: row.RequestTag, typ: row.QueryType,
					ddl: rep.r.Recommendations[row.Fingerprint], byMinute: map[time.Time]spannerfront.SysStatsRow{}}
				by[key] = a
			}
			a.add(row)
		}
		for _, row := range rep.r.Total[rng.Grain] {
			if rng.in(row.IntervalEnd) {
				total += row.TotalCPU
			}
		}
	}
	out := make([]*spannerQueryAgg, 0, len(by))
	for _, a := range by {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].cpu != out[j].cpu {
			return out[i].cpu > out[j].cpu
		}
		if out[i].db != out[j].db {
			return out[i].db < out[j].db
		}
		return out[i].fp < out[j].fp
	})
	if len(out) > 100 {
		out = out[:100]
	}
	return out, total
}

func spannerAvg(sum float64, n int64) float64 {
	if n == 0 {
		return 0
	}
	return sum / float64(n)
}

// spannerQueryOrTag is the TopN table's Query or Request tag.
func spannerQueryOrTag(a *spannerQueryAgg) string {
	if a.tag != "" {
		return a.tag
	}
	return a.text
}

// spannerReports are the databases' reports; a database whose report
// cannot be read makes the error.
func (p spannerProvider) spannerReports(ctx context.Context, instanceName string, dbIDs []string) ([]spannerDBReport, error) {
	var out []spannerDBReport
	for _, id := range dbIDs {
		r, err := p.spannerReport(ctx, instanceName+"/databases/"+id)
		if err != nil {
			return nil, err
		}
		out = append(out, spannerDBReport{id: id, r: r})
	}
	return out, nil
}

// spannerQueryInsights is an instance's Query insights section (all its
// databases, the Databases list choosing one), or, with fixed set, a
// database's.
func (p spannerProvider) spannerQueryInsights(ctx context.Context, project, instanceID string, dbIDs []string, fixed string) console.Section {
	rng := spannerRangeOf(ctx)
	sec := console.Section{ID: "query-insights", Label: "Query insights", SeriesTitle: "Total CPU Utilization (All queries)",
		Pickers: spannerInsightsPickers(ctx, dbIDs, fixed == ""),
		Note: "SPANNER_SYS.QUERY_STATS_TOP_" + rng.Grain + " and QUERY_STATS_TOTAL_" + rng.Grain + " over " + rng.phrase() +
			", which the databases' queries fill as they run: CPU is the engine's own time on each query, and an interval's figures appear once it has ended. " +
			"A recommendation is the index advisor's, from the query's sampled plans."}
	chosen := spannerChosenDatabases(ctx, dbIDs)
	if fixed != "" {
		chosen = []string{fixed}
	}
	instName := fmt.Sprintf("projects/%s/instances/%s", project, instanceID)
	reps, err := p.spannerReports(ctx, instName, chosen)
	if err != nil {
		sec.Listing = console.Listing{TableTitle: "TopN queries and tags", Unavailable: "cannot read the query statistics: " + err.Error()}
		return sec
	}
	now := time.Now().UTC()
	points := spannerPoints(rng, now)
	top, total := spannerTopN(reps, rng)
	perMin := rng.Step.Minutes()
	all := map[time.Time]float64{}
	for _, rep := range reps {
		for _, row := range rep.r.Total[rng.Grain] {
			// CPU seconds per minute
			all[row.IntervalEnd.UTC()] += row.TotalCPU / perMin
		}
	}
	sec.Series = []console.ChartSeries{spannerSeries("Total CPU Utilization (All queries)", "CPU seconds per minute", points, all)}
	// Total CPU Utilization (per Query or Request tag): the top five
	for i, a := range top {
		if i == 5 {
			break
		}
		v := map[time.Time]float64{}
		for m, row := range a.byMinute {
			v[m] = row.TotalCPU / perMin
		}
		sec.Series = append(sec.Series, spannerSeries(truncateQuery(spannerQueryOrTag(a), 60), "CPU seconds per minute", points, v))
	}
	cols := []string{"Query or Request tag", "Query type", "Recommendation", "CPU (%)", "Execution count", "Avg latency (ms)", "Avg rows scanned",
		"Avg rows returned", "Bytes returned"}
	if len(chosen) > 1 {
		cols = append([]string{"Database"}, cols...)
	}
	l := console.Listing{TableTitle: "TopN queries and tags", NameColumn: "Fingerprint", Noun: "queries", RowsOpenable: true, Columns: cols}
	windowMin := rng.minutes()
	for _, a := range top {
		pct := 0.0
		if total > 0 {
			pct = a.cpu / total * 100
		}
		scanned := "-"
		if a.scannedN > 0 {
			scanned = fmt.Sprintf("%.2f", a.scanned/float64(a.scannedN))
		}
		rec := "-"
		if len(a.ddl) > 0 {
			rec = "Index recommendation"
		}
		l.Items = append(l.Items, console.Resource{Name: a.fp, Opens: []string{instanceID, a.db, spannerInsightsPath, a.fp},
			Fields: map[string]string{
				"Database":             a.db,
				"Query or Request tag": truncateQuery(spannerQueryOrTag(a), 200), "Query type": a.typ,
				"Recommendation":    rec,
				"CPU (%)":           fmt.Sprintf("%.2f", pct),
				"Execution count":   fmt.Sprintf("%.2f", float64(a.exec)/windowMin),
				"Avg latency (ms)":  fmt.Sprintf("%.3f", spannerAvg(a.latency, a.exec)*1000),
				"Avg rows scanned":  scanned,
				"Avg rows returned": fmt.Sprintf("%.2f", spannerAvg(a.rows, a.exec)),
				"Bytes returned":    fmt.Sprintf("%.0f", spannerAvg(a.bytes, a.exec)),
			}})
	}
	l.Total = len(l.Items)
	if len(l.Items) == 0 {
		l.Prompt = "No queries in " + rng.phrase() + " yet: run one (Spanner Studio, a client library or gcloud), and its statistics appear once its interval has ended."
	}
	sec.Listing = l
	return sec
}

// spannerQueryDetails is a query's Query Details page, or one sampled plan.
func (p spannerProvider) spannerQueryDetails(ctx context.Context, project, instanceID, dbID string, path []string) (console.Detail, error) {
	dbName := fmt.Sprintf("projects/%s/instances/%s/databases/%s", project, instanceID, dbID)
	fp := path[3]
	if len(path) == 5 {
		return p.spannerPlanSample(ctx, dbName, fp, path[4])
	}
	r, err := p.spannerReport(ctx, dbName)
	if err != nil {
		return console.Detail{Unavailable: "cannot read the query statistics: " + err.Error()}, nil
	}
	now := time.Now().UTC()
	rng := spannerRangeAt(ctx, now)
	top, _ := spannerTopN([]spannerDBReport{{id: dbID, r: r}}, rng)
	var a *spannerQueryAgg
	for _, x := range top {
		if x.fp == fp {
			a = x
		}
	}
	if a == nil {
		return console.Detail{Unavailable: "no statistics of query " + fp + " in " + rng.phrase() + ": the 1-minute rows are kept 6 hours, the 10-minute ones 4 days and the hourly ones 30 days, and only the 100 queries with the most CPU in an interval are kept."}, nil
	}
	scanned := "-"
	if a.scannedN > 0 {
		scanned = fmt.Sprintf("%.2f", a.scanned/float64(a.scannedN))
	}
	perMin := rng.minutes()
	summary := []console.Property{
		{Label: "Query", Value: a.text},
		{Label: "Fingerprint", Value: a.fp},
		{Label: "Execution count", Value: fmt.Sprintf("%.2f", float64(a.exec)/perMin)},
		{Label: "Avg. CPU (ms)", Value: fmt.Sprintf("%.3f", spannerAvg(a.cpu, a.exec)*1000)},
		{Label: "Avg. Latency (ms)", Value: fmt.Sprintf("%.3f", spannerAvg(a.latency, a.exec)*1000)},
		{Label: "Avg. rows returned", Value: fmt.Sprintf("%.2f", spannerAvg(a.rows, a.exec))},
		{Label: "Avg. rows scanned", Value: scanned},
		{Label: "Avg. bytes", Value: fmt.Sprintf("%.0f", spannerAvg(a.bytes, a.exec))},
	}
	if a.tag != "" {
		summary = append(summary[:1], append([]console.Property{{Label: "Request tag", Value: a.tag}}, summary[1:]...)...)
	}
	// the samples: a dot per sampled plan, at its time and latency
	samples := console.Listing{TableTitle: "Query plan samples", NameColumn: "Sampled at", Noun: "plan samples", RowsOpenable: true,
		Columns: []string{"Latency (ms)", "CPU (ms)", "Rows returned", "Rows scanned"}}
	dots := console.ChartSeries{Label: "Query plan samples", Unit: "ms"}
	for _, s := range r.Samples {
		if s.Fingerprint != fp || !rng.in(s.At) {
			continue
		}
		samples.Items = append(samples.Items, console.Resource{Name: s.At.UTC().Format("2006-01-02 15:04:05.000 UTC"),
			Opens: []string{instanceID, dbID, spannerInsightsPath, fp, s.ID},
			Fields: map[string]string{"Latency (ms)": fmt.Sprintf("%.3f", s.Latency*1000), "CPU (ms)": fmt.Sprintf("%.3f", s.CPU*1000),
				"Rows returned": strconv.FormatInt(s.Rows, 10), "Rows scanned": strconv.FormatInt(s.Scanned, 10)}})
		v := s.Latency * 1000
		dots.Points = append(dots.Points, console.ChartPoint{At: s.At.UTC().Format(time.RFC3339Nano), Value: &v})
	}
	samples.Total = len(samples.Items)
	if samples.Total == 0 {
		samples.Prompt = "No plans sampled: the front samples a query's plan at most once a minute, and not a partitioned query's or a DML statement's."
	}
	minutes := spannerPoints(rng, now)
	totals := map[time.Time]float64{}
	for _, row := range r.Total[rng.Grain] {
		totals[row.IntervalEnd.UTC()] = row.TotalCPU
	}
	lat, cpu, exec, failed, sc, ret := map[time.Time]float64{}, map[time.Time]float64{}, map[time.Time]float64{}, map[time.Time]float64{},
		map[time.Time]float64{}, map[time.Time]float64{}
	for m, row := range a.byMinute {
		lat[m] = row.AvgLatency * 1000
		if t := totals[m]; t > 0 {
			cpu[m] = row.TotalCPU / t * 100
		}
		exec[m], failed[m], ret[m] = float64(row.Executions)/rng.Step.Minutes(), float64(row.Failed)/rng.Step.Minutes(), row.AvgRows
		if row.AvgScanned != nil {
			sc[m] = *row.AvgScanned
		}
	}
	plans := console.Section{ID: "query-plans", Label: "Query plan samples", Listing: samples, SeriesTitle: "Query plan samples",
		Series: []console.ChartSeries{dots},
		Note:   "Each sample is a plan the query ran with, profiled as Spanner Studio's Explanation is; open one to draw it in the query plan visualizer."}
	charts := console.Section{ID: "query-graphs", Label: "Graphs", Kind: console.KindChart, Pickers: spannerInsightsPickers(ctx, nil, false), Series: []console.ChartSeries{
		spannerSeries("Query latency", "ms", minutes, lat),
		spannerSeries("CPU Utilization", "%", minutes, cpu),
		spannerSeries("Execution count", "executions per minute", minutes, exec),
		spannerSeries("Failed executions", "executions per minute", minutes, failed),
		spannerSeries("Rows scanned", "rows", minutes, sc),
		spannerSeries("Rows returned", "rows", minutes, ret),
	}}
	sections := []console.Section{plans, charts}
	if len(a.ddl) > 0 {
		// the index advisor's recommendation (sysstatsadvisor2388.go):
		// "complete CREATE INDEX and ALTER INDEX DDL statements" to copy
		// into Spanner Studio
		sections = append([]console.Section{{ID: "index-recommendation", Label: "Index recommendation", Kind: console.KindText,
			Text: strings.Join(a.ddl, ";\n") + ";", Language: "sql",
			Note: "Spanner's index advisor recommends this index for the query: its sampled plans scan the whole table for rows its WHERE clause compares. Copy the DDL into Spanner Studio to create it."}},
			sections...)
		summary = append(summary, console.Property{Label: "Recommendation", Value: "Index recommendation"})
	}
	return console.Detail{Summary: summary, Sections: sections}, nil
}

// spannerPlanSample is a sampled plan's page, drawn by the visualizer.
func (p spannerProvider) spannerPlanSample(ctx context.Context, dbName, fp, id string) (console.Detail, error) {
	r, err := p.spannerReport(ctx, dbName)
	if err != nil {
		return console.Detail{Unavailable: "cannot read the query statistics: " + err.Error()}, nil
	}
	var sample *spannerfront.SysStatsSample
	for i, s := range r.Samples {
		if s.Fingerprint == fp && s.ID == id {
			sample = &r.Samples[i]
		}
	}
	if sample == nil {
		return console.Detail{Unavailable: "this plan sample is no longer kept: the front keeps a query's most recent samples."}, nil
	}
	resp, err := p.spannerSysStats(ctx, dbName, url.Values{"fingerprint": {fp}, "sample": {id}})
	if err != nil {
		return console.Detail{Unavailable: "cannot read the plan sample: " + err.Error()}, nil
	}
	defer resp.Body.Close()
	var raw json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return console.Detail{Unavailable: "cannot read the plan sample: " + err.Error()}, nil
	}
	plan := &sppb.QueryPlan{}
	if err := protojson.Unmarshal(raw, plan); err != nil {
		return console.Detail{Unavailable: "cannot read the plan sample: " + err.Error()}, nil
	}
	text := ""
	for _, row := range r.Top["MINUTE"] {
		if row.Fingerprint == fp {
			text = row.Text
		}
	}
	ms := func(s float64) string { return fmt.Sprintf("%.2f msecs", s*1000) }
	view := spannerStudioResult{Kind: "query", Plan: spannerPlan(plan), PlanJSON: spannerPlanJSON(plan),
		Stats: &spannerQueryStats{RowsReturned: strconv.FormatInt(sample.Rows, 10), ElapsedTime: ms(sample.Latency), CPUTime: ms(sample.CPU),
			RowsScanned: strconv.FormatInt(sample.Scanned, 10)}}
	b, _ := json.Marshal(view)
	return console.Detail{
		Summary: []console.Property{{Label: "Query", Value: orDash(text)}, {Label: "Fingerprint", Value: fp},
			{Label: "Sampled at", Value: sample.At.UTC().Format("2006-01-02 15:04:05.000 UTC")},
			{Label: "Latency (ms)", Value: fmt.Sprintf("%.3f", sample.Latency*1000)}, {Label: "CPU (ms)", Value: fmt.Sprintf("%.3f", sample.CPU*1000)},
			{Label: "Rows returned", Value: strconv.FormatInt(sample.Rows, 10)}, {Label: "Rows scanned", Value: strconv.FormatInt(sample.Scanned, 10)}},
		Sections: []console.Section{{ID: "plan", Label: "Query plan", Kind: console.KindSpannerPlan, SpannerPlan: b}},
	}, nil
}

// spannerLockInsights is an instance's Lock insights section (all its
// databases, the Databases list choosing one), or, with fixed set, a
// database's.
func (p spannerProvider) spannerLockInsights(ctx context.Context, project, instanceID string, dbIDs []string, fixed string) console.Section {
	rng := spannerRangeOf(ctx)
	sec := console.Section{ID: "lock-insights", Label: "Lock insights", SeriesTitle: "Total lock wait",
		Pickers: spannerInsightsPickers(ctx, dbIDs, fixed == ""),
		Note: "SPANNER_SYS.LOCK_STATS_TOP_" + rng.Grain + " and LOCK_STATS_TOTAL_" + rng.Grain + " over " + rng.phrase() +
			": the time read-write transactions waited for each other's locks, by the row key range where they conflicted."}
	chosen := spannerChosenDatabases(ctx, dbIDs)
	if fixed != "" {
		chosen = []string{fixed}
	}
	instName := fmt.Sprintf("projects/%s/instances/%s", project, instanceID)
	reps, err := p.spannerReports(ctx, instName, chosen)
	if err != nil {
		sec.Listing = console.Listing{TableTitle: "Lock Insights", Unavailable: "cannot read the lock statistics: " + err.Error()}
		return sec
	}
	now := time.Now().UTC()
	points := spannerPoints(rng, now)
	perMin := rng.Step.Minutes()
	// Total lock wait: "lock wait time for each database in the
	// instance", in lock wait seconds per minute
	for _, rep := range reps {
		v := map[time.Time]float64{}
		for _, row := range rep.r.LockTotal[rng.Grain] {
			v[row.IntervalEnd.UTC()] = row.WaitSeconds / perMin
		}
		sec.Series = append(sec.Series, spannerSeries(rep.id, "lock wait seconds per minute", points, v))
	}
	type keyAgg struct {
		db, key string
		wait    float64
		by      map[time.Time]float64
	}
	by := map[string]*keyAgg{}
	total := 0.0
	for _, rep := range reps {
		for _, row := range rep.r.LockTop[rng.Grain] {
			if !rng.in(row.IntervalEnd) {
				continue
			}
			k := by[rep.id+"\x00"+row.Key]
			if k == nil {
				k = &keyAgg{db: rep.id, key: row.Key, by: map[time.Time]float64{}}
				by[rep.id+"\x00"+row.Key] = k
			}
			k.wait += row.WaitSeconds
			k.by[row.IntervalEnd.UTC()] += row.WaitSeconds / perMin
		}
		for _, row := range rep.r.LockTotal[rng.Grain] {
			if rng.in(row.IntervalEnd) {
				total += row.WaitSeconds
			}
		}
	}
	keys := make([]*keyAgg, 0, len(by))
	for _, k := range by {
		keys = append(keys, k)
	}
	// "the default sort column, with the highest wait at the top"
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].wait != keys[j].wait {
			return keys[i].wait > keys[j].wait
		}
		return keys[i].db+keys[i].key < keys[j].db+keys[j].key
	})
	if len(keys) > 100 {
		keys = keys[:100]
	}
	// Lock wait per row range, once a database is chosen
	if len(chosen) == 1 {
		for i, k := range keys {
			if i == 5 {
				break
			}
			sec.Series = append(sec.Series, spannerSeries("Lock wait per row range: "+k.key, "lock wait seconds per minute", points, k.by))
		}
	}
	cols := []string{"Lock wait (seconds)", "Lock wait (%)"}
	if len(chosen) > 1 {
		cols = append([]string{"Database"}, cols...)
	}
	l := console.Listing{TableTitle: "Lock Insights", NameColumn: "Row range start key", Noun: "row ranges", RowsOpenable: true, Columns: cols}
	for _, k := range keys {
		pct := 0.0
		if total > 0 {
			pct = k.wait / total * 100
		}
		l.Items = append(l.Items, console.Resource{Name: k.key, Opens: []string{instanceID, k.db, spannerInsightsLocks, hex.EncodeToString([]byte(k.key))},
			Fields: map[string]string{"Database": k.db, "Lock wait (seconds)": fmt.Sprintf("%.3f", k.wait), "Lock wait (%)": fmt.Sprintf("%.2f", pct)}})
	}
	l.Total = len(l.Items)
	if len(l.Items) == 0 {
		l.Prompt = "No lock waits in " + rng.phrase() + ": a read-write transaction that waits for another's lock on the same cells appears here once its interval has ended."
	}
	sec.Listing = l
	return sec
}

// spannerLockDetails is a row range's Sample lock requests.
func (p spannerProvider) spannerLockDetails(ctx context.Context, project, instanceID, dbID, hexKey string) (console.Detail, error) {
	b, err := hex.DecodeString(hexKey)
	if err != nil {
		return console.Detail{Unavailable: "no such row range"}, nil
	}
	key := string(b)
	r, err := p.spannerReport(ctx, fmt.Sprintf("projects/%s/instances/%s/databases/%s", project, instanceID, dbID))
	if err != nil {
		return console.Detail{Unavailable: "cannot read the lock statistics: " + err.Error()}, nil
	}
	rng := spannerRangeOf(ctx)
	samples := console.Listing{TableTitle: "Sample lock requests", NameColumn: "Sample column name", Noun: "lock requests",
		Columns: []string{"Lock mode", "Transaction tag", "View transactions"}}
	// View transactions (round 3): Transaction insights, on the database's
	// page, filtered to the transactions that read or wrote the column
	txnQuery := func(column string) map[string]string {
		q := map[string]string{"tab": spannerTxnSection, "sfilter." + spannerTxnSection: spannerTxnFilterValue(column)}
		for _, k := range []string{"range", "from", "to"} {
			if v := console.SectionPick(ctx, k); v != "" {
				q["spick."+k] = v
			}
		}
		return q
	}
	seen := map[string]bool{}
	wait := 0.0
	for _, row := range r.LockTop[rng.Grain] {
		if row.Key != key || !rng.in(row.IntervalEnd) {
			continue
		}
		wait += row.WaitSeconds
		for _, s := range row.Samples {
			id := s.Column + "\x00" + s.Mode + "\x00" + s.Tag
			if seen[id] {
				continue
			}
			seen[id] = true
			samples.Items = append(samples.Items, console.Resource{Name: s.Column,
				Fields:    map[string]string{"Lock mode": s.Mode, "Transaction tag": orDash(s.Tag), "View transactions": "View transactions"},
				CellLinks: map[string]console.CellLink{"View transactions": {Opens: []string{instanceID, dbID}, Query: txnQuery(s.Column)}}})
		}
	}
	samples.Total = len(samples.Items)
	if samples.Total == 0 {
		samples.Prompt = "No lock requests sampled for this row range in " + rng.phrase() + "."
	}
	return console.Detail{
		Summary: []console.Property{{Label: "Database", Value: dbID}, {Label: "Row range start key", Value: key},
			{Label: "Lock wait (seconds)", Value: fmt.Sprintf("%.3f", wait)}},
		Sections: []console.Section{{ID: "sample-lock-requests", Label: "Sample lock requests", Listing: samples, Pickers: spannerInsightsPickers(ctx, nil, false),
			Note: "Requests sampled from the conflicts on this row range, the waiting transaction's and the holding one's: each column, the lock mode it was requested in, and its transaction's tag. View transactions opens Transaction insights filtered to the transactions that read or wrote the column."}},
	}, nil
}
