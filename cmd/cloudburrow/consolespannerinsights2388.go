package main

// Spanner's Query insights (#2388), as Google's console has them
// (docs.cloud.google.com/spanner/docs/using-query-insights, re-read
// 2026-12-02): a database's dashboard, with the Total CPU Utilization (All
// queries) and (per Query or Request tag) graphs and the TopN queries and
// tags table; a query's Query Details page, with its averages, the Query
// plan samples and the Query latency, CPU Utilization, Execution
// count/failed, Rows scanned and Rows returned graphs; and a sampled plan,
// drawn by the query plan visualizer Spanner Studio's Explanation tab uses.
//
// The figures are the statistics tables' (SPANNER_SYS.QUERY_STATS_TOP_*,
// internal/spannerfront/sysstats2388.go), which the console reads from
// the Spanner front's own path so that reading them is not itself a query
// they count. The window is the last hour, a point a minute, as Google's
// default time range and its graphs' one-minute data points.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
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

// spannerInsightsWindow is the dashboard's time range.
const spannerInsightsWindow = time.Hour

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

// spannerMinutes are the window's minute ends, oldest first.
func spannerMinutes(now time.Time) []time.Time {
	end := now.UTC().Truncate(time.Minute)
	n := int(spannerInsightsWindow / time.Minute)
	out := make([]time.Time, n)
	for i := range out {
		out[i] = end.Add(time.Duration(i-n+1) * time.Minute)
	}
	return out
}

// spannerSeries is a chart of v over the window's minutes, a gap where a
// minute has no row.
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

