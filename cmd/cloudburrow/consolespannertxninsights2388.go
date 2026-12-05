package main

// Spanner's Transaction insights (#2388 round 3), as Google's console has
// it (docs.cloud.google.com/spanner/docs/use-lock-and-transaction-insights,
// re-read 2026-12-02): an instance's and a database's dashboard, with the
// Databases list and Time range, the Average latency (all transactions) and
// Average latency (per transaction) graphs over the table of transactions
// (Fingerprint, Transaction tag, Tables affected, Table.column Read,
// Table.column Written, Avg latency (seconds), the slowest first) and its
// Filter; a transaction's Transaction details page, with its metric bar
// (Average bytes, Average latency, Average commit latency, Total attempt
// count, Total abort count) and the Total attempts and aborts and Average
// participants graphs. Lock insights' Sample lock requests link here with
// View transactions, filtered to the sampled column.
//
// The figures are SPANNER_SYS.TXN_STATS_TOP_* and TXN_STATS_TOTAL_*
// (internal/spannerfront), read from the Spanner front's own path.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/spannerfront"
)

// spannerInsightsTxns is the path segment of a transaction's Transaction
// details page under its database: [instance, database, "transactions",
// fingerprint].
const spannerInsightsTxns = "transactions"

// spannerTxnSection is Transaction insights' tab, whose filter travels as
// sfilter.transaction-insights.
const spannerTxnSection = "transaction-insights"

// spannerTxnAgg is a transaction fingerprint's rows over the range.
type spannerTxnAgg struct {
	db, fp, tag                                 string
	read, written, deleted                      []string
	attempts, commits, aborts                   int64
	latency, commitLatency, bytes, participants float64
	byInterval                                  map[time.Time]spannerfront.SysStatsTxnRow
}

func (a *spannerTxnAgg) add(r spannerfront.SysStatsTxnRow) {
	a.read = spannerUnion(a.read, r.ReadColumns)
	a.written = spannerUnion(a.written, r.WriteColumns)
	a.deleted = spannerUnion(a.deleted, r.DeleteTables)
	a.attempts += r.Attempts
	a.commits += r.Commits
	a.aborts += r.Aborts
	a.latency += r.TotalLatency
	a.commitLatency += r.CommitLatency
	a.bytes += r.Bytes
	a.participants += r.Participants
	a.byInterval[r.IntervalEnd.UTC()] = r
}

// tables are the tables the transaction read, wrote or deleted from.
func (a *spannerTxnAgg) tables() []string {
	var out []string
	for _, c := range append(append([]string{}, a.read...), a.written...) {
		if t, _, ok := strings.Cut(c, "."); ok {
			out = spannerUnion(out, []string{t})
		}
	}
	return spannerUnion(out, a.deleted)
}

func (a *spannerTxnAgg) avgLatency() float64 { return spannerAvg(a.latency, a.commits) }

func spannerUnion(a, b []string) []string {
	for _, x := range b {
		found := false
		for _, y := range a {
			if x == y {
				found = true
				break
			}
		}
		if !found {
			a = append(a, x)
		}
	}
	sort.Strings(a)
	return a
}

// spannerTxnAggs are the range's transactions over the databases' reports,
// the highest average latency first.
func spannerTxnAggs(reps []spannerDBReport, rng spannerRange) []*spannerTxnAgg {
	by := map[string]*spannerTxnAgg{}
	for _, rep := range reps {
		for _, row := range rep.r.TxnTop[rng.Grain] {
			if !rng.in(row.IntervalEnd) {
				continue
			}
			key := rep.id + "/" + row.Fingerprint
			a := by[key]
			if a == nil {
				a = &spannerTxnAgg{db: rep.id, fp: row.Fingerprint, tag: row.Tag, byInterval: map[time.Time]spannerfront.SysStatsTxnRow{}}
				by[key] = a
			}
			a.add(row)
		}
	}
	out := make([]*spannerTxnAgg, 0, len(by))
	for _, a := range by {
		out = append(out, a)
	}
	// "Avg latency (seconds) ... sorted in descending order by default"
	sort.Slice(out, func(i, j int) bool {
		if out[i].avgLatency() != out[j].avgLatency() {
			return out[i].avgLatency() > out[j].avgLatency()
		}
		if out[i].db != out[j].db {
			return out[i].db < out[j].db
		}
		return out[i].fp < out[j].fp
	})
	return out
}

