package bigqueryfront

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Deleted datasets and tables, kept for their time travel window (#1460).
//
// BigQuery documents (https://cloud.google.com/bigquery/docs/time-travel,
// read 2026-10-16) that "you can undelete a dataset that is within your
// time travel window" (datasets.undelete, UNDROP SCHEMA,
// https://cloud.google.com/bigquery/docs/restore-deleted-datasets), and
// that a deleted table is restored by copying it at a time it existed,
// `bq cp dataset.table@TIME dataset.restored`, "within the time travel
// window", the dataset's maxTimeTravelHours (two to seven days, seven by
// default) after the deletion
// (https://cloud.google.com/bigquery/docs/restore-deleted-tables). After
// the window only Cloud Customer Care can restore it (the fail-safe
// period), which the emulator has nothing of.
//
// Measured first: datasets.undelete and UNDROP SCHEMA were 501, and a copy
// of table@TIME of a dropped table failed notFound. The engine drops a
// table's rows and its change table (#1418, googlesqlite patch 0036) with
// it, and the emulator drops every table of a dataset it deletes the same
// way (its DeleteTables, DROP TABLE through the engine).
//
// So before the front lets a table be deleted (tables.delete, DROP TABLE
// in a query, datasets.delete with deleteContents, DROP SCHEMA CASCADE) it
// copies the table's change table, every change of its last seven days
// with the change's row, order and time, into a table of its own dataset,
// _cloudburrow_dropped (which the engine records no history of and
// datasets.list leaves out), and keeps the table's resource (tables.get)
// and the deletion time in dropped.json on its state directory. A table
// whose change table cannot be read (one made before googlesqlite patch
// 0041) is copied as its rows are, which restores it as it was when it
// was deleted, not at an earlier time. A view keeps its resource only.
//
// Restoring writes a new table from the kept resource (its schema,
// description, labels, partitioning, clustering) through tables.insert,
// and its rows as they were at the time asked for, as timetravel.go reads
// a table's past from its change table: of each row, its last change at
// or before the time, when not a DELETE (or the END of a rebuild, #1466).
// An undelete keeps its change history, and what the front keeps of the
// table on its own (#1483, droppedkeep.go).
//
// A kept deletion expires once the window of the dataset (as it was when
// deleted) has passed, by the front's clock, which the admin's
// clock:advance moves (streamingbuffer.go); the front looks for expired
// ones whenever it keeps, lists or restores one, and deletes their
// copies. Kept since #1483 (droppedkeep.go): a materialized view, a table
// snapshot, the settings the front keeps of a table (enable_change_history,
// privacy_policy, tableoptions.go), its IAM policy and row access
// policies; and a dataset's routines and models (droppedroutines.go).
// Kept since #1522: an external table, as its definition (droppedkeep.go).

// droppedDatasetID is the front's dataset of the copies.
const droppedDatasetID = "_cloudburrow_dropped"

// droppedTable is a deleted table the front keeps.
type droppedTable struct {
	Project string `json:"project"`
	Dataset string `json:"dataset"`
	Table   string `json:"table"`
	// Copy is the table of droppedDatasetID holding its changes, "" for
	// a view.
	Copy string `json:"copy,omitempty"`
	// Final: Copy holds the rows as they were when it was deleted, not
	// its changes.
	Final    bool            `json:"final,omitempty"`
	Resource json.RawMessage `json:"resource"`
	// Created and Deleted are milliseconds since the epoch.
	Created int64 `json:"created"`
	Deleted int64 `json:"deleted"`
	Hours   int64 `json:"hours"` // the dataset's time travel window
	// WithDataset: deleted with its dataset, which an undelete restores.
	WithDataset bool `json:"withDataset,omitempty"`
	// Kind is the table's type when it is not a TABLE or VIEW:
	// MATERIALIZED_VIEW (its resource only) or SNAPSHOT (its rows, Final)
	// (#1483, droppedkeep.go), or EXTERNAL (its resource only, #1522).
	Kind string `json:"kind,omitempty"`
	// ForUpdate: Copy keeps each change's update flag (#1483).
	ForUpdate bool `json:"forUpdate,omitempty"`
	// Extras are the front's own records of the table (droppedkeep.go).
	Extras *keptExtras `json:"extras,omitempty"`
}

// droppedDataset is a deleted dataset the front keeps.
type droppedDataset struct {
	Project  string          `json:"project"`
	Dataset  string          `json:"dataset"`
	Resource json.RawMessage `json:"resource"`
	Deleted  int64           `json:"deleted"`
	Hours    int64           `json:"hours"`
	// Routines (functions' Routine resources), Procedures and Models are
	// the dataset's, kept with it (#1483, droppedroutines.go).
	Routines   []json.RawMessage     `json:"routines,omitempty"`
	Procedures map[string]storedProc `json:"procedures,omitempty"`
	Models     []bqModel             `json:"models,omitempty"`
}

func (d droppedTable) expires() int64   { return d.Deleted + d.Hours*int64(time.Hour/time.Millisecond) }
func (d droppedDataset) expires() int64 { return d.Deleted + d.Hours*int64(time.Hour/time.Millisecond) }

type savedDropped struct {
	Tables   []droppedTable   `json:"tables"`
	Datasets []droppedDataset `json:"datasets"`
}

// droppedStore is what the front keeps of deleted tables and datasets.
type droppedStore struct {
	mu   sync.Mutex
	s    savedDropped
	path string
	logf func(string, ...any)
}

func droppedStateFile(dir string) string { return filepath.Join(dir, "dropped.json") }

// keep restores the store from path and from then on keeps it there.
func (s *droppedStore) keep(path string, logf func(string, ...any)) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	b, err := os.ReadFile(path)
	var saved savedDropped
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		logf("bigquery front: read %s: %v; starting without the deleted tables it kept", path, err)
	case json.Unmarshal(b, &saved) != nil:
		logf("bigquery front: %s is unreadable; starting without the deleted tables it kept", path)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.s, s.path, s.logf = saved, path, logf
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		logf("bigquery front: %v", err)
	}
	s.saveLocked()
}

func (s *droppedStore) saveLocked() {
	if s.path == "" {
		return
	}
	b, err := json.Marshal(s.s)
	if err == nil {
		err = writeFileAtomic(s.path, b)
	}
	if err != nil {
		s.logf("bigquery front: keeping the deleted tables in %s: %v", s.path, err)
	}
}

func (s *droppedStore) add(tables []droppedTable, ds *droppedDataset) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.s.Tables = append(s.s.Tables, tables...)
	if ds != nil {
		s.s.Datasets = append(s.s.Datasets, *ds)
	}
	s.saveLocked()
}

