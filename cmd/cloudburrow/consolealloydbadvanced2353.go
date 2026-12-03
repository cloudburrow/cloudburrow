package main

// AlloyDB's advanced query insights in the console (#2353), as Google's
// pages draw them (docs re-read 2026-12-01:
// https://docs.cloud.google.com/alloydb/docs/using-advanced-query-insights,
// https://docs.cloud.google.com/alloydb/docs/monitor-active-queries):
//
//   - Query insights' Edit has "Enable advanced query insights features
//     for AlloyDB" with its settings, in Google's order: Wait event
//     analysis, Active query analysis, Store query comments, Store client
//     IP addresses, Store application tags, Query plan sampling and Query
//     lengths; turning it on asks "Changes require restart" on a
//     PostgreSQL 17 or earlier cluster, ended by Confirm and restart.
//   - With it on, an instance's Query insights tab is Google's dashboard:
//     the Database load chart by Query, Wait event type, Wait event,
//     Database or User (its "Database Load by execution time" choice is
//     the tab chosen), the top ten of each with the rest as Others, over
//     the Top dimensions by database load table's tabs and columns.
//   - With Active query analysis on, its Active queries tab: the summary
//     scorecards (Connections by connection state, by wait event type,
//     and Transaction durations), the Longest running transactions table
//     (top 50, active and idle in transaction, longest first) with
//     Google's columns, Database, User and (a read pool's) Node ID
//     filters, Auto-refresh every 60 seconds, each process's blocked
//     dependencies three levels deep under it, and Terminate connection.

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	alloydbpb "cloud.google.com/go/alloydb/apiv1/alloydbpb"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// alloyDBLoadDimensions are the Database load chart's dimensions, as the
// Top dimensions by database load table's tabs name them.
var alloyDBLoadDimensions = []struct {
	ID, Tab, Chart string
	Waits          bool
}{
	{"queries", "Queries", "Query", false},
	{"wait-event-types", "Wait event types", "Wait event type", true},
	{"wait-events", "Wait events", "Wait event", true},
	{"database", "Database", "Database", false},
	{"user", "User", "User", false},
}

// alloyDBTopLoad is how many of a dimension's values the chart and table
// show: the top ten, or nine and Others.
const alloyDBTopLoad = 10

// alloyDBLoadOf is an instance's load samples, every node's: by minute
// (the last day) and by hour (the last 30 days).
func alloyDBLoadOf(s *alloydb.Server, in *alloydbpb.Instance) (alloydb.Telemetry, []alloydb.LoadSample, []alloydb.LoadSample) {
	t := s.TelemetryOf(in.GetName())
	load := append([]alloydb.LoadSample{}, t.Load...)
	hours := append([]alloydb.LoadSample{}, t.LoadHours...)
	for i := 1; i < len(alloydb.NodeIDs(in)); i++ {
		nt := s.NodeTelemetry(in.GetName(), i)
		load = append(load, nt.Load...)
		hours = append(hours, nt.LoadHours...)
		for id, q := range nt.Queries {
			if _, ok := t.Queries[id]; !ok {
				if t.Queries == nil {
					t.Queries = map[int64]string{}
				}
				t.Queries[id] = q
			}
		}
	}
	return t, load, hours
}

// alloyDBLoadRange is one of the dashboard's time ranges: its span, the
// chart's step, and whether it reads the hourly load (past a day). A
// custom range has its own Start and End; a listed one ends now.
type alloyDBLoadRange struct {
	ID, Label  string
	Span, Step time.Duration
	Hours      bool
	Start, End time.Time
}

// alloyDBLoadRanges are the dashboard's time ranges, 1 hour by default,
// and a custom one: Google's page names "1 or 6 hours, or a custom time"
// (using-advanced-query-insights, re-read 2026-12-02); 1, 7 and 30 days
// are Query insights' longer ranges. UNVERIFIED (re-read 2026-12-02): the
// list's other entries and the chart's steps (1, 5 and 15 minutes, 1 and
// 6 hours).
var alloyDBLoadRanges = []alloyDBLoadRange{
	{ID: "1h", Label: "1 hour", Span: time.Hour, Step: time.Minute},
	{ID: "6h", Label: "6 hours", Span: 6 * time.Hour, Step: 5 * time.Minute},
	{ID: "1d", Label: "1 day", Span: 24 * time.Hour, Step: 15 * time.Minute},
	{ID: "7d", Label: "7 days", Span: 7 * 24 * time.Hour, Step: time.Hour, Hours: true},
	{ID: "30d", Label: "30 days", Span: 30 * 24 * time.Hour, Step: 6 * time.Hour, Hours: true},
}

