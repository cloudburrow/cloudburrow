package main

// AlloyDB's insights pages, round 4 (#2261): what every execution's plan
// now gives (internal/service/alloydb/telemetry.go reads each top-level
// execution's EXPLAIN (ANALYZE, BUFFERS) from auto_explain), as Google's
// console has it (docs.cloud.google.com/alloydb/docs/using-query-insights,
// read 2026-11-28):
//
//   - the Queries table by client address, with the Client address filter
//     the dashboard has, and Load by lock wait;
//   - the Tags table's Avg rows fetched, Load by CPU and Load by IO wait;
//   - a tag's details: Avg rows fetched per database, and its IO wait in
//     the Database load chart.

import (
	"fmt"
	"math"
	"sort"
	"strconv"

	"github.com/cloudburrow/cloudburrow/internal/console"
	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// alloyDBExecRow is one key's executions: a query or a tag set, in one
// database, by one user (a query's) and from one client.
type alloyDBExecRow struct {
	queryID                      int64
	hash, database, user, client string
	tags                         alloydb.Tags
	calls, rows                  int64
	totalUs, ioUs, lockUs        float64
}

// cpuUs is the execution time less its IO and lock wait: CPU and CPU wait.
func (r alloyDBExecRow) cpuUs() float64 { return math.Max(0, r.totalUs-r.ioUs-r.lockUs) }

// avgRows is the rows fetched an execution, as Google's tables show it.
func (r alloyDBExecRow) avgRows() string {
	if r.calls == 0 {
		return "0"
	}
	return strconv.FormatFloat(float64(r.rows)/float64(r.calls), 'f', 2, 64)
}

// alloyDBQueryExecRows are the queries' executions since the collector
// started reading the server, by database, user and client, with their
// lock wait.
func alloyDBQueryExecRows(t alloydb.Telemetry) []alloyDBExecRow {
	type key struct {
		q                int64
		db, user, client string
	}
	locks := map[key]float64{}
	for _, l := range t.Locks {
		if l.QueryID != 0 {
			locks[key{l.QueryID, l.Database, l.User, l.Client}] += float64(l.Us)
		}
	}
	var out []alloyDBExecRow
	for _, e := range t.PerQueryExec {
		if e.Calls == 0 {
			continue
		}
		out = append(out, alloyDBExecRow{queryID: e.QueryID, hash: alloydb.QueryHash(e.QueryID), database: e.Database, user: e.User,
			client: e.Client, calls: e.Calls, rows: e.Rows, totalUs: e.ExecUs, ioUs: e.IOReadUs + e.IOWriteUs,
			lockUs: locks[key{e.QueryID, e.Database, e.User, e.Client}]})
	}
	sortExecRows(out)
	return out
}

// alloyDBTagExecRows are the tag sets' executions by database and client
// (Google's Tags table has no user), with their lock wait.
func alloyDBTagExecRows(t alloydb.Telemetry) []alloyDBExecRow {
	by := map[[3]string]*alloyDBExecRow{}
	for _, e := range t.PerTagExec {
		k := [3]string{e.TagHash, e.Database, e.Client}
		r := by[k]
		if r == nil {
			r = &alloyDBExecRow{hash: e.TagHash, database: e.Database, client: e.Client, tags: t.TagValues[e.TagHash]}
			by[k] = r
		}
		r.calls += e.Calls
		r.rows += e.Rows
		r.totalUs += e.ExecUs
		r.ioUs += e.IOReadUs + e.IOWriteUs
	}
	for _, l := range t.Locks {
		if r := by[[3]string{l.TagHash, l.Database, l.Client}]; r != nil && l.TagHash != "" {
			r.lockUs += float64(l.Us)
		}
	}
	out := make([]alloyDBExecRow, 0, len(by))
	for _, r := range by {
		if r.calls > 0 {
			out = append(out, *r)
		}
	}
	sortExecRows(out)
	return out
}

func sortExecRows(rows []alloyDBExecRow) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].totalUs != rows[j].totalUs {
			return rows[i].totalUs > rows[j].totalUs
		}
		a, b := rows[i], rows[j]
		return fmt.Sprint(a.hash, a.database, a.user, a.client) < fmt.Sprint(b.hash, b.database, b.user, b.client)
	})
}

// loadShare is v's share of of, as the Load by columns show it.
func loadShare(v, of float64) string {
	if of <= 0 {
		return "0%"
	}
	return fmt.Sprintf("%.1f%%", v*100/of)
}