// expire takes out what expired by now (milliseconds) and returns the
// copies to delete.
func (s *droppedStore) expire(now int64) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var copies []string
	tables := s.s.Tables[:0]
	for _, t := range s.s.Tables {
		if t.expires() < now {
			if t.Copy != "" {
				copies = append(copies, t.Copy)
			}
			continue
		}
		tables = append(tables, t)
	}
	s.s.Tables = tables
	datasets := s.s.Datasets[:0]
	for _, d := range s.s.Datasets {
		if d.expires() >= now {
			datasets = append(datasets, d)
		}
	}
	s.s.Datasets = datasets
	if len(copies) > 0 {
		s.saveLocked()
	}
	return copies
}

// table is the latest kept deletion of project.dataset.table that existed
// at at (milliseconds; the latest of all when at is negative), and whether
// there is one; deleted reports whether
// there is any deletion of it, at that time or not.
func (s *droppedStore) table(project, dataset, table string, at int64) (droppedTable, bool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var got droppedTable
	found, any := false, false
	for _, t := range s.s.Tables {
		if t.Project != project || t.Dataset != dataset || t.Table != table {
			continue
		}
		any = true
		if (at < 0 || t.Created <= at && at < t.Deleted) && (!found || t.Deleted > got.Deleted) {
			got, found = t, true
		}
	}
	return got, found, any
}

// dataset is the latest kept deletion of project.dataset, with the tables
// deleted with it, and takes them out of the store.
func (s *droppedStore) takeDataset(project, dataset string, deleted int64) (droppedDataset, []droppedTable, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	at := -1
	for i, d := range s.s.Datasets {
		if d.Project == project && d.Dataset == dataset && (deleted == 0 || d.Deleted == deleted) &&
			(at < 0 || d.Deleted > s.s.Datasets[at].Deleted) {
			at = i
		}
	}
	if at < 0 {
		return droppedDataset{}, nil, false
	}
	d := s.s.Datasets[at]
	s.s.Datasets = append(s.s.Datasets[:at], s.s.Datasets[at+1:]...)
	var with []droppedTable
	tables := s.s.Tables[:0]
	for _, t := range s.s.Tables {
		if t.WithDataset && t.Project == project && t.Dataset == dataset && t.Deleted == d.Deleted {
			with = append(with, t)
			continue
		}
		tables = append(tables, t)
	}
	s.s.Tables = tables
	s.saveLocked()
	return d, with, true
}

// nowMillis is the front's clock (streamingbuffer.go), in milliseconds.
func (f front) nowMillis() int64 { return f.buffers.clock().UnixMilli() }

// expireDropped deletes the copies of the kept deletions whose window has
// passed.
func (f front) expireDropped(r *http.Request) {
	if f.dropped == nil {
		return
	}
	for _, c := range f.dropped.expire(f.nowMillis()) {
		f.send(r, http.MethodDelete, tablePath(droppedDatasetID, c), nil)
	}
}

// timeTravelHours is the dataset's maxTimeTravelHours, 168 by default.
func (f front) timeTravelHours(r *http.Request, dataset string) (int64, json.RawMessage, bool) {
	st, got := f.get(r, "/datasets/"+url.PathEscape(dataset))
	if st != http.StatusOK {
		return 0, nil, false
	}
	var ds struct {
		Hours string `json:"maxTimeTravelHours"`
	}
	hours := int64(168)
	if json.Unmarshal(got, &ds) == nil {
		if h, err := strconv.ParseInt(ds.Hours, 10, 64); err == nil && h > 0 {
			hours = h
		}
	}
	return hours, got, true
}

// keepTable copies table of dataset before it is deleted (above), and
// returns what to keep, or false when the table is not one the front keeps
// (or is not there). Nothing is kept in the store until commit.
func (f front) keepTable(r *http.Request, dataset, table string, hours int64) (droppedTable, bool) {
	kept := f.keepTables(r, dataset, []string{table}, hours)
	if len(kept) == 0 {
		return droppedTable{}, false
	}
	return kept[0], true
}

// keepBatch is how many tables keepTables reads the history starts of in
// one query, and copies in one script (#2306): a query, and a CREATE TABLE
// most of all, costs the engine a request and a job of its own, and a
// dataset of 1,001 tables took 47 s to keep one table at a time.
const keepBatch = 100

// pendingCopy is a table keepTables copies, kept[at]: its copy holds the
// table's changes (or, for a snapshot, its rows).
type pendingCopy struct {
	at       int
	snapshot bool
	list     string // the table's columns
}

// keepTables is keepTable of each of tables, in their order, leaving out
// those not kept.
func (f front) keepTables(r *http.Request, dataset string, tables []string, hours int64) []droppedTable {
	project := projectOf(f.base)
	var kept []droppedTable
	var copies []pendingCopy
	var starts []int // kept[i] whose history start is read in a batch
	made := false
	for _, table := range tables {
		st, got := f.get(r, tablePath(dataset, table))
		if st != http.StatusOK {
			continue
		}
		var meta struct {
			Type         string `json:"type"`
			CreationTime string `json:"creationTime"`
			Schema       struct {
				Fields []field `json:"fields"`
			} `json:"schema"`
			Snapshot json.RawMessage `json:"snapshotDefinition"`
		}
		if json.Unmarshal(got, &meta) != nil {
			continue
		}
		created, _ := strconv.ParseInt(meta.CreationTime, 10, 64)
		d := droppedTable{Project: project, Dataset: dataset, Table: table, Resource: got, Created: created, Hours: hours,
			Extras: f.keepExtras(dataset, table, meta.CreationTime)}
		snapshot := len(meta.Snapshot) > 0 && string(meta.Snapshot) != "null"
		// The engine's clock, the front's (#1466): the emulator keeps
		// creationTime by the system's, behind once clock:advance moved
		// it. A table's is read with the others' (below).
		start := func() {
			if s, ok := f.historyStart(r, dataset, table); ok {
				d.Created = s / 1000
			}
		}
		switch strings.ToUpper(meta.Type) {
		case "VIEW":
			start()
			// The client's text of the view's query, not the engine's
			// (views.go), which names tables as the engine does.
			var res map[string]any
			if json.Unmarshal(got, &res) == nil {
				if v, ok := res["view"].(map[string]any); ok {
					if t, ok := f.views.get(viewKey(project, dataset, table)); ok && t.engine == v["query"] {
						v["query"] = t.client
						d.Resource, _ = json.Marshal(res)
					}
				}
			}
			kept = append(kept, d)
			continue
		case "MATERIALIZED_VIEW":
			start()
			d.Kind = "MATERIALIZED_VIEW"
			kept = append(kept, d)
			continue
		case "EXTERNAL":
			start()
			// Its definition alone (#1522, droppedkeep.go).
			d.Kind = "EXTERNAL"
			kept = append(kept, d)
			continue
		case "SNAPSHOT":
			snapshot = true
		case "", "TABLE":
		default:
			continue
		}
		if len(meta.Schema.Fields) == 0 {
			continue
		}
		if snapshot {
			start()
			d.Kind = "SNAPSHOT"
		} else {
			starts = append(starts, len(kept))
		}
		if !made {
			body, _ := json.Marshal(map[string]any{"datasetReference": map[string]string{"projectId": project, "datasetId": droppedDatasetID}})
			f.send(r, http.MethodPost, "/datasets", body) // made once; 409 after
			made = true
		}
		var cols []string
		for _, fl := range meta.Schema.Fields {
			if pseudoColumn(fl.Name) {
				continue
			}
			cols = append(cols, quotePath([]string{fl.Name}))
		}
		d.Copy = strings.Replace(scratchTable(), "_cloudburrow_replace_", "t_", 1)
		copies = append(copies, pendingCopy{at: len(kept), snapshot: snapshot, list: strings.Join(cols, ", ")})
		kept = append(kept, d)
	}
	for i := 0; i < len(starts); i += keepBatch {
		f.historyStarts(r, dataset, kept, starts[i:min(i+keepBatch, len(starts))])
	}
	gone := map[int]bool{}
	for i := 0; i < len(copies); i += keepBatch {
		f.copyKept(r, kept, copies[i:min(i+keepBatch, len(copies))], gone)
	}
	out := kept[:0]
	for i, d := range kept {
		if !gone[i] {
			out = append(out, d)
		}
	}
	return out
}