// alloyDBLoadKept is how far back the load is kept (by hour).
const alloyDBLoadKept = 30 * 24 * time.Hour

// alloyDBRangeOf is the range v chose at now: a listed one's ID, or
// "custom:START/END" (RFC 3339 times) for a custom one, held within the
// 30 days kept and now; 1 hour for none, with an error for one that is
// not a range.
func alloyDBRangeOf(v string, now time.Time) (alloyDBLoadRange, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return alloyDBLoadRanges[0], nil
	}
	for _, r := range alloyDBLoadRanges {
		if r.ID == strings.ToLower(v) {
			return r, nil
		}
	}
	span, ok := strings.CutPrefix(v, "custom:")
	from, to, ok2 := strings.Cut(span, "/")
	if !ok || !ok2 {
		return alloyDBLoadRanges[0], fmt.Errorf("%q is not a time range: 1h, 6h, 1d, 7d, 30d or custom:START/END", v)
	}
	start, err1 := time.Parse(time.RFC3339, from)
	end, err2 := time.Parse(time.RFC3339, to)
	if err1 != nil || err2 != nil || !start.Before(end) {
		return alloyDBLoadRanges[0], fmt.Errorf("a custom range is a start before an end, both RFC 3339 times")
	}
	now = now.UTC()
	if end.After(now) {
		end = now
	}
	if oldest := now.Add(-alloyDBLoadKept); start.Before(oldest) {
		start = oldest
	}
	if !start.Before(end) {
		return alloyDBLoadRanges[0], fmt.Errorf("the custom range is outside the last 30 days")
	}
	r := alloyDBLoadRange{ID: "custom", Label: "Custom range", Start: start.UTC(), End: end.UTC(), Span: end.Sub(start)}
	r.Hours = r.Span > 24*time.Hour || start.Before(now.Add(-24*time.Hour))
	switch {
	case r.Span <= time.Hour:
		r.Step = time.Minute
	case r.Span <= 6*time.Hour:
		r.Step = 5 * time.Minute
	case r.Span <= 24*time.Hour:
		r.Step = 15 * time.Minute
	case r.Span <= 7*24*time.Hour:
		r.Step = time.Hour
	default:
		r.Step = 6 * time.Hour
	}
	if r.Hours && r.Step < time.Hour {
		r.Step = time.Hour
	}
	return r, nil
}

// alloyDBRangePicker is the dashboard's Time range list, on every tab:
// Selected is the address's value, a custom range's included.
func alloyDBRangePicker(key string, r alloyDBLoadRange) *console.Scope {
	sel := r.ID
	if r.ID == "custom" {
		sel = "custom:" + r.Start.Format(time.RFC3339) + "/" + r.End.Format(time.RFC3339)
	}
	sc := &console.Scope{Key: key, Label: "Time range", Selected: sel, Default: alloyDBLoadRanges[0].ID, Custom: true}
	for _, x := range alloyDBLoadRanges {
		sc.Options = append(sc.Options, console.ScopeOption{ID: x.ID, Label: x.Label})
	}
	sc.Options = append(sc.Options, console.ScopeOption{ID: "custom", Label: "Custom range"})
	return sc
}

// window is r's chart at now: its first step's start, its end, and its
// number of steps.
func (r alloyDBLoadRange) window(now time.Time) (time.Time, time.Time, int) {
	if r.ID == "custom" {
		start := r.Start.Truncate(r.Step)
		return start, r.End, int(r.End.Truncate(r.Step).Sub(start)/r.Step) + 1
	}
	n := int(r.Span / r.Step)
	return now.UTC().Truncate(r.Step).Add(-time.Duration(n-1) * r.Step), now.UTC(), n
}