// alloyDBQueryExecItems are the Queries table's rows from every
// execution's figures (#2261), and the executions pg_stat_statements has
// counted that the collector has not read from the log (run before it
// started reading the server, or logged since its last read), from
// stats, their client unknown. ok is false without every execution's
// figures: the table is then pg_stat_statements' alone.
//
// A normalized query's Times called is every call pg_stat_statements has
// counted, as Google's is the query's aggregated calls (#2251): when one
// client's executions are all the collector has read, that client's row
// carries the calls it has not read, and with several clients a row of
// unknown client carries them.
func alloyDBQueryExecItems(t alloydb.Telemetry, stats []alloydb.QueryStat, cluster, instance string, length int) ([]console.Resource, bool) {
	if !t.Executions {
		return nil, false
	}
	rows := alloyDBQueryExecRows(t)
	byKey := map[[3]string][]int{}
	texts := map[int64]string{}
	for i, r := range rows {
		k := [3]string{r.hash, r.database, r.user}
		byKey[k] = append(byKey[k], i)
	}
	for _, q := range stats {
		texts[q.QueryID] = q.Query
		if q.QueryID == 0 {
			continue
		}
		// What pg_stat_statements has counted beyond the executions read.
		missing := alloyDBExecRow{queryID: q.QueryID, hash: alloydb.QueryHash(q.QueryID), database: q.Database, user: q.User,
			calls: q.Calls, rows: q.Rows, totalUs: q.TotalMs * 1000, ioUs: q.IOMs * 1000}
		idx := byKey[[3]string{missing.hash, q.Database, q.User}]
		for _, i := range idx {
			missing.calls -= rows[i].calls
			missing.rows -= rows[i].rows
			missing.totalUs -= rows[i].totalUs
			missing.ioUs -= rows[i].ioUs
		}
		if missing.calls <= 0 {
			// Every call read (or more, run since pg_stat_statements was
			// read).
			continue
		}
		missing.rows, missing.totalUs, missing.ioUs = max(missing.rows, 0), math.Max(missing.totalUs, 0), math.Max(missing.ioUs, 0)
		if len(idx) == 1 {
			r := &rows[idx[0]]
			r.calls, r.rows, r.totalUs, r.ioUs = r.calls+missing.calls, r.rows+missing.rows, r.totalUs+missing.totalUs, r.ioUs+missing.ioUs
			continue
		}
		rows = append(rows, missing)
	}
	sortExecRows(rows)
	var total, cpu, io, lock float64
	for _, r := range rows {
		total, cpu, io, lock = total+r.totalUs, cpu+r.cpuUs(), io+r.ioUs, lock+r.lockUs
	}
	var out []console.Resource
	for _, r := range rows {
		text := t.Queries[r.queryID]
		if text == "" {
			text = texts[r.queryID]
		}
		if text == "" {
			text = "(query " + r.hash + ")"
		}
		avg := 0.0
		if r.calls > 0 {
			avg = r.totalUs / float64(r.calls) / 1000
		}
		out = append(out, console.Resource{Name: truncateQuery(text, length), Opens: []string{cluster, "query", instance, r.hash},
			Fields: map[string]string{"Database": r.database, "User": r.user, "Client address": orDash(r.client),
				"Load by total time": loadShare(r.totalUs, total), "Load by CPU": loadShare(r.cpuUs(), cpu),
				"Load by IO wait": loadShare(r.ioUs, io), "Load by lock wait": loadShare(r.lockUs, lock),
				"Avg execution time (ms)": fmt.Sprintf("%.3f", avg), "Times called": strconv.FormatInt(r.calls, 10),
				"Avg rows fetched": r.avgRows()}})
	}
	return out, true
}

// alloyDBTagExecFields are a Tags table row's figures from every
// execution's (#2261): the Load by columns, Avg rows fetched.
func alloyDBTagExecFields(rows []alloyDBExecRow) map[[3]string]map[string]string {
	var total, cpu, io, lock float64
	for _, r := range rows {
		total, cpu, io, lock = total+r.totalUs, cpu+r.cpuUs(), io+r.ioUs, lock+r.lockUs
	}
	out := map[[3]string]map[string]string{}
	for _, r := range rows {
		out[[3]string{r.hash, r.database, r.client}] = map[string]string{"Load by total time": loadShare(r.totalUs, total),
			"Load by CPU": loadShare(r.cpuUs(), cpu), "Load by IO wait": loadShare(r.ioUs, io), "Load by lock wait": loadShare(r.lockUs, lock),
			"Avg rows fetched": r.avgRows()}
	}
	return out
}

// alloyDBTagRowsFetched is the Avg rows fetched of one tag set's
// executions in one database by one user from one client ("-" without
// every execution's figures).
func alloyDBTagRowsFetched(t alloydb.Telemetry, hash, db, user, client string) string {
	if !t.Executions {
		return orDash("")
	}
	for _, e := range t.PerTagExec {
		if e.TagHash == hash && e.Database == db && e.User == user && e.Client == client {
			return alloyDBExecRow{calls: e.Calls, rows: e.Rows}.avgRows()
		}
	}
	return orDash("")
}