// spannerQueryAgg is a fingerprint's rows over the window.
type spannerQueryAgg struct {
	fp, text, tag, typ                 string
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

// spannerTopN is the window's TopN queries and tags, by CPU, at most 100.
func spannerTopN(r spannerfront.SysStatsReport, since time.Time) ([]*spannerQueryAgg, float64) {
	by := map[string]*spannerQueryAgg{}
	var total float64
	for _, row := range r.Top["MINUTE"] {
		if !row.IntervalEnd.After(since) {
			continue
		}
		key := row.QueryType + "/" + row.Fingerprint
		a := by[key]
		if a == nil {
			a = &spannerQueryAgg{fp: row.Fingerprint, text: row.Text, tag: row.RequestTag, typ: row.QueryType, byMinute: map[time.Time]spannerfront.SysStatsRow{}}
			by[key] = a
		}
		a.add(row)
	}
	for _, row := range r.Total["MINUTE"] {
		if row.IntervalEnd.After(since) {
			total += row.TotalCPU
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

// spannerQueryInsights is a database's Query insights section.
func (p spannerProvider) spannerQueryInsights(ctx context.Context, instanceID, dbID, dbName string) console.Section {
	sec := console.Section{ID: "query-insights", Label: "Query insights", SeriesTitle: "Total CPU Utilization (All queries)",
		Note: "The last hour of SPANNER_SYS.QUERY_STATS_TOP_MINUTE and QUERY_STATS_TOTAL_MINUTE, which this database's queries fill as they run: " +
			"CPU is the engine's own time on each query, and a minute's figures appear once the minute has ended."}
	r, err := p.spannerReport(ctx, dbName)
	if err != nil {
		sec.Unavailable = "cannot read the query statistics: " + err.Error()
		return sec
	}
	now := time.Now().UTC()
	minutes := spannerMinutes(now)
	since := now.Add(-spannerInsightsWindow)
	top, total := spannerTopN(r, since)
	all := map[time.Time]float64{}
	for _, row := range r.Total["MINUTE"] {
		all[row.IntervalEnd.UTC()] = row.TotalCPU
	}
	sec.Series = []console.ChartSeries{spannerSeries("Total CPU Utilization (All queries)", "CPU seconds per minute", minutes, all)}
	// Total CPU Utilization (per Query or Request tag): the top five
	for i, a := range top {
		if i == 5 {
			break
		}
		v := map[time.Time]float64{}
		for m, row := range a.byMinute {
			v[m] = row.TotalCPU
		}
		sec.Series = append(sec.Series, spannerSeries(truncateQuery(spannerQueryOrTag(a), 60), "CPU seconds per minute", minutes, v))
	}
	l := console.Listing{TableTitle: "TopN queries and tags", NameColumn: "Fingerprint", Noun: "queries", RowsOpenable: true,
		Columns: []string{"Query or Request tag", "Query type", "CPU (%)", "Execution count", "Avg latency (ms)", "Avg rows scanned",
			"Avg rows returned", "Bytes returned"}}
	perMin := spannerInsightsWindow.Minutes()
	for _, a := range top {
		pct := 0.0
		if total > 0 {
			pct = a.cpu / total * 100
		}
		scanned := "-"
		if a.scannedN > 0 {
			scanned = fmt.Sprintf("%.2f", a.scanned/float64(a.scannedN))
		}
		l.Items = append(l.Items, console.Resource{Name: a.fp, Opens: []string{instanceID, dbID, spannerInsightsPath, a.fp},
			Fields: map[string]string{
				"Query or Request tag": truncateQuery(spannerQueryOrTag(a), 200), "Query type": a.typ,
				"CPU (%)":           fmt.Sprintf("%.2f", pct),
				"Execution count":   fmt.Sprintf("%.2f", float64(a.exec)/perMin),
				"Avg latency (ms)":  fmt.Sprintf("%.3f", spannerAvg(a.latency, a.exec)*1000),
				"Avg rows scanned":  scanned,
				"Avg rows returned": fmt.Sprintf("%.2f", spannerAvg(a.rows, a.exec)),
				"Bytes returned":    fmt.Sprintf("%.0f", spannerAvg(a.bytes, a.exec)),
			}})
	}
	l.Total = len(l.Items)
	if len(l.Items) == 0 {
		l.Prompt = "No queries in the last hour yet: run one (Spanner Studio, a client library or gcloud), and its statistics appear once its minute has ended."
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
	since := now.Add(-spannerInsightsWindow)
	top, total := spannerTopN(r, since)
	var a *spannerQueryAgg
	for _, x := range top {
		if x.fp == fp {
			a = x
		}
	}
	if a == nil {
		return console.Detail{Unavailable: "no statistics of query " + fp + " in the last hour: its rows are kept 6 hours a minute at a time, and only the 100 queries with the most CPU in a minute are kept."}, nil
	}
	_ = total
	scanned := "-"
	if a.scannedN > 0 {
		scanned = fmt.Sprintf("%.2f", a.scanned/float64(a.scannedN))
	}
	perMin := spannerInsightsWindow.Minutes()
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
		if s.Fingerprint != fp || !s.At.After(since) {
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
	minutes := spannerMinutes(now)
	totals := map[time.Time]float64{}
	for _, row := range r.Total["MINUTE"] {
		totals[row.IntervalEnd.UTC()] = row.TotalCPU
	}
	lat, cpu, exec, failed, sc, ret := map[time.Time]float64{}, map[time.Time]float64{}, map[time.Time]float64{}, map[time.Time]float64{},
		map[time.Time]float64{}, map[time.Time]float64{}
	for m, row := range a.byMinute {
		lat[m] = row.AvgLatency * 1000
		if t := totals[m]; t > 0 {
			cpu[m] = row.TotalCPU / t * 100
		}
		exec[m], failed[m], ret[m] = float64(row.Executions), float64(row.Failed), row.AvgRows
		if row.AvgScanned != nil {
			sc[m] = *row.AvgScanned
		}
	}
	plans := console.Section{ID: "query-plans", Label: "Query plan samples", Listing: samples, SeriesTitle: "Query plan samples",
		Series: []console.ChartSeries{dots},
		Note:   "Each sample is a plan the query ran with, profiled as Spanner Studio's Explanation is; open one to draw it in the query plan visualizer."}
	charts := console.Section{ID: "query-graphs", Label: "Graphs", Kind: console.KindChart, Series: []console.ChartSeries{
		spannerSeries("Query latency", "ms", minutes, lat),
		spannerSeries("CPU Utilization", "%", minutes, cpu),
		spannerSeries("Execution count", "executions per minute", minutes, exec),
		spannerSeries("Failed executions", "executions per minute", minutes, failed),
		spannerSeries("Rows scanned", "rows", minutes, sc),
		spannerSeries("Rows returned", "rows", minutes, ret),
	}}
	return console.Detail{Summary: summary, Sections: []console.Section{plans, charts}}, nil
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

// spannerLockInsights is the Lock insights section: still not local.
func spannerLockInsights() console.Section {
	return spannerNotLocal("lock-insights", "Lock insights", "lock insights chart the time transactions waited on locks "+
		"(SPANNER_SYS.LOCK_STATS_*), and the Spanner emulator never makes a transaction wait: it runs one read-write transaction "+
		"at a time and aborts the others, so the lock statistics tables answer with their columns and no rows.")
}