// alloyDBInRange is the samples of load (by minute, or by hour for a
// range past a day) within r at now.
func alloyDBInRange(load, hours []alloydb.LoadSample, r alloyDBLoadRange, now time.Time) []alloydb.LoadSample {
	src := load
	if r.Hours {
		src = hours
	}
	start, end, _ := r.window(now)
	var out []alloydb.LoadSample
	for _, l := range src {
		if !l.Minute.Before(start) && !l.Minute.After(end) {
			out = append(out, l)
		}
	}
	return out
}

// alloyDBLoadValue is a load sample's value in one dimension.
func alloyDBLoadValue(dim string, l alloydb.LoadSample) string {
	switch dim {
	case "queries":
		return strconv.FormatInt(l.QueryID, 10)
	case "wait-event-types":
		return l.WaitEventType
	case "wait-events":
		if l.WaitEvent == "" {
			return ""
		}
		return l.WaitEvent + " (" + l.WaitEventType + ")"
	case "database":
		return l.Database
	}
	return l.User
}

// alloyDBRankLoad ranks a dimension's values by their load, most first.
func alloyDBRankLoad(dim string, load []alloydb.LoadSample) ([]string, map[string]float64, map[string]int64, float64) {
	us, waits := map[string]float64{}, map[string]int64{}
	var total float64
	for _, l := range load {
		v := alloyDBLoadValue(dim, l)
		total += l.Us
		if v == "" || dim == "queries" && l.QueryID == 0 {
			continue
		}
		us[v] += l.Us
		waits[v] += l.Waits
	}
	keys := make([]string, 0, len(us))
	for k := range us {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if us[keys[i]] != us[keys[j]] {
			return us[keys[i]] > us[keys[j]]
		}
		return keys[i] < keys[j]
	})
	return keys, us, waits, total
}

// alloyDBLoadChart is the Database load chart by one dimension over the
// range r, a point a step: each value's average active sessions (its
// seconds of work a second), the top ten, or nine and Others, with the
// machine's CPU capacity.
func alloyDBLoadChart(dim string, load []alloydb.LoadSample, label func(string) string, cores float64, now time.Time, r alloyDBLoadRange) []console.ChartSeries {
	keys, _, _, _ := alloyDBRankLoad(dim, load)
	top := keys
	others := false
	if len(keys) > alloyDBTopLoad {
		top, others = keys[:alloyDBTopLoad-1], true
	}
	shown := map[string]int{}
	for i, k := range top {
		shown[k] = i
	}
	start, end, points := r.window(now)
	n := len(top)
	if others {
		n++
	}
	sums := make([][]float64, n)
	for i := range sums {
		sums[i] = make([]float64, points)
	}
	for _, l := range load {
		i := int(l.Minute.Sub(start) / r.Step)
		if l.Minute.Before(start) || i >= points {
			continue
		}
		v := alloyDBLoadValue(dim, l)
		if v == "" || dim == "queries" && l.QueryID == 0 {
			continue
		}
		j, ok := shown[v]
		if !ok {
			if !others {
				continue
			}
			j = len(top)
		}
		sums[j][i] += l.Us
	}
	span := func(i int) float64 {
		// The last step, to the range's end (now: the step under way).
		at := start.Add(time.Duration(i) * r.Step)
		sec := min(end.Sub(at).Seconds(), r.Step.Seconds())
		return max(sec, 1)
	}
	out := []console.ChartSeries{{Label: "CPU capacity"}}
	for i := 0; i < points; i++ {
		c := cores
		out[0].Points = append(out[0].Points, console.ChartPoint{At: start.Add(time.Duration(i) * r.Step).Format(time.RFC3339), Value: &c})
	}
	for j := 0; j < n; j++ {
		name := "Others"
		if j < len(top) {
			name = label(top[j])
		}
		sv := console.ChartSeries{Label: name}
		for i := 0; i < points; i++ {
			v := sums[j][i] / 1e6 / span(i)
			sv.Points = append(sv.Points, console.ChartPoint{At: start.Add(time.Duration(i) * r.Step).Format(time.RFC3339), Value: &v})
		}
		out = append(out, sv)
	}
	return out
}

