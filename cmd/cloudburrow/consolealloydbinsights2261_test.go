package main

import (
	"testing"

	"github.com/cloudburrow/cloudburrow/internal/service/alloydb"
)

// TestConsoleAlloyDBExecutions2261 (#2261): with every execution's
// figures, the Queries table has a row per query, database, user and
// client address (Load by total time, CPU, IO wait and lock wait; Avg
// rows fetched), and a query pg_stat_statements has that no execution
// was seen of keeps its row with no client; without them the table is
// pg_stat_statements' alone. The Tags table's rows get Avg rows fetched,
// Load by CPU and Load by IO wait.
func TestConsoleAlloyDBExecutions2261(t *testing.T) {
	tags := alloydb.Tags{Application: "shop"}
	tel := alloydb.Telemetry{Reading: true, LogsRead: true, Executions: true, Queries: map[int64]string{11: "SELECT name FROM items WHERE id < $1"},
		TagValues: map[string]alloydb.Tags{tags.Hash(): tags},
		PerQueryExec: []alloydb.ExecStat{
			{Database: "shop", User: "app", Client: "10.0.0.7", QueryID: 11, Calls: 4, ExecUs: 8000, Rows: 10, IOReadUs: 2000},
			{Database: "shop", User: "app", Client: "10.0.0.8", QueryID: 11, Calls: 1, ExecUs: 2000, Rows: 1}},
		PerTagExec: []alloydb.ExecStat{{Database: "shop", User: "app", Client: "10.0.0.7", TagHash: tags.Hash(), Calls: 4, ExecUs: 8000, Rows: 10, IOReadUs: 2000}},
		Locks:      []alloydb.LockStat{{Database: "shop", User: "app", Client: "10.0.0.7", LockType: "hw", QueryID: 11, TagHash: tags.Hash(), Us: 1000}}}
	stats := []alloydb.QueryStat{{QueryID: 11, Query: "SELECT name FROM items WHERE id < $1", Database: "shop", User: "app", Calls: 9},
		{QueryID: 12, Query: "SELECT 1", Database: "shop", User: "app", Calls: 2, TotalMs: 1, Rows: 2}}
	items, ok := alloyDBQueryExecItems(tel, stats, "projects/p/locations/l/clusters/c", "primary", 1024)
	// Query 11's two clients' rows, the 4 calls pg_stat_statements counted
	// beyond the 5 read from the log (client unknown, #2251), and query 12.
	if !ok || len(items) != 4 {
		t.Fatalf("Queries rows = %v, %+v", ok, items)
	}
	first := items[0]
	if first.Name != "SELECT name FROM items WHERE id < $1" || first.Fields["Client address"] != "10.0.0.7" || first.Fields["Times called"] != "4" ||
		first.Fields["Avg rows fetched"] != "2.50" || first.Fields["Avg execution time (ms)"] != "2.000" || first.Fields["Load by total time"] != "72.7%" ||
		first.Fields["Load by IO wait"] != "100.0%" || first.Fields["Load by lock wait"] != "100.0%" || first.Opens[3] != alloydb.QueryHash(11) {
		t.Errorf("the 10.0.0.7 row = %+v", first)
	}
	var unseen, unread bool
	for _, it := range items {
		if it.Name == "SELECT 1" {
			unseen = it.Fields["Client address"] == orDash("") && it.Fields["Times called"] == "2" && it.Fields["Avg rows fetched"] == "1.00"
		}
		if it.Name == "SELECT name FROM items WHERE id < $1" && it.Fields["Client address"] == orDash("") {
			unread = it.Fields["Times called"] == "4" && it.Fields["Avg rows fetched"] == "0.00"
		}
	}
	if !unseen {
		t.Errorf("the query no execution was seen of: %+v", items)
	}
	if !unread {
		t.Errorf("the calls not read from the log: %+v", items)
	}
	tel.Executions = false
	if _, ok := alloyDBQueryExecItems(tel, stats, "c", "primary", 1024); ok {
		t.Error("the Queries table without every execution's figures is not pg_stat_statements'")
	}
	tel.Executions = true
	f := alloyDBTagExecFields(alloyDBTagExecRows(tel))[[3]string{tags.Hash(), "shop", "10.0.0.7"}]
	if f["Avg rows fetched"] != "2.50" || f["Load by IO wait"] != "100.0%" || f["Load by CPU"] != "100.0%" || f["Load by lock wait"] != "100.0%" {
		t.Errorf("the Tags row's figures = %v", f)
	}
	if got := alloyDBTagRowsFetched(tel, tags.Hash(), "shop", "app", "10.0.0.7"); got != "2.50" {
		t.Errorf("the tag's Avg rows fetched = %s", got)
	}
}

// TestConsoleAlloyDBTimesCalled2251 (#2251): a normalized query's Times
// called is every call pg_stat_statements has counted, as Google's is the
// query's aggregated calls, though the collector has read only some of
// its executions from the log (main CI 47715140373 read 1 of 3): one
// client's row carries the calls not read yet; with every call read, or
// more read than pg_stat_statements counted when read, the row is the
// executions' own.
func TestConsoleAlloyDBTimesCalled2251(t *testing.T) {
	const q = "SELECT name FROM ins_items WHERE id < $1"
	tel := alloydb.Telemetry{Reading: true, LogsRead: true, Executions: true, Queries: map[int64]string{21: q},
		PerQueryExec: []alloydb.ExecStat{{Database: "postgres", User: "postgres", Client: "172.18.0.1", QueryID: 21, Calls: 1, ExecUs: 1000, Rows: 9}}}
	for _, c := range []struct {
		calls       int64
		totalMs     float64
		rows        int64
		want, avgMs string
	}{{3, 3, 30, "3", "1.000"}, {1, 1, 9, "1", "1.000"}, {0, 0, 0, "1", "1.000"}} {
		stats := []alloydb.QueryStat{{QueryID: 21, Query: q, Database: "postgres", User: "postgres", Calls: c.calls, TotalMs: c.totalMs, Rows: c.rows}}
		items, ok := alloyDBQueryExecItems(tel, stats, "projects/p/locations/l/clusters/c", "primary", 1024)
		if !ok || len(items) != 1 {
			t.Fatalf("pg_stat_statements' %d calls: Queries rows = %v, %+v", c.calls, ok, items)
		}
		if f := items[0].Fields; f["Times called"] != c.want || f["Client address"] != "172.18.0.1" || f["Avg execution time (ms)"] != c.avgMs {
			t.Errorf("pg_stat_statements' %d calls: the row = %+v", c.calls, items[0])
		}
	}
}