// historyStarts sets the Created of each kept[i] of at to the start of its
// table's history, as historyStart reads it, all in one query; when that
// fails (a table with no change table, made before googlesqlite patch
// 0036), one at a time.
func (f front) historyStarts(r *http.Request, dataset string, kept []droppedTable, at []int) {
	var parts []string
	for n, i := range at {
		parts = append(parts, fmt.Sprintf("SELECT %d AS i, googlesqlite_change_micros AS m FROM %s WHERE _CHANGE_TYPE = 'START'",
			n, quotePath([]string{kept[i].Project, dataset, kept[i].Table + changeTableSuffix})))
	}
	legacy := false
	body, err := json.Marshal(queryOptions{UseLegacySQL: &legacy, Query: "SELECT i, MIN(m) FROM (" + strings.Join(parts, " UNION ALL ") + ") GROUP BY i"})
	var res struct {
		Rows []struct {
			F []struct {
				V *string `json:"v"`
			} `json:"f"`
		} `json:"rows"`
	}
	if err == nil {
		if status, got := f.send(r, http.MethodPost, "/queries", body); status == http.StatusOK && json.Unmarshal(got, &res) == nil {
			for _, row := range res.Rows {
				if len(row.F) != 2 || row.F[0].V == nil || row.F[1].V == nil {
					continue
				}
				n, err1 := strconv.Atoi(*row.F[0].V)
				s, err2 := strconv.ParseInt(*row.F[1].V, 10, 64)
				if err1 == nil && err2 == nil && n >= 0 && n < len(at) {
					kept[at[n]].Created = s / 1000
				}
			}
			return
		}
	}
	for _, i := range at {
		if s, ok := f.historyStart(r, dataset, kept[i].Table); ok {
			kept[i].Created = s / 1000
		}
	}
}

// copyKept makes the copies of copies, the changes of each table that is
// not a snapshot in one script; when that fails, its copies go and each
// table is copied on its own: its changes, or, when it has no change
// table, its rows as they are (Final), or it is not kept (gone).
func (f front) copyKept(r *http.Request, kept []droppedTable, copies []pendingCopy, gone map[int]bool) {
	run := func(sql string) bool {
		legacy := false
		b, err := json.Marshal(queryOptions{UseLegacySQL: &legacy, Query: sql})
		if err != nil {
			return false
		}
		status, _ := f.send(r, http.MethodPost, "/queries", b)
		return status == http.StatusOK
	}
	dest := func(c pendingCopy) string {
		return quotePath([]string{kept[c.at].Project, droppedDatasetID, kept[c.at].Copy})
	}
	source := func(c pendingCopy, suffix string) string {
		return quotePath([]string{kept[c.at].Project, kept[c.at].Dataset, kept[c.at].Table + suffix})
	}
	changes := func(c pendingCopy) string {
		return fmt.Sprintf("CREATE TABLE %s AS SELECT %s, _CHANGE_TYPE AS _cloudburrow_change, googlesqlite_change_micros AS "+
			"_cloudburrow_micros, googlesqlite_change_rowid AS _cloudburrow_rowid, rowid AS _cloudburrow_order, "+
			"%s AS _cloudburrow_for_update FROM %s",
			dest(c), c.list, changeForUpdateColumn, source(c, changeTableSuffix))
	}
	rows := func(c pendingCopy) string {
		return fmt.Sprintf("CREATE TABLE %s AS SELECT %s, 'INSERT' AS _cloudburrow_change, 0 AS _cloudburrow_micros, "+
			"ROW_NUMBER() OVER () AS _cloudburrow_rowid, 0 AS _cloudburrow_order FROM %s",
			dest(c), c.list, source(c, ""))
	}
	var tables []pendingCopy
	for _, c := range copies {
		if !c.snapshot {
			tables = append(tables, c)
		}
	}
	batched := false
	if len(tables) > 1 {
		stmts := make([]string, len(tables))
		drops := make([]string, len(tables))
		for i, c := range tables {
			stmts[i] = changes(c)
			drops[i] = "DROP TABLE IF EXISTS " + dest(c)
		}
		if batched = run(strings.Join(stmts, ";\n")); batched {
			for _, c := range tables {
				kept[c.at].ForUpdate = true
			}
		} else {
			run(strings.Join(drops, ";\n")) // those the script made before it failed
		}
	}
	for _, c := range copies {
		switch {
		case c.snapshot:
		case batched:
			continue
		case run(changes(c)):
			kept[c.at].ForUpdate = true
			continue
		}
		kept[c.at].Final = true
		if !run(rows(c)) {
			gone[c.at] = true
		}
	}
}