// alloyDBLoadShare is a value's share of the load, as a percent.
func alloyDBLoadShare(v, total float64) string {
	if total <= 0 {
		return "0%"
	}
	return fmt.Sprintf("%.1f%%", v*100/total)
}

func alloyDBMs(us float64) string { return fmt.Sprintf("%.3f", us/1000) }

// alloyDBAdvancedTabs are an instance's dashboard tabs with advanced
// query insights on: one a dimension (the wait events' only with Wait
// event analysis on).
func alloyDBAdvancedTabs(ctx context.Context, s *alloydb.Server, c *alloydbpb.Cluster, in *alloydbpb.Instance) []console.Section {
	id := lastSegment(in.GetName())
	t, minutes, hours := alloyDBLoadOf(s, in)
	now := time.Now()
	// The Time range, one for every tab (sfilter.qi-ID-range).
	rangeKey := "qi-" + id + "-range"
	rng, rangeErr := alloyDBRangeOf(console.SectionFilter(ctx, rangeKey), now)
	load := alloyDBInRange(minutes, hours, rng, now)
	stats, statsErr := s.QueryInsights(ctx, in.GetName())
	type agg struct {
		calls, rows int64
		totalMs     float64
	}
	byQuery, byDB, byUser := map[string]*agg{}, map[string]*agg{}, map[string]*agg{}
	texts := map[string]string{}
	add := func(m map[string]*agg, k string, q alloydb.QueryStat) {
		a := m[k]
		if a == nil {
			a = &agg{}
			m[k] = a
		}
		a.calls, a.rows, a.totalMs = a.calls+q.Calls, a.rows+q.Rows, a.totalMs+q.TotalMs
	}
	for _, q := range stats {
		k := strconv.FormatInt(q.QueryID, 10)
		add(byQuery, k, q)
		add(byDB, q.Database, q)
		add(byUser, q.User, q)
		texts[k] = q.Query
	}
	queryText := func(k string) string {
		id, _ := strconv.ParseInt(k, 10, 64)
		q := t.Queries[id]
		if q == "" {
			q = texts[k]
		}
		if q == "" {
			return "Query " + alloydb.QueryHash(id)
		}
		return alloydb.ShownQuery(in, q)
	}
	chartLabel := func(dim string) func(string) string {
		return func(k string) string {
			if dim != "queries" {
				return k
			}
			q := queryText(k)
			if len(q) > 80 {
				q = truncateQuery(q, 77) + "..."
			}
			return q
		}
	}
	trackWaits := in.GetObservabilityConfig().GetTrackWaitEvents()
	cores := float64(in.GetMachineConfig().GetCpuCount())
	var tabs []console.Section
	for _, d := range alloyDBLoadDimensions {
		if d.Waits && !trackWaits {
			continue
		}
		tab := console.Section{ID: "qi-" + id + "-" + d.ID, Label: d.Tab, SeriesTitle: "Database load by " + strings.ToLower(d.Chart)}
		tab.Series = alloyDBLoadChart(d.ID, load, chartLabel(d.ID), cores, now, rng)
		keys, us, waits, total := alloyDBRankLoad(d.ID, load)
		if len(keys) > alloyDBTopLoad {
			keys = keys[:alloyDBTopLoad]
		}
		l := console.Listing{TableTitle: "Top dimensions by database load", Noun: strings.ToLower(d.Tab), SectionPicker: alloyDBRangePicker(rangeKey, rng)}
		if rangeErr != nil {
			l.Note = rangeErr.Error() + "; the last hour is shown."
		}
		switch d.ID {
		case "queries":
			l.NameColumn = "Query"
			l.Columns = []string{"Avg Exec Time (ms)", "Total execution time (ms)", "Rows Returned", "Times Called", "%load by chart dimension"}
			for _, k := range keys {
				a := byQuery[k]
				if a == nil {
					a = &agg{}
				}
				avg := 0.0
				if a.calls > 0 {
					avg = a.totalMs / float64(a.calls)
				}
				qid, _ := strconv.ParseInt(k, 10, 64)
				l.Items = append(l.Items, console.Resource{Name: queryText(k), Opens: []string{c.GetName(), "query", id, alloydb.QueryHash(qid)},
					Fields: map[string]string{"Avg Exec Time (ms)": fmt.Sprintf("%.3f", avg), "Total execution time (ms)": fmt.Sprintf("%.3f", a.totalMs),
						"Rows Returned": strconv.FormatInt(a.rows, 10), "Times Called": strconv.FormatInt(a.calls, 10),
						"%load by chart dimension": alloyDBLoadShare(us[k], total)}})
			}
			if statsErr != nil {
				l.Note = "cannot read the server's pg_stat_statements: " + consoleErr(statsErr)
			}
		case "wait-event-types", "wait-events":
			noun := "Wait event type"
			l.NameColumn = "Wait event type"
			if d.ID == "wait-events" {
				noun, l.NameColumn = "Wait event", "Wait event"
			}
			l.Columns = []string{"Avg time spent in wait (ms)", "Total time spent in wait (ms)", noun + " count", "%load by chart dimension"}
			for _, k := range keys {
				avg := us[k]
				if waits[k] > 0 {
					avg = us[k] / float64(waits[k])
				}
				l.Items = append(l.Items, console.Resource{Name: k, Fields: map[string]string{"Avg time spent in wait (ms)": alloyDBMs(avg),
					"Total time spent in wait (ms)": alloyDBMs(us[k]), noun + " count": strconv.FormatInt(waits[k], 10),
					"%load by chart dimension": alloyDBLoadShare(us[k], total)}})
			}
		case "database", "user":
			word, calls := "database", byDB
			l.NameColumn = "Database"
			if d.ID == "user" {
				word, calls, l.NameColumn = "user", byUser, "User"
			}
			l.Columns = []string{"Avg time spent in " + word + " (ms)", "Total time spent in " + word + " (ms)", "%load by chart dimension"}
			for _, k := range keys {
				avg := "-"
				if a := calls[k]; a != nil && a.calls > 0 {
					avg = alloyDBMs(us[k] / float64(a.calls))
				}
				l.Items = append(l.Items, console.Resource{Name: k, Fields: map[string]string{"Avg time spent in " + word + " (ms)": avg,
					"Total time spent in " + word + " (ms)": alloyDBMs(us[k]), "%load by chart dimension": alloyDBLoadShare(us[k], total)}})
			}
		}
		l.Total = len(l.Items)
		tab.Listing = l
		tabs = append(tabs, tab)
	}
	return tabs
}