// spannerTxnFilterProps are the properties the Filter takes, by its lower
// case name: each a row's values for it. "Table.column" is either a read
// or a written column (Lock insights' View transactions).
var spannerTxnFilterProps = map[string]func(a *spannerTxnAgg) []string{
	"fingerprint":          func(a *spannerTxnAgg) []string { return []string{a.fp} },
	"transaction tag":      func(a *spannerTxnAgg) []string { return []string{a.tag} },
	"tables affected":      func(a *spannerTxnAgg) []string { return a.tables() },
	"table.column read":    func(a *spannerTxnAgg) []string { return a.read },
	"table.column written": func(a *spannerTxnAgg) []string { return a.written },
	"table.column":         func(a *spannerTxnAgg) []string { return append(append([]string{}, a.read...), a.written...) },
}

// spannerTxnCond is one condition of the Filter: PROPERTY: TEXT (a value
// contains it) or PROPERTY = VALUE (a value is it), case-insensitive.
type spannerTxnCond struct {
	values func(a *spannerTxnAgg) []string
	text   string
	exact  bool
}

// spannerTxnFilter parses the Filter: conditions joined by AND; text with
// neither ':' nor '=' matches any column.
func spannerTxnFilter(f string) ([]spannerTxnCond, error) {
	var out []spannerTxnCond
	f = strings.TrimSpace(f)
	if f == "" {
		return nil, nil
	}
	for _, part := range splitFold(f, " AND ") {
		part = strings.TrimSpace(part)
		i := strings.IndexAny(part, ":=")
		if i < 0 {
			out = append(out, spannerTxnCond{text: strings.ToLower(part)})
			continue
		}
		prop := strings.ToLower(strings.TrimSpace(part[:i]))
		get, ok := spannerTxnFilterProps[prop]
		if !ok {
			return nil, fmt.Errorf("unknown property %q: use Fingerprint, Transaction tag, Tables affected, Table.column Read, Table.column Written or Table.column", strings.TrimSpace(part[:i]))
		}
		out = append(out, spannerTxnCond{values: get, text: strings.ToLower(strings.TrimSpace(part[i+1:])), exact: part[i] == '='})
	}
	return out, nil
}

// splitFold splits s at each case-insensitive sep.
func splitFold(s, sep string) []string {
	var out []string
	low, lsep := strings.ToLower(s), strings.ToLower(sep)
	for {
		i := strings.Index(low, lsep)
		if i < 0 {
			return append(out, s)
		}
		out = append(out, s[:i])
		s, low = s[i+len(sep):], low[i+len(sep):]
	}
}

func (c spannerTxnCond) match(a *spannerTxnAgg) bool {
	var vals []string
	if c.values == nil {
		for _, get := range spannerTxnFilterProps {
			vals = append(vals, get(a)...)
		}
	} else {
		vals = c.values(a)
	}
	for _, v := range vals {
		v = strings.ToLower(v)
		if (c.exact && v == c.text) || (!c.exact && strings.Contains(v, c.text)) {
			return true
		}
	}
	return false
}

// spannerTxnFilterValue is the View transactions filter of a sampled lock
// column ("Singers.SingerInfo"): the transactions that read or wrote it;
// a row's _exists column, the transactions that touched its table.
func spannerTxnFilterValue(column string) string {
	if t, ok := strings.CutSuffix(column, "._exists"); ok {
		return "Tables affected = " + t
	}
	return "Table.column = " + column
}