// commitDropped keeps those of kept whose table is gone, and deletes the
// copies of the others.
func (f front) commitDropped(r *http.Request, kept []droppedTable, ds *droppedDataset) {
	var gone []droppedTable
	now := f.nowMillis()
	for _, t := range kept {
		if st, _ := f.get(r, tablePath(t.Dataset, t.Table)); st == http.StatusNotFound {
			t.Deleted = now
			gone = append(gone, t)
			continue
		}
		if t.Copy != "" {
			f.send(r, http.MethodDelete, tablePath(droppedDatasetID, t.Copy), nil)
		}
	}
	if ds != nil {
		ds.Deleted = now
		for i := range gone {
			gone[i].WithDataset = true
		}
	}
	if f.dropped != nil {
		f.dropped.add(gone, ds)
	}
}

// deleteTableKeeping serves tables.delete, keeping the table (above).
func (f front) deleteTableKeeping(w http.ResponseWriter, r *http.Request, dataset, table string) {
	f.expireDropped(r)
	hours, _, ok := f.timeTravelHours(r, dataset)
	t, kept := f.keepTable(r, dataset, table, hours)
	if !ok || !kept {
		f.next.ServeHTTP(w, r)
		return
	}
	sw := &statusWriter{ResponseWriter: w}
	f.next.ServeHTTP(sw, r)
	f.commitDropped(r, []droppedTable{t}, nil)
}

// keepDataset copies the tables of dataset before it is deleted, and
// returns them and what to keep of the dataset.
func (f front) keepDataset(r *http.Request, dataset string) ([]droppedTable, *droppedDataset) {
	hours, res, ok := f.timeTravelHours(r, dataset)
	if !ok {
		return nil, nil
	}
	d := &droppedDataset{Project: projectOf(f.base), Dataset: dataset, Resource: res, Hours: hours}
	f.keepRoutines(r, d) // #1483, droppedroutines.go
	var kept []droppedTable
	token := ""
	for {
		p := "/datasets/" + url.PathEscape(dataset) + "/tables?maxResults=1000"
		if token != "" {
			p += "&pageToken=" + url.QueryEscape(token)
		}
		st, got := f.get(r, p)
		var list struct {
			Tables []struct {
				TableReference tableRef `json:"tableReference"`
			} `json:"tables"`
			Next string `json:"nextPageToken"`
		}
		if st != http.StatusOK || json.Unmarshal(got, &list) != nil {
			break
		}
		ids := make([]string, len(list.Tables))
		for i, t := range list.Tables {
			ids[i] = t.TableReference.TableID
		}
		kept = append(kept, f.keepTables(r, dataset, ids, hours)...) // #2306: in batches
		if token = list.Next; token == "" {
			break
		}
	}
	return kept, d
}

// deleteDatasetKeeping serves datasets.delete, keeping the dataset and its
// tables (above).
func (f front) deleteDatasetKeeping(w http.ResponseWriter, r *http.Request, dataset string) {
	f.expireDropped(r)
	kept, d := f.keepDataset(r, dataset)
	if d == nil {
		f.next.ServeHTTP(w, r)
		return
	}
	sw := &statusWriter{ResponseWriter: w}
	f.next.ServeHTTP(sw, r)
	if sw.status/100 != 2 && sw.status != 0 {
		f.commitDropped(r, kept, nil) // the tables are still there: their copies go
		return
	}
	f.commitDropped(r, kept, d)
	f.dropRoutines(r, d) // #1483, droppedroutines.go
}

// droppedRead is the subquery of the rows of t as they were at at
// (microseconds since the epoch).
func droppedRead(t droppedTable, fields []field, at int64) string {
	var cols []string
	for _, fl := range fields {
		if pseudoColumn(fl.Name) {
			continue
		}
		cols = append(cols, quotePath([]string{fl.Name}))
	}
	list := strings.Join(cols, ", ")
	return fmt.Sprintf("(SELECT %s FROM (SELECT %s, _cloudburrow_change, ROW_NUMBER() OVER (PARTITION BY _cloudburrow_rowid "+
		"ORDER BY _cloudburrow_order DESC) AS _cloudburrow_last FROM %s WHERE _cloudburrow_change != 'START' AND "+
		"_cloudburrow_micros <= %d) WHERE _cloudburrow_last = 1 AND _cloudburrow_change NOT IN ('DELETE', '%s'))",
		list, list, quotePath([]string{t.Project, droppedDatasetID, t.Copy}), at, changeEnd)
}

// droppedStartsAfter reports whether the history kept of t starts after at
// (microseconds): a table kept as its rows were (Final), or one made
// before googlesqlite patch 0036 (a rebuild carries the history on, #1466).
func (f front) droppedStartsAfter(r *http.Request, t droppedTable, at int64) bool {
	if t.Kind == "SNAPSHOT" {
		return false // read-only: its rows are its past
	}
	if t.Final {
		return true
	}
	legacy := false
	body, _ := json.Marshal(queryOptions{UseLegacySQL: &legacy, Query: fmt.Sprintf(
		"SELECT COUNTIF(_cloudburrow_change = 'START' AND _cloudburrow_micros > %d) FROM %s", at,
		quotePath([]string{t.Project, droppedDatasetID, t.Copy}))})
	status, got := f.send(r, http.MethodPost, "/queries", body)
	var res struct {
		Rows []struct {
			F []struct {
				V *string `json:"v"`
			} `json:"f"`
		} `json:"rows"`
	}
	if status != http.StatusOK || json.Unmarshal(got, &res) != nil || len(res.Rows) != 1 || len(res.Rows[0].F) != 1 ||
		res.Rows[0].F[0].V == nil {
		return true
	}
	return *res.Rows[0].F[0].V != "0"
}

// droppedFields is the schema of the kept resource.
func droppedFields(t droppedTable) (json.RawMessage, []field) {
	var meta struct {
		Schema json.RawMessage `json:"schema"`
	}
	_ = json.Unmarshal(t.Resource, &meta)
	var s tableSchema
	_ = json.Unmarshal(meta.Schema, &s)
	return meta.Schema, s.Fields
}