// alloyDBAdvancedNote is the dashboard's note: where its readings come
// from.
const alloyDBAdvancedNote = "Advanced query insights: the database load is the instance's active connections, sampled from " +
	"pg_stat_activity every second since the dashboard was reset (when advanced query insights were turned on), over the " +
	"Time range chosen (kept by minute for a day and by hour for 30 days); each value's seconds of work a second, its CPU (CPU) or its wait event. The tab chosen is the Database Load by " +
	"execution time choice. Times called, rows and execution time are pg_stat_statements'."

// ---- Active queries ----

// alloyDBActiveTab is an instance's Active queries view.
func alloyDBActiveTab(ctx context.Context, s *alloydb.Server, c *alloydbpb.Cluster, in *alloydbpb.Instance) console.Section {
	id := lastSegment(in.GetName())
	tab := console.Section{ID: "aq-" + id, Label: "Active queries: " + id,
		Note: "The instance's connections now, from pg_stat_activity on each of its nodes. Process ID, under it the processes " +
			"waiting on it (up to three levels deep): \"waiting\" marks a process waiting on another, \"blocking N\" one N others wait on."}
	l := console.Listing{TableTitle: "Longest running transactions", NameColumn: "Process ID", Noun: "transactions", ChildNoun: "blocked processes",
		Columns: []string{"Node ID", "Query", "Status", "Session duration (seconds)", "Transaction duration (seconds)", "Query duration (seconds)",
			"Wait event type", "Wait event", "Database", "Application name", "User name", "Client address"},
		RefreshSeconds: 60}
	o := in.GetObservabilityConfig()
	if !o.GetTrackActiveQueries() {
		l.Prompt = "Active query analysis is off: turn it on with Edit, under Enable advanced query insights features for AlloyDB."
		tab.Listing = l
		return tab
	}
	if in.GetState() != alloydbpb.Instance_READY || in.GetActivationPolicy() == alloydbpb.Instance_NEVER {
		l.Unavailable = "The instance is " + alloyDBState(in.GetState()) + ": its server is not serving."
		tab.Listing = l
		return tab
	}
	view, err := s.ActiveQueries(ctx, in.GetName())
	if err != nil {
		l.Unavailable = "cannot read the instance's connections: " + consoleErr(err)
		tab.Listing = l
		return tab
	}
	secs := func(v float64) string { return strconv.FormatFloat(math.Round(v*100)/100, 'f', -1, 64) }
	row := func(p alloydb.ActiveProcess, prefix string) console.Resource {
		name := prefix + strconv.Itoa(int(p.PID))
		var marks []string
		if len(p.BlockedBy) > 0 {
			marks = append(marks, "waiting")
		}
		if n := len(p.Blocking); n > 0 {
			marks = append(marks, "blocking "+strconv.Itoa(n))
		}
		if len(marks) > 0 {
			name += " (" + strings.Join(marks, ", ") + ")"
		}
		return console.Resource{Name: name, Fields: map[string]string{"Node ID": kmsOrDash(p.NodeID), "Query": kmsOrDash(p.Query), "Status": p.State,
			"Session duration (seconds)": secs(p.SessionSeconds), "Transaction duration (seconds)": secs(p.TransactionSeconds),
			"Query duration (seconds)": secs(p.QuerySeconds), "Wait event type": kmsOrDash(p.WaitEventType), "Wait event": kmsOrDash(p.WaitEvent),
			"Database": p.Database, "Application name": kmsOrDash(p.Application), "User name": p.User, "Client address": kmsOrDash(p.Client)}}
	}
	dbs, users, nodes := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, p := range view.Transactions {
		r := row(p, "")
		r.Actions = []console.Action{alloyDBTerminateAction(p)}
		r.ActsOn = []string{c.GetName(), "active", id, p.NodeID, strconv.Itoa(int(p.PID))}
		for _, d := range view.Dependencies(p) {
			r.Children = append(r.Children, row(d.Process, strings.Repeat("↳ ", d.Level)))
		}
		dbs[p.Database], users[p.User], nodes[p.NodeID] = true, true, true
		l.Items = append(l.Items, r)
	}
	l.Total = len(l.Items)
	l.Menus = []console.ListMenu{{Label: "Database", Key: "Database", Options: sortedSet(dbs)}, {Label: "User", Key: "User name", Options: sortedSet(users)}}
	if in.GetInstanceType() == alloydbpb.Instance_READ_POOL {
		// "Node ID: shown only for read pool instances."
		l.Menus = append(l.Menus, console.ListMenu{Label: "Node ID", Key: "Node ID", Options: sortedSet(nodes)})
	}
	if view.Total > len(view.Transactions) {
		l.Note = fmt.Sprintf("The top %d of %d transactions.", len(view.Transactions), view.Total)
	}
	counts := func(m map[string]int64, order []string) []console.Property {
		var keys []string
		if order != nil {
			keys = order
		} else {
			for k := range m {
				keys = append(keys, k)
			}
			sort.Strings(keys)
		}
		var out []console.Property
		for _, k := range keys {
			if n, ok := m[k]; ok || order != nil {
				out = append(out, console.Property{Label: k, Value: strconv.FormatInt(n, 10)})
			}
		}
		if len(out) == 0 {
			out = append(out, console.Property{Label: "None", Value: "0"})
		}
		return out
	}
	var buckets []string
	for _, b := range alloydb.TransactionBuckets {
		buckets = append(buckets, b.Label)
	}
	l.Summary = []console.PropertyGroup{
		{Heading: "Connections by connection state", Properties: counts(view.ByState, nil)},
		{Heading: "Connections by wait event type", Properties: counts(view.ByWaitEventType, nil)},
		{Heading: "Transaction durations", Properties: counts(view.TransactionDurations, buckets)},
	}
	tab.Listing = l
	return tab
}