// spannerTxnInsights is an instance's Transaction insights section (all its
// databases, the Databases list choosing one), or, with fixed set, a
// database's.
func (p spannerProvider) spannerTxnInsights(ctx context.Context, project, instanceID string, dbIDs []string, fixed string) console.Section {
	rng := spannerRangeOf(ctx)
	sec := console.Section{ID: spannerTxnSection, Label: "Transaction insights", SeriesTitle: "Average latency (all transactions)",
		Pickers: spannerInsightsPickers(ctx, dbIDs, fixed == ""),
		Note: "SPANNER_SYS.TXN_STATS_TOP_" + rng.Grain + " and TXN_STATS_TOTAL_" + rng.Grain + " over " + rng.phrase() +
			": each read-write transaction's latency from its first operation to its commit, grouped by its tag or, untagged, by the columns it reads and writes."}
	chosen := spannerChosenDatabases(ctx, dbIDs)
	if fixed != "" {
		chosen = []string{fixed}
	}
	filter := console.SectionFilter(ctx, spannerTxnSection)
	sf := &console.ServerFilter{Value: filter, Placeholder: "Table.column = Singers.FirstName",
		Help: "PROPERTY: TEXT (contains) or PROPERTY = VALUE, joined by AND; properties: Fingerprint, Transaction tag, Tables affected, Table.column Read, Table.column Written, Table.column (read or written)."}
	cols := []string{"Transaction tag", "Tables affected", "Table.column Read", "Table.column Written", "Avg latency (seconds)"}
	if len(chosen) > 1 {
		cols = append([]string{"Database"}, cols...)
	}
	l := console.Listing{TableTitle: "Transactions", NameColumn: "Fingerprint", Noun: "transactions", RowsOpenable: true, Columns: cols, ServerFilter: sf}
	conds, ferr := spannerTxnFilter(filter)
	if ferr != nil {
		sf.Error = ferr.Error()
		sec.Listing = l
		return sec
	}
	instName := fmt.Sprintf("projects/%s/instances/%s", project, instanceID)
	reps, err := p.spannerReports(ctx, instName, chosen)
	if err != nil {
		sec.Listing = console.Listing{TableTitle: "Transactions", Unavailable: "cannot read the transaction statistics: " + err.Error()}
		return sec
	}
	now := time.Now().UTC()
	points := spannerPoints(rng, now)
	// Average latency (all transactions): every transaction's, by interval
	sum, commits := map[time.Time]float64{}, map[time.Time]int64{}
	for _, rep := range reps {
		for _, row := range rep.r.TxnTotal[rng.Grain] {
			sum[row.IntervalEnd.UTC()] += row.TotalLatency
			commits[row.IntervalEnd.UTC()] += row.Commits
		}
	}
	all := map[time.Time]float64{}
	for t, s := range sum {
		if commits[t] > 0 {
			all[t] = s / float64(commits[t])
		}
	}
	sec.Series = []console.ChartSeries{spannerSeries("Average latency (all transactions)", "seconds", points, all)}
	aggs := spannerTxnAggs(reps, rng)
	var shown []*spannerTxnAgg
	for _, a := range aggs {
		ok := true
		for _, c := range conds {
			if !c.match(a) {
				ok = false
				break
			}
		}
		if ok {
			shown = append(shown, a)
		}
	}
	// Average latency (per transaction): the five slowest shown
	for i, a := range shown {
		if i == 5 {
			break
		}
		v := map[time.Time]float64{}
		for t, row := range a.byInterval {
			if row.Commits > 0 {
				v[t] = row.AvgLatency
			}
		}
		sec.Series = append(sec.Series, spannerSeries("Average latency (per transaction): "+orDash(a.tag)+" "+a.fp, "seconds", points, v))
	}
	for _, a := range shown {
		l.Items = append(l.Items, console.Resource{Name: a.fp, Opens: []string{instanceID, a.db, spannerInsightsTxns, a.fp},
			Fields: map[string]string{
				"Database":              a.db,
				"Transaction tag":       orDash(a.tag),
				"Tables affected":       orDash(strings.Join(a.tables(), ", ")),
				"Table.column Read":     orDash(strings.Join(a.read, ", ")),
				"Table.column Written":  orDash(strings.Join(a.written, ", ")),
				"Avg latency (seconds)": fmt.Sprintf("%.6f", a.avgLatency()),
			}})
	}
	l.Total = len(l.Items)
	if len(l.Items) == 0 && filter == "" {
		l.Prompt = "No read-write transactions in " + rng.phrase() + " yet: commit one, and its statistics appear once its interval has ended."
	}
	sec.Listing = l
	return sec
}