// restoreTable writes t back as dataset.table, with its rows of when it
// was deleted, and returns why it could not, or "".
func (f front) restoreTable(r *http.Request, t droppedTable) string {
	var res map[string]any
	if json.Unmarshal(t.Resource, &res) != nil {
		return "could not read the table's resource"
	}
	for _, k := range []string{"etag", "id", "selfLink", "creationTime", "lastModifiedTime", "numBytes", "numLongTermBytes",
		"numRows", "numActiveLogicalBytes", "numLongTermLogicalBytes", "numTotalLogicalBytes", "numPhysicalBytes",
		"streamingBuffer", "location", "kind"} {
		delete(res, k)
	}
	res["tableReference"] = map[string]string{"projectId": t.Project, "datasetId": t.Dataset, "tableId": t.Table}
	if t.Kind == "MATERIALIZED_VIEW" {
		// Made again from its query, as tables.insert makes one
		// (materializedviews.go); its type is the front's.
		res["type"] = "MATERIALIZED_VIEW"
		delete(res, "view")
		raw, _ := json.Marshal(res)
		rec := newRecorder()
		f.insertMV(rec, r, t.Dataset, raw)
		if rec.status != 0 && rec.status != http.StatusOK {
			return errorMessage(rec.body.Bytes(), rec.status)
		}
		if st, got := f.get(r, tablePath(t.Dataset, t.Table)); st == http.StatusOK {
			f.restoreExtras(t.Dataset, t.Table, createdOf(got), t.Extras)
		}
		return ""
	}
	if t.Kind == "SNAPSHOT" {
		res["type"] = "TABLE" // the emulator's; a snapshotDefinition makes it one (snapshots.go)
	}
	status, got := f.createTable(r, t.Dataset, res)
	if status != http.StatusOK {
		return errorMessage(got, status)
	}
	created := createdOf(got)
	if t.Copy != "" {
		_, fields := droppedFields(t)
		src := copyTable{fields: fields, from: droppedRead(t, fields, 1<<62)}
		if msg := f.insertSelect(r, tableRef{DatasetID: t.Dataset, TableID: t.Table}, []copyTable{src}); msg != "" {
			f.send(r, http.MethodDelete, tablePath(t.Dataset, t.Table), nil)
			return msg
		}
		if msg := f.restoreHistory(r, t, fields); msg != "" {
			// The table is back with its rows; the copy is kept to its expiry.
			return historyKept(tableName(t.Project, tableRef{DatasetID: t.Dataset, TableID: t.Table}), msg)
		}
		f.send(r, http.MethodDelete, tablePath(droppedDatasetID, t.Copy), nil)
	}
	if created == "" {
		if st, got := f.get(r, tablePath(t.Dataset, t.Table)); st == http.StatusOK {
			created = createdOf(got)
		}
	}
	f.restoreExtras(t.Dataset, t.Table, created, t.Extras)
	return ""
}

// undeleteDataset restores the latest kept deletion of dataset (deleted,
// milliseconds, when not 0) and its tables, and returns the HTTP status,
// reason and message of why it could not.
func (f front) undeleteDataset(r *http.Request, dataset string, deleted int64) (int, string, string) {
	project := projectOf(f.base)
	f.expireDropped(r)
	if st, _ := f.get(r, "/datasets/"+url.PathEscape(dataset)); st == http.StatusOK {
		return http.StatusConflict, "duplicate", "Already Exists: Dataset " + project + ":" + dataset // UNVERIFIED wording; docs re-read 2026-10-17: https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/datasets/undelete
		// Docs re-read 2026-10-17, still unanswered: https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/datasets/undelete
	}
	if f.dropped == nil {
		return http.StatusNotFound, "notFound", "Not found: Dataset " + project + ":" + dataset
	}
	d, tables, ok := f.dropped.takeDataset(project, dataset, deleted)
	if !ok {
		// UNVERIFIED wording.
		// Docs re-read 2026-10-17, still unanswered: https://docs.cloud.google.com/bigquery/docs/reference/rest/v2/datasets/undelete
		return http.StatusNotFound, "notFound", "Not found: Dataset " + project + ":" + dataset +
			" was not deleted within its time travel window"
	}
	var res map[string]any
	_ = json.Unmarshal(d.Resource, &res)
	for _, k := range []string{"etag", "id", "selfLink", "creationTime", "lastModifiedTime", "kind"} {
		delete(res, k)
	}
	body, _ := json.Marshal(res)
	if st, got := f.send(r, http.MethodPost, "/datasets", body); st != http.StatusOK {
		f.dropped.add(tables, &d)
		return st, "backendError", errorMessage(got, st)
	}
	for _, t := range tables {
		if msg := f.restoreTable(r, t); msg != "" {
			return http.StatusInternalServerError, "backendError", "restoring " + tableName(project,
				tableRef{DatasetID: t.Dataset, TableID: t.Table}) + ": " + msg
		}
	}
	if msg := f.restoreRoutines(r, d); msg != "" { // #1483, droppedroutines.go
		return http.StatusInternalServerError, "backendError", "restoring " + msg
	}
	return 0, "", ""
}

// undeleteRoute is datasets.undelete.
var undeleteRoute = regexp.MustCompile(`^((?:/bigquery/v2)?/projects/[^/]+)/datasets/([^/:]+):undelete$`)

// serveUndelete serves datasets.undelete, and reports whether r is one.
func (f front) serveUndelete(w http.ResponseWriter, r *http.Request) bool {
	m := undeleteRoute.FindStringSubmatch(r.URL.EscapedPath())
	if m == nil || r.Method != http.MethodPost {
		return false
	}
	f.base = m[1]
	dataset, err := url.PathUnescape(m[2])
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid", "Invalid dataset ID")
		return true
	}
	var req struct {
		DeletionTime string `json:"deletionTime"`
	}
	if b, err := readBody(r); err == nil && len(b) > 0 {
		_ = json.Unmarshal(b, &req)
	}
	var deleted int64
	if req.DeletionTime != "" {
		t, err := time.Parse(time.RFC3339Nano, req.DeletionTime)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid", "Invalid value for deletionTime: "+req.DeletionTime)
			return true
		}
		deleted = t.UnixMilli()
	}
	if code, reason, msg := f.undeleteDataset(r, dataset, deleted); code != 0 {
		writeError(w, code, reason, msg)
		return true
	}
	st, got := f.get(r, "/datasets/"+url.PathEscape(dataset))
	writeRaw(w, st, got)
	return true
}

// keepingDrop runs drop, which deletes dataset.table, keeping the table
// (above) when drop succeeds: a materialized view's DROP and tables.delete
// (#1483, materializedviews.go).
func (f front) keepingDrop(r *http.Request, dataset, table string, drop func()) {
	f.expireDropped(r)
	hours, _, ok := f.timeTravelHours(r, dataset)
	var kept []droppedTable
	if ok {
		if t, ok := f.keepTable(r, dataset, table, hours); ok {
			kept = append(kept, t)
		}
	}
	drop()
	if len(kept) > 0 {
		f.commitDropped(r, kept, nil)
	}
}

// pseudoColumn reports whether name is an ingestion-time partitioned
// table's pseudo-column, which the change table does not have.
func pseudoColumn(name string) bool {
	n := strings.ToUpper(name)
	return n == "_PARTITIONTIME" || n == "_PARTITIONDATE"
}