// alloyDBTerminateAction is a transaction row's Terminate connection.
func alloyDBTerminateAction(p alloydb.ActiveProcess) console.Action {
	return console.Action{ID: "terminate-connection", Label: "Terminate connection", Destructive: true, ConfirmStyle: console.DeleteConfirmClick,
		ConfirmTitle: "Terminate connection", Submit: "Confirm",
		Confirm: fmt.Sprintf("Process %d's connection is ended (pg_terminate_backend), its transaction rolled back. Forcibly terminating "+
			"a backend in the middle of a transaction can cause data inconsistency. A query that still appears afterwards was not terminated.", p.PID)}
}

// terminateConnection is Terminate connection at [cluster, "active",
// instance, node, pid].
func (p alloyDBProvider) terminateConnection(ctx context.Context, s *alloydb.Server, c *alloydbpb.Cluster, path []string) error {
	pid, err := strconv.ParseInt(path[4], 10, 32)
	if err != nil {
		return fmt.Errorf("process ID %q", path[4])
	}
	return s.TerminateConnection(ctx, c.GetName()+"/instances/"+path[2], path[3], int32(pid))
}

// ---- Edit ----

// alloyDBAdvancedFields are Edit's advanced query insights settings.
func alloyDBAdvancedFields(c *alloydbpb.Cluster, in *alloydbpb.Instance) []console.Field {
	o := in.GetObservabilityConfig()
	if o == nil {
		o = &alloydbpb.Instance_ObservabilityInstanceConfig{}
	}
	b := func(v *bool, def bool) string {
		if v == nil {
			return strconv.FormatBool(def)
		}
		return strconv.FormatBool(*v)
	}
	plans := int32(alloydb.ObservabilityDefaultPlans)
	if o.QueryPlansPerMinute != nil {
		plans = o.GetQueryPlansPerMinute()
	}
	length := alloydb.ObservabilityDefaultQueryLength
	if o.MaxQueryStringLength != nil {
		length = int(o.GetMaxQueryStringLength())
	}
	adv := console.Field{Name: "advanced", Label: "Enable advanced query insights features for AlloyDB", Type: "checkbox",
		Default: strconv.FormatBool(o.GetEnabled()),
		Help: "Turns on Wait event analysis and Active query analysis and raises the maximum query length from 4500 to 100000 bytes. " +
			"The query insights dashboard resets."}
	if c.GetClusterType() == alloydbpb.Cluster_SECONDARY || in.GetInstanceType() == alloydbpb.Instance_SECONDARY {
		adv.Unavailable = "You can't enable advanced query insights on secondary clusters: enable them on the primary cluster."
	} else if !o.GetEnabled() && c.GetDatabaseVersion() < alloydbpb.DatabaseVersion_POSTGRES_18 {
		adv.Confirm, adv.ConfirmValue, adv.ConfirmTitle, adv.ConfirmButton = "Saving these changes restarts the instance: "+
			"for clusters compatible with PostgreSQL 17 or earlier, enabling advanced query insights requires a restart.",
			"true", "Changes require restart", "Confirm and restart"
	}
	return []console.Field{adv,
		{Name: "trackWaitEvents", Label: "Wait event analysis", Type: "checkbox", Default: b(o.TrackWaitEvents, true), ShowWhen: "advanced",
			Help: "Records the wait events during query execution: the Database load by Wait event type and Wait event."},
		{Name: "trackActiveQueries", Label: "Active query analysis", Type: "checkbox", Default: b(o.TrackActiveQueries, false), ShowWhen: "advanced",
			Help: "The Active queries view: the running transactions, and Terminate connection."},
		{Name: "preserveComments", Label: "Store query comments", Type: "checkbox", Default: b(o.PreserveComments, false), ShowWhen: "advanced"},
		{Name: "advRecordApplicationTags", Label: "Store application tags", Type: "checkbox", Default: b(o.RecordApplicationTags, false), ShowWhen: "advanced"},
		{Name: "advPlanSampling", Label: "Query plan sampling", Type: "checkbox", Default: strconv.FormatBool(plans > 0), ShowWhen: "advanced",
			Help: "Samples the executed query plans, up to the maximum sampling rate a minute across all databases (queryPlansPerMinute)."},
		{Name: "advQueryPlansPerMinute", Label: "Maximum sampling rate", Type: "number", Default: strconv.Itoa(int(max(plans, 1))),
			ShowWhen: "advanced&advPlanSampling", Pattern: `^([1-9]|[1-9][0-9]|1[0-9]{2}|200)$`, Help: "1 to 200 plans a minute (20 by default)."},
		{Name: "advQueryStringLength", Label: "Query lengths", Type: "number", Required: true, Default: strconv.Itoa(length), ShowWhen: "advanced",
			Pattern: `^(10[2-9][0-9]|1[1-9][0-9]{2}|[2-9][0-9]{3}|[1-9][0-9]{4}|100000)$`,
			Help:    "1024 to 100000 bytes (10240 by default). On PostgreSQL 17 or earlier, a change restarts the instance."},
	}
}