// spannerTxnDetails is a transaction's Transaction details page.
func (p spannerProvider) spannerTxnDetails(ctx context.Context, project, instanceID, dbID, fp string) (console.Detail, error) {
	dbName := fmt.Sprintf("projects/%s/instances/%s/databases/%s", project, instanceID, dbID)
	r, err := p.spannerReport(ctx, dbName)
	if err != nil {
		return console.Detail{Unavailable: "cannot read the transaction statistics: " + err.Error()}, nil
	}
	now := time.Now().UTC()
	rng := spannerRangeAt(ctx, now)
	var a *spannerTxnAgg
	for _, x := range spannerTxnAggs([]spannerDBReport{{id: dbID, r: r}}, rng) {
		if x.fp == fp {
			a = x
		}
	}
	if a == nil {
		return console.Detail{Unavailable: "no statistics of transaction " + fp + " in " + rng.phrase() + ": the 1-minute rows are kept 6 hours, the 10-minute ones 4 days and the hourly ones 30 days."}, nil
	}
	perMin := rng.minutes()
	summary := []console.Property{
		{Label: "Fingerprint", Value: a.fp},
		{Label: "Transaction tag", Value: orDash(a.tag)},
		{Label: "Tables affected", Value: orDash(strings.Join(a.tables(), ", "))},
		{Label: "Table.column Read", Value: orDash(strings.Join(a.read, ", "))},
		{Label: "Table.column Written", Value: orDash(strings.Join(a.written, ", "))},
		// the metric bar
		{Label: "Average bytes", Value: fmt.Sprintf("%.0f", spannerAvg(a.bytes, a.commits))},
		{Label: "Average latency", Value: fmt.Sprintf("%.6f s", a.avgLatency())},
		{Label: "Average commit latency", Value: fmt.Sprintf("%.6f s", spannerAvg(a.commitLatency, a.commits))},
		{Label: "Total attempt count", Value: fmt.Sprintf("%.2f per minute", float64(a.attempts)/perMin)},
		{Label: "Total abort count", Value: fmt.Sprintf("%.2f per minute", float64(a.aborts)/perMin)},
	}
	points := spannerPoints(rng, now)
	attempts, aborts, parts := map[time.Time]float64{}, map[time.Time]float64{}, map[time.Time]float64{}
	step := rng.Step.Minutes()
	for t, row := range a.byInterval {
		attempts[t], aborts[t] = float64(row.Attempts)/step, float64(row.Aborts)/step
		if row.Commits > 0 {
			parts[t] = row.AvgParticipants
		}
	}
	graphs := console.Section{ID: "transaction-graphs", Label: "Graphs", Kind: console.KindChart, Pickers: spannerInsightsPickers(ctx, nil, false),
		Note: "From SPANNER_SYS.TXN_STATS_TOP_" + rng.Grain + ", the table that fits the time range. The engine keeps every table in one split, so a commit has one participant.",
		Series: []console.ChartSeries{
			spannerSeries("Total attempts", "attempts per minute", points, attempts),
			spannerSeries("Total aborts", "aborts per minute", points, aborts),
			spannerSeries("Average participants", "participants", points, parts),
		}}
	return console.Detail{Summary: summary, Sections: []console.Section{graphs}}, nil
}