// undropSchema carries out UNDROP SCHEMA [IF NOT EXISTS] name
// (https://cloud.google.com/bigquery/docs/reference/standard-sql/data-definition-language#undrop_schema_statement):
// "Undeletes a dataset within your time travel window"; "IF NOT EXISTS: If
// a dataset with the same name already exists, the statement has no
// effect". It reports whether q had one.
//
// A multi-statement query is carried out a statement at a time (#1548,
// runScript), so each UNDROP SCHEMA runs in its turn, alone, as BigQuery
// runs it, and so is a script with a TEMP table or function, in its
// session (#1562, tempsession.go). Only a script that cannot be run so (a
// TEMP script tempSessionScript does not read, or a transaction's) keeps
// #1483's way: each UNDROP SCHEMA carried out before the query runs, and
// sent to the engine as a statement that does nothing. That is BigQuery's
// order only when no other statement can see the dataset, so it is 501,
// nothing run, when another statement names the dataset (or the query's
// default dataset is it), when the script has control flow, or when an
// UNDROP SCHEMA after other statements would fail (BigQuery runs those
// first); one that fails as the first statement fails the query, as alone.
func (f front) undropSchema(w http.ResponseWriter, r *http.Request, q queryOptions, insert bool) bool {
	if !strings.Contains(strings.ToUpper(q.Query), "UNDROP") {
		return false
	}
	toks, ok := lex(q.Query)
	if !ok {
		return false
	}
	type undrop struct {
		ds          string
		ifNotExists bool
		n           int
		stmt        []token
	}
	project := projectOf(f.base)
	notBuilt := func(why string) bool {
		writeError(w, http.StatusNotImplemented, "notImplemented", "Not implemented here: UNDROP SCHEMA "+why+
			" (docs/compatibility.md). Nothing was run.")
		return true
	}
	var undrops []undrop
	var others [][]token
	flow := false
	n := 0
	for _, stmt := range splitStatements(toks) {
		if len(stmt) == 0 {
			continue
		}
		n++
		body, block, handler := stripControlFlow(stmt)
		if block != "" || handler || len(body) < len(stmt) || len(body) > 0 && (body[0].is("RETURN") || body[0].is("END") ||
			body[0].is("BREAK") || body[0].is("LEAVE") || body[0].is("CONTINUE") || body[0].is("ITERATE")) {
			flow = true
		}
		if len(body) < 3 || !body[0].is("UNDROP") || !body[1].is("SCHEMA") {
			others = append(others, stmt)
			continue
		}
		u := undrop{n: n, stmt: stmt}
		i := 2
		if i+2 < len(body) && body[i].is("IF") && body[i+1].is("NOT") && body[i+2].is("EXISTS") {
			i, u.ifNotExists = i+3, true
		}
		p, next := path(body, i)
		if len(p) == 0 || len(p) > 2 || next != len(body) || len(p) == 2 && p[0] != project {
			return notBuilt("of " + strings.Join(p, ".") + ": CloudBurrow undeletes a dataset of the instance's project, " +
				"named alone or with the project")
		}
		u.ds = p[len(p)-1]
		undrops = append(undrops, u)
	}
	if len(undrops) == 0 {
		return false
	}
	if n > 1 && !txnRequest(r) && !hasTemp(q.Query) {
		// #1548: the front carries out the script a statement at a time
		// (scriptflow.go), each statement in its turn through runQuery, so
		// each UNDROP SCHEMA is carried out here, alone, when BigQuery
		// would run it: after the statements before it, whatever control
		// flow or other statement names the dataset.
		f.runScript(w, r, q, insert)
		return true
	}
	if n > 1 && !txnRequest(r) && f.runTempScript(w, r, q, insert) {
		// #1562: a script with a TEMP table or function is carried out a
		// statement at a time too, in its session (tempsession.go).
		return true
	}
	if n > 1 {
		var def struct {
			DatasetID string `json:"datasetId"`
		}
		_ = json.Unmarshal(q.DefaultDataset, &def)
		seen := map[string]bool{}
		for _, u := range undrops {
			switch {
			case flow:
				return notBuilt("in a script with control flow, which BigQuery may run in another order or not at all")
			case seen[u.ds]:
				return notBuilt("of " + u.ds + " twice in one script")
			case namesDataset(others, u.ds) || def.DatasetID == u.ds:
				return notBuilt("of " + u.ds + " in a script whose other statements name the dataset (or use it as the " +
					"default dataset), which would see it before BigQuery undeletes it")
			}
			seen[u.ds] = true
			if u.n == 1 {
				continue
			}
			live, _ := f.get(r, "/datasets/"+url.PathEscape(u.ds))
			if live == http.StatusOK && !u.ifNotExists || live != http.StatusOK && (f.dropped == nil || !f.dropped.hasDataset(project, u.ds)) {
				return notBuilt("of " + u.ds + " after other statements of the script, which would fail. BigQuery runs " +
					"the statements before it and fails there")
			}
		}
	}
	for _, u := range undrops {
		if st, _ := f.get(r, "/datasets/"+url.PathEscape(u.ds)); st == http.StatusOK && u.ifNotExists {
			continue // nothing to do
		}
		if code, reason, msg := f.undeleteDataset(r, u.ds, 0); code != 0 {
			if code == http.StatusInternalServerError {
				reason = "backendError"
			}
			f.failBeforeRun(w, r, q, insert, "_cloudburrow", code, rowError{Reason: reason, Message: msg})
			return true
		}
	}
	noop := "DROP TABLE IF EXISTS " + quotePath([]string{"_cloudburrow", scratchTable()})
	if n == 1 {
		if !setQueryText(r, insert, noop) {
			writeError(w, http.StatusInternalServerError, "internalError", "cloudburrow: could not rewrite the query")
			return true
		}
		f.forward(w, r, jobText{query: q.Query})
		return true
	}
	var b strings.Builder
	last := 0
	for _, u := range undrops {
		b.WriteString(q.Query[last:u.stmt[0].pos])
		b.WriteString(noop)
		last = u.stmt[len(u.stmt)-1].end
	}
	b.WriteString(q.Query[last:])
	text := b.String()
	if !setQueryText(r, insert, text) {
		writeError(w, http.StatusInternalServerError, "internalError", "cloudburrow: could not rewrite the query")
		return true
	}
	q2 := q
	q2.Query = text
	rec := newRecorder()
	f.runQuery(rec, r, q2, insert)
	f.answer(w, rec, jobText{query: q.Query})
	return true
}

// hasDataset reports whether a deletion of project.dataset is kept.
func (s *droppedStore) hasDataset(project, dataset string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, d := range s.s.Datasets {
		if d.Project == project && d.Dataset == dataset {
			return true
		}
	}
	return false
}