// alloyDBAdvancedConfig is the observability_config Edit's values set,
// nil with advanced query insights off.
func alloyDBAdvancedConfig(values map[string]string) (*alloydbpb.Instance_ObservabilityInstanceConfig, error) {
	if !on(values["advanced"]) {
		return nil, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(values["advQueryStringLength"]))
	if err != nil || n < alloydb.ObservabilityMinQueryLength || n > alloydb.ObservabilityMaxQueryLength {
		return nil, fmt.Errorf("query lengths are 1024 to 100000 bytes")
	}
	rate := 0
	if on(values["advPlanSampling"]) {
		rate, err = strconv.Atoi(strings.TrimSpace(values["advQueryPlansPerMinute"]))
		if err != nil || rate < 1 || rate > alloydb.ObservabilityMaxPlans {
			return nil, fmt.Errorf("the maximum sampling rate is 1 to 200")
		}
	}
	return &alloydbpb.Instance_ObservabilityInstanceConfig{Enabled: proto.Bool(true), TrackWaitEvents: proto.Bool(on(values["trackWaitEvents"])),
		TrackActiveQueries: proto.Bool(on(values["trackActiveQueries"])), PreserveComments: proto.Bool(on(values["preserveComments"])),
		RecordApplicationTags: proto.Bool(on(values["advRecordApplicationTags"])), QueryPlansPerMinute: proto.Int32(int32(rate)),
		MaxQueryStringLength: proto.Int32(int32(n))}, nil
}

// editAdvancedInsights saves Edit with advanced query insights on: their
// settings, and Store client IP addresses as both their
// track_client_address (v1beta's, which they follow) and
// query_insights_config's, which standard query insights follow once
// they are off.
func (p alloyDBProvider) editAdvancedInsights(ctx context.Context, s *alloydb.Server, name string, obs *alloydbpb.Instance_ObservabilityInstanceConfig,
	values map[string]string) error {
	in, err := s.GetInstance(ctx, &alloydbpb.GetInstanceRequest{Name: name})
	if err != nil {
		return err
	}
	q := alloydb.EffectiveInsights(&alloydbpb.Instance{QueryInsightsConfig: in.GetQueryInsightsConfig()})
	q.RecordClientAddress = proto.Bool(on(values["recordClientAddress"]))
	alloydb.SetTrackClientAddress(obs, on(values["recordClientAddress"]))
	if v, ok := alloydb.BetaObservabilityBool(in.GetObservabilityConfig(), alloydb.ObservabilityAssistive); ok {
		// Kept as set through v1beta: the Edit has no such setting.
		alloydb.SetBetaObservabilityBool(obs, alloydb.ObservabilityAssistive, &v)
	}
	op, err := s.UpdateInstance(ctx, &alloydbpb.UpdateInstanceRequest{Instance: &alloydbpb.Instance{Name: name, QueryInsightsConfig: q,
		ObservabilityConfig: obs}, UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"query_insights_config", "observability_config"}}})
	if err != nil {
		return err
	}
	return alloyDBWait(ctx, s, op, 30*time.Second)
}