// keptDropsKey marks a query whose dropped tables keepQueryDrops kept.
type keptDropsKey struct{}

// keepQueryDrops keeps each table a DROP TABLE statement of q drops
// (above): it copies them, runs the query, and keeps those that are gone
// after it. It reports whether it ran the query.
func (f front) keepQueryDrops(w http.ResponseWriter, r *http.Request, q queryOptions, insert bool) bool {
	if f.dropped == nil || r.Context().Value(keptDropsKey{}) != nil || !strings.Contains(strings.ToUpper(q.Query), "DROP") {
		return false
	}
	toks, ok := lex(q.Query)
	if !ok {
		return false
	}
	project := projectOf(f.base)
	seen := map[string]bool{}
	var kept []droppedTable
	expired := false
	for _, stmt := range splitStatements(toks) {
		body, _, _ := stripControlFlow(stmt)
		if len(body) < 3 || !body[0].is("DROP") || !body[1].is("TABLE") || body[2].is("FUNCTION") {
			continue
		}
		i := 2
		if i+1 < len(body) && body[i].is("IF") && body[i+1].is("EXISTS") {
			i += 2
		}
		p, _ := path(body, i)
		ds, table, ok := tableOf(q, p)
		if !ok || len(p) >= 3 && p[len(p)-3] != project || frontDataset(ds) || seen[ds+"."+table] {
			continue
		}
		seen[ds+"."+table] = true
		if !expired {
			f.expireDropped(r)
			expired = true
		}
		hours, _, ok := f.timeTravelHours(r, ds)
		if !ok {
			continue
		}
		if t, ok := f.keepTable(r, ds, table, hours); ok {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		return false
	}
	f.runQuery(w, r.WithContext(context.WithValue(r.Context(), keptDropsKey{}, true)), q, insert)
	f.commitDropped(r, kept, nil)
	return true
}

// copySourceAt is a copy job's source table@time
// (https://cloud.google.com/bigquery/docs/restore-deleted-tables: "bq cp
// mydataset.mytable@-3600000 mydataset.newtable", milliseconds since the
// epoch or, negative, before now): the table as it was then, read from its
// change history when it exists (timetravel.go) and from the kept copy of
// a deleted one when not. It returns the status, reason and message of a
// refusal.
//
// Table decorators (https://cloud.google.com/bigquery/docs/table-decorators,
// read 2026-10-16) "can be used whenever a table is read, such as when
// copying a table": "@0 is a special case that references the oldest data
// available for the table" (#1483: the start of its time travel window, or
// its creation when later), and a range decorator @t1-t2 references "table
// data added between" t1 and t2, t2 "optional and defaults to 'now'", both
// "within the last seven days" (copyRange). Times are the front's clock,
// which the engine's follows (#1466).
func (f front) copySourceAt(r *http.Request, s tableRef) (copyTable, int, string, string) {
	project := projectOf(f.base)
	id, dec, _ := strings.Cut(s.TableID, "@")
	ref := tableRef{ProjectID: s.ProjectID, DatasetID: s.DatasetID, TableID: id}
	name := tableName(project, ref)
	if m := rangeDecorator.FindStringSubmatch(dec); m != nil {
		return f.copyRange(r, ref, name, dec, m[1], m[2])
	}
	ms, err := strconv.ParseInt(dec, 10, 64)
	if err != nil {
		// UNVERIFIED wording.
		// Docs re-read 2026-10-17, still unanswered: https://docs.cloud.google.com/bigquery/docs/table-decorators
		return copyTable{}, http.StatusBadRequest, "invalid", "Invalid table decorator " + name + "@" + dec +
			": a time decorator is milliseconds since the epoch, or a negative offset from now"
	}
	now := f.nowMillis()
	at := ms
	if ms < 0 {
		at = now + ms
	}
	if live := f.copyTableMeta(r, ref); live.exists {
		var m partitionMeta
		if st, got := f.get(r, tablePath(ref.DatasetID, id)); st == http.StatusOK {
			_ = json.Unmarshal(got, &m)
		}
		oldest := f.oldestOf(r, ref.DatasetID, id, m, now)
		if ms == 0 {
			at = oldest
		}
		if at < oldest {
			return copyTable{}, http.StatusBadRequest, "invalid", timeTravelBefore(at, name, oldest)
		}
		past, code, msg := f.systemTime(r, queryOptions{}, ref.DatasetID, name, m, fmt.Sprintf("TIMESTAMP_MILLIS(%d)", at))
		switch {
		case code == http.StatusNotImplemented:
			return copyTable{}, code, "notImplemented", msg
		case code != 0:
			return copyTable{}, code, "invalid", msg
		case past == 0:
			return live, 0, "", ""
		}
		sub, code, msg := f.historySubquery(r, ref.DatasetID, id, m, name, past, "TRUE")
		if code != 0 {
			return copyTable{}, code, "notImplemented", msg
		}
		live.from = sub
		if m.ingestion() { // #1458: each row keeps its _PARTITIONTIME of then (timetravel.go)
			live.partitionTime = m.TimePartitioning
		}
		return live, 0, "", ""
	}
	if f.dropped == nil {
		return copyTable{ref: ref}, 0, "", ""
	}
	f.expireDropped(r)
	lookup := at
	if ms == 0 {
		lookup = -1
	}
	t, found, deleted := f.dropped.table(project, ref.DatasetID, id, lookup)
	earliest := now - t.Hours*int64(time.Hour/time.Millisecond)
	switch {
	case !found && deleted && ms != 0:
		if last, ok, _ := f.dropped.table(project, ref.DatasetID, id, -1); ok && at < last.Created {
			// Before it was made (#1595, timeTravelBefore).
			return copyTable{}, http.StatusBadRequest, "invalid", timeTravelBefore(at, name,
				max(now-last.Hours*int64(time.Hour/time.Millisecond), last.Created))
		}
		fallthrough
	case !found && deleted:
		// UNVERIFIED wording.
		// Docs re-read 2026-10-17, still unanswered: https://docs.cloud.google.com/bigquery/docs/restore-deleted-tables
		return copyTable{}, http.StatusBadRequest, "invalid", fmt.Sprintf("Invalid snapshot time %d for table %s@%d: "+
			"the table did not exist at that time", at, name, at)
	case !found:
		return copyTable{ref: ref}, 0, "", ""
	}
	if ms == 0 {
		at = max(earliest, t.Created)
	}
	if oldest := max(earliest, t.Created); at < oldest {
		return copyTable{}, http.StatusBadRequest, "invalid", timeTravelBefore(at, name, oldest)
	}
	if t.Copy == "" {
		kind := "VIEW"
		if t.Kind == "EXTERNAL" { // #1522: a copy job refuses it, as of a live one
			kind = "EXTERNAL"
		}
		return copyTable{ref: ref, exists: true, kind: kind}, 0, "", ""
	}
	if f.droppedStartsAfter(r, t, at*1000+999) {
		return copyTable{}, http.StatusNotImplemented, "notImplemented", "Not implemented here: a copy job of " + name + "@" +
			dec + ". The history CloudBurrow kept of the deleted table starts after that time: a table made before " +
			"CloudBurrow kept row identities is kept as it was when deleted (docs/compatibility.md). Nothing was copied."
	}
	schema, fields := droppedFields(t)
	return copyTable{ref: ref, exists: true, kind: "TABLE", schema: schema, fields: fields,
		from: droppedRead(t, fields, at*1000+999)}, 0, "", ""
}

// timeTravelBefore is the message of a copy of name@at from before oldest,
// the start of its time travel window or its creation, as
// restore-deleted-tables gives bq cp's: "Invalid time travel timestamp
// 1744343690000 for table PROJECT_ID:DATASET_ID.TABLE_ID@1744343690000.
// Cannot read before 1744843691075" (read 2026-10-17; #1595). A query's
// FOR SYSTEM_TIME AS OF keeps time travel's "Invalid snapshot time".
func timeTravelBefore(at int64, name string, oldest int64) string {
	return fmt.Sprintf("Invalid time travel timestamp %d for table %s@%d. Cannot read before %d", at, name, at, oldest)
}

// rangeDecorator is @t1-t2 or @t1- (above).
var rangeDecorator = regexp.MustCompile(`^(-?[0-9]+)-(-?[0-9]+)?$`)

// oldestOf is the oldest time (milliseconds) of dataset.table, with m, a
// read can ask for: the start of its time travel window, or its history's
// start (its creation by the engine's clock) when later.
func (f front) oldestOf(r *http.Request, dataset, table string, m partitionMeta, now int64) int64 {
	hours, _, _ := f.timeTravelHours(r, dataset)
	if hours == 0 {
		hours = 168
	}
	// A second after the window's start: systemTime reads now again,
	// a little later.
	oldest := now - hours*int64(time.Hour/time.Millisecond) + 1000
	if start, ok := f.historyStart(r, dataset, table); ok && start/1000 > oldest {
		oldest = (start + 999) / 1000
	} else if c, err := strconv.ParseInt(m.Created, 10, 64); !ok && err == nil && c > oldest {
		oldest = c
	}
	return oldest
}

// copyRange is a copy job's source table@t1-t2 (above): the rows inserted
// between t1 and t2, of the table's change history or of the kept copy of
// a deleted one. An UPDATE's new values are no data added; a rebuild's
// copied rows (CARRY, #1466) are none either.
func (f front) copyRange(r *http.Request, ref tableRef, name, dec, from, to string) (copyTable, int, string, string) {
	project := projectOf(f.base)
	notBuilt := func(why string) (copyTable, int, string, string) {
		return copyTable{}, http.StatusNotImplemented, "notImplemented", "Not implemented here: a copy job of " + name + "@" +
			dec + ": " + why + " (docs/compatibility.md). Nothing was copied."
	}
	now := f.nowMillis()
	abs := func(v string) int64 {
		n, _ := strconv.ParseInt(v, 10, 64)
		if n < 0 || v == "-0" {
			return now + n
		}
		return n
	}
	t1, t2 := abs(from), now
	if to != "" {
		t2 = abs(to)
	}
	switch {
	case t2 > now || t1 > now:
		return notBuilt("a range decorator ending after now, which BigQuery's documentation does not describe")
	case t1 > t2:
		return notBuilt("a range decorator whose start is after its end, which BigQuery's documentation does not describe")
	}
	// "Both values must be within the last seven days."
	if earliest := now - 7*24*int64(time.Hour/time.Millisecond); t1 < earliest {
		// UNVERIFIED wording, as the time decorator's.
		// Docs re-read 2026-10-17, still unanswered: https://docs.cloud.google.com/bigquery/docs/table-decorators
		return copyTable{}, http.StatusBadRequest, "invalid", fmt.Sprintf("Invalid range decorator %s@%s. "+
			"Cannot read before %d", name, dec, earliest)
	}
	lo, hi := t1*1000, t2*1000+999
	if live := f.copyTableMeta(r, ref); live.exists {
		var m partitionMeta
		if st, got := f.get(r, tablePath(ref.DatasetID, ref.TableID)); st == http.StatusOK {
			_ = json.Unmarshal(got, &m)
		}
		if live.kind != "TABLE" && live.kind != "" {
			return notBuilt("a range decorator of a " + live.kind)
		}
		if m.ingestion() {
			return notBuilt("the history CloudBurrow keeps of an ingestion-time partitioned table has no _PARTITIONTIME")
		}
		if !f.hasHistory(r, ref.DatasetID, ref.TableID) {
			return notBuilt("CloudBurrow keeps no history of the table")
		}
		list := fieldColumns(m.Schema.Fields)
		live.from = fmt.Sprintf("(SELECT %s FROM %s WHERE _CHANGE_TYPE = 'INSERT' AND googlesqlite_change_micros BETWEEN %d AND %d)",
			list, quotePath([]string{project, ref.DatasetID, ref.TableID + changeTableSuffix}), lo, hi)
		return live, 0, "", ""
	}
	if f.dropped == nil {
		return copyTable{ref: ref}, 0, "", ""
	}
	f.expireDropped(r)
	t, found, _ := f.dropped.table(project, ref.DatasetID, ref.TableID, -1)
	switch {
	case !found:
		return copyTable{ref: ref}, 0, "", ""
	case t.Copy == "":
		return notBuilt("a range decorator of a view")
	case t.Final:
		return notBuilt("the deleted table was kept as it was when deleted, without the times its rows were added")
	}
	schema, fields := droppedFields(t)
	return copyTable{ref: ref, exists: true, kind: "TABLE", schema: schema, fields: fields,
		from: fmt.Sprintf("(SELECT %s FROM %s WHERE _cloudburrow_change = 'INSERT' AND _cloudburrow_micros BETWEEN %d AND %d)",
			fieldColumns(fields), quotePath([]string{t.Project, droppedDatasetID, t.Copy}), lo, hi)}, 0, "", ""
}

// fieldColumns is the quoted names of fields, but the pseudo-columns.
func fieldColumns(fields []field) string {
	var cols []string
	for _, fl := range fields {
		if !pseudoColumn(fl.Name) {
			cols = append(cols, quotePath([]string{fl.Name}))
		}
	}
	return strings.Join(cols, ", ")
}
