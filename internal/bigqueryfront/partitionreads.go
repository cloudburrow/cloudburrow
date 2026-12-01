package bigqueryfront

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Reads of a partitioned table: the _PARTITIONTIME and _PARTITIONDATE
// pseudo-columns (#1277), partition decorators (#1273) and FOR SYSTEM_TIME
// AS OF (#1276).
//
// Measured against the pinned image through the front (2026-10-15): the
// engine (googlesqlite v0.3.1, analyzer.go's applyIngestionPartitionRewrite)
// writes every bare _PARTITIONTIME as CURRENT_TIMESTAMP() and _PARTITIONDATE
// as CURRENT_DATE(), on any table, where BigQuery has them only on an
// ingestion-time partitioned table and fails "Unrecognized name" on any other
// (https://cloud.google.com/bigquery/docs/querying-partitioned-tables).
// CloudBurrow's engine patches (googlesqlite 0028, bigquery-emulator 0015)
// keep each row's ingestion time, truncated to the table's unit, as the
// pseudo-columns of an ingestion-time partitioned table (_PARTITIONDATE by
// day only), which SELECT * leaves out; the front fails a query of them
// on any other table as BigQuery does, with the name's position.
//
// `p.d.t$20240101` failed 400 "Table not found". BigQuery reads one
// partition so (https://cloud.google.com/bigquery/docs/managing-partitioned-table-data):
// YYYYMMDD, YYYYMMDDHH, YYYYMM or YYYY by the table's time-unit, the start
// of an integer range, __NULL__ and __UNPARTITIONED__. The front writes a
// query's read of a decorated name of a column-partitioned table as a
// subquery of the partition's rows, and deletes a partition
// (tables.delete of the decorated name) with a DELETE of its rows. A
// decorator on a table that is not partitioned is refused 400 (wording
// UNVERIFIED). tabledata.list and tables.get of a partition, and query,
// Docs re-read 2026-10-17, still unanswered: https://docs.cloud.google.com/bigquery/docs/managing-partitioned-table-data
// load and copy jobs into one, are in partitionwrites.go. A partition of
// an ingestion-time partitioned table is its rows whose _PARTITIONTIME is
// the partition's start ($__UNPARTITIONED__: NULL; $__NULL__ is refused,
// as such a table has none).
//
// FOR SYSTEM_TIME AS OF failed 400 "FOR SYSTEM_TIME AS OF is not
// supported", the emulator keeps no history. The front reads the time
// first: a time before the table's time travel window (its creation, or
// the dataset's maxTimeTravelHours, 168 by default, before now) fails as
// BigQuery documents it (https://cloud.google.com/bigquery/docs/time-travel),
// a time at the engine's now reads the table as it is, a time in the
// future is 501, and a past time in the window reads the table's history
// (timetravel.go, #1460).

// tableRead is one read of a table in a FROM clause of a query.
type tableRead struct {
	stmt                      []token
	at, next                  int // the path's tokens, stmt[at:next]
	dataset, table, decorator string
}

// tableReads returns the reads of the project's tables in sql's FROM
// clauses, and its statements' tokens.
func tableReads(sql, project, defaultDataset string) (reads []tableRead, stmts [][]token, ok bool) {
	toks, ok := lex(sql)
	if !ok {
		return nil, nil, false
	}
	for _, stmt := range splitStatements(toks) {
		body, _, _ := stripControlFlow(stmt)
		stmts = append(stmts, body)
		sources, _ := sourcePositions(body)
		for j := range body {
			if !sources[j] || body[j].kind != tokWord && body[j].kind != tokQuoted ||
				body[j].kind == tokWord && reservedWords[strings.ToUpper(body[j].text)] {
				continue
			}
			parts, next := path(body, j)
			if next <= j || next < len(body) && body[next].punct("(") {
				continue
			}
			if len(parts) == 1 && defaultDataset != "" {
				parts = []string{defaultDataset, parts[0]}
			}
			dataset, table, named := resolve(parts, project)
			if !named {
				continue
			}
			tr := tableRead{stmt: body, at: j, next: next, dataset: dataset, table: table}
			if i := strings.Index(table, "$"); i > 0 && !strings.HasSuffix(table, changeTableSuffix) { // #1418, changehistory.go
				tr.table, tr.decorator = table[:i], table[i+1:]
			}
			reads = append(reads, tr)
		}
	}
	return reads, stmts, true
}

// partitionMeta is what a read of a partitioned table needs of its
// tables.get.
type partitionMeta struct {
	Created          string `json:"creationTime"`
	NumRows          string `json:"numRows"`
	TimePartitioning *struct {
		Type  string `json:"type"`
		Field string `json:"field"`
	} `json:"timePartitioning"`
	RangePartitioning *struct {
		Field string `json:"field"`
		Range struct {
			Start    string `json:"start"`
			End      string `json:"end"`
			Interval string `json:"interval"`
		} `json:"range"`
	} `json:"rangePartitioning"`
	Schema tableSchema `json:"schema"`
	// buffered is whether the table, partitioned by a column, has rows in
	// its streaming buffer (#1273, streamingbuffer.go).
	buffered bool
}

func (m partitionMeta) ingestion() bool {
	return m.TimePartitioning != nil && m.TimePartitioning.Field == ""
}

func (f front) partitionMetaOf(r *http.Request, dataset, table string) (partitionMeta, bool) {
	status, got := f.get(r, tablePath(dataset, table))
	var m partitionMeta
	if status != http.StatusOK || json.Unmarshal(got, &m) != nil {
		return m, false
	}
	if win, ok := f.buffers.window(projectOf(f.base), dataset, table); ok && win.Column && !m.ingestion() {
		m.buffered = true
	}
	return m, true
}

// lineCol is BigQuery's [line:column] of byte offset pos of sql.
func lineCol(sql string, pos int) string {
	line, col := 1, 1
	for i := 0; i < pos && i < len(sql); i++ {
		if sql[i] == '\n' {
			line, col = line+1, 1
		} else {
			col++
		}
	}
	return fmt.Sprintf("[%d:%d]", line, col)
}

// partitionReads answers q, or rewrites it and runs it, when it reads a
// pseudo-column, a partition decorator or FOR SYSTEM_TIME AS OF (above);
// false when it reads none and is left to the rest of runQuery.
func (f front) partitionReads(w http.ResponseWriter, r *http.Request, q queryOptions, insert bool) bool {
	if !strings.Contains(strings.ToUpper(q.Query), "_PARTITION") && !strings.Contains(q.Query, "$") &&
		!strings.Contains(strings.ToUpper(q.Query), "SYSTEM_TIME") {
		return false
	}
	project := projectOf(f.base)
	reads, stmts, ok := tableReads(q.Query, project, defaultDatasetOf(q))
	if !ok {
		return false
	}
	metas := map[string]partitionMeta{}
	meta := func(tr tableRead) (partitionMeta, bool) {
		k := tr.dataset + "\x00" + tr.table
		if m, ok := metas[k]; ok {
			return m, true
		}
		m, ok := f.partitionMetaOf(r, tr.dataset, tr.table)
		if ok {
			metas[k] = m
		}
		return m, ok
	}

	// _PARTITIONTIME and _PARTITIONDATE (#1277).
	for _, stmt := range stmts {
		if len(stmt) == 0 || stmt[0].is("CREATE") || stmt[0].is("ALTER") {
			continue // PARTITION BY _PARTITIONDATE is partitionddl.go's
		}
		var pseudo *token
		for i := range stmt {
			if stmt[i].is("_PARTITIONTIME") || stmt[i].is("_PARTITIONDATE") {
				pseudo = &stmt[i]
				break
			}
		}
		if pseudo == nil {
			continue
		}
		// _PARTITIONDATE is a day-partitioned table's only.
		found, ingestion := false, false
		for _, tr := range reads {
			if len(tr.stmt) == 0 || &tr.stmt[0] != &stmt[0] {
				continue
			}
			m, ok := meta(tr)
			if !ok {
				continue
			}
			found = true
			if m.ingestion() && (pseudo.is("_PARTITIONTIME") || m.ingestionUnit() == "DAY") {
				ingestion = true
			}
		}
		switch {
		case !found:
		case !ingestion:
			writeError(w, http.StatusBadRequest, "invalidQuery", "Unrecognized name: "+strings.ToUpper(pseudo.text)+
				" at "+lineCol(q.Query, pseudo.pos))
			return true
		}
	}

	type edit struct {
		pos, end int
		text     string
	}
	var edits []edit
	// The scratch tables of past rows historyRead fills (timetravel.go),
	// deleted once the query is answered.
	var scratches []string
	defer func() {
		for _, id := range scratches {
			f.send(r, http.MethodDelete, tablePath(resultsDataset, id), nil)
		}
	}()
	// The spans of q.Query whose parameters the rewritten query no longer
	// names.
	var dropped [][2]int
	for _, tr := range reads {
		ref := fmt.Sprintf("%s:%s.%s", project, tr.dataset, tr.table)
		// FOR SYSTEM_TIME AS OF (#1276).
		k := tr.next
		if k < len(tr.stmt) && tr.stmt[k].is("AS") {
			k += 2
		} else if k < len(tr.stmt) && tr.stmt[k].kind == tokWord && !reservedWords[strings.ToUpper(tr.stmt[k].text)] && !tr.stmt[k].is("FOR") {
			k++
		}
		if k+3 < len(tr.stmt) && tr.stmt[k].is("FOR") && tr.stmt[k+1].is("SYSTEM_TIME") && tr.stmt[k+2].is("AS") && tr.stmt[k+3].is("OF") {
			end := systemTimeEnd(tr.stmt, k+4)
			if end <= k+4 {
				return false // the engine's own error
			}
			expr := q.Query[tr.stmt[k+4].pos:tr.stmt[end-1].end]
			m, ok := meta(tr)
			if !ok {
				return false // not found: the engine's own error
			}
			// The time's own statement carries only the parameters expr
			// names.
			at := q
			from, to := tr.stmt[k+4].pos, tr.stmt[end-1].end
			at.QueryParameters = paramsWhere(q, func(pos int) bool { return pos >= from && pos < to })
			past, code, msg := f.systemTime(r, at, tr.dataset, ref, m, expr)
			if code == 0 && past != 0 {
				var text string
				held := len(scratches)
				if text, code, msg = f.historyRead(r, tr, m, ref, past, expr, &scratches); code == 0 {
					edits = append(edits, edit{tr.stmt[tr.at].pos, tr.stmt[tr.next-1].end, text})
				}
				if len(scratches) > held {
					// Read from a scratch table: the query no longer names
					// expr's parameters (#1458).
					dropped = append(dropped, [2]int{from, to})
				}
			}
			if code != 0 {
				reason := reasonOf(code, "invalidQuery")
				writeError(w, code, reason, msg)
				return true
			}
			edits = append(edits, edit{tr.stmt[k].pos, tr.stmt[end-1].end, ""})
			if past != 0 {
				continue // historyRead read the decorator too (#1458)
			}
		}
		// table$partition (#1273).
		if tr.decorator == "" {
			continue
		}
		m, ok := meta(tr)
		if !ok {
			return false
		}
		filter, code, msg := partitionFilter(m, tr.decorator, ref+"$"+tr.decorator)
		if code != 0 {
			reason := reasonOf(code, "invalid")
			writeError(w, code, reason, msg)
			return true
		}
		text := "(SELECT * FROM " + quotePath([]string{project, tr.dataset, tr.table}) + " WHERE " + filter + ")"
		if n := tr.next; n >= len(tr.stmt) || !tr.stmt[n].is("AS") && (tr.stmt[n].kind != tokWord && tr.stmt[n].kind != tokQuoted ||
			tr.stmt[n].kind == tokWord && reservedWords[strings.ToUpper(tr.stmt[n].text)] || tr.stmt[n].is("FOR")) {
			text += " AS " + quotePath([]string{tr.table})
		}
		edits = append(edits, edit{tr.stmt[tr.at].pos, tr.stmt[tr.next-1].end, text})
	}
	if len(edits) == 0 {
		return false
	}
	var b strings.Builder
	last := 0
	for _, e := range sortByPos(edits, func(e edit) int { return e.pos }) {
		b.WriteString(q.Query[last:e.pos])
		b.WriteString(e.text)
		last = e.end
	}
	b.WriteString(q.Query[last:])
	sql := b.String()
	if !setQueryText(r, insert, sql) {
		writeError(w, http.StatusInternalServerError, "internalError", "cloudburrow: could not rewrite the query")
		return true
	}
	client := jobText{query: q.Query}
	if len(q.QueryParameters) == 0 {
		dropped = nil
	}
	if len(dropped) > 0 {
		client.params, client.paramMode, client.paramsSet = q.QueryParameters, q.ParameterMode, true
		q.QueryParameters = paramsWhere(q, func(pos int) bool {
			for _, d := range dropped {
				if pos >= d[0] && pos < d[1] {
					return false
				}
			}
			return true
		})
	}
	q.Query = sql
	if len(dropped) > 0 && !setQueryParameters(r, insert, q) {
		writeError(w, http.StatusInternalServerError, "internalError", "cloudburrow: could not rewrite the query")
		return true
	}
	rec := newRecorder()
	f.runQuery(rec, r, q, insert)
	f.clientText(w, rec, client)
	return true
}

// sortByPos orders edits by position (insertion sort: a query has few).
func sortByPos[E any](edits []E, pos func(E) int) []E {
	for i := 1; i < len(edits); i++ {
		for j := i; j > 0 && pos(edits[j]) < pos(edits[j-1]); j-- {
			edits[j], edits[j-1] = edits[j-1], edits[j]
		}
	}
	return edits
}

// systemTimeEnd returns the index of the token after the timestamp
// expression of FOR SYSTEM_TIME AS OF that starts at i.
func systemTimeEnd(stmt []token, i int) int {
	depth := 0
	for ; i < len(stmt); i++ {
		t := stmt[i]
		switch {
		case t.punct("(") || t.punct("["):
			depth++
		case t.punct(")") || t.punct("]"):
			if depth == 0 {
				return i
			}
			depth--
		case depth > 0:
		case t.punct(",") || t.punct(";"):
			return i
		case t.kind == tokWord && (t.is("AS") || t.is("WHERE") || t.is("JOIN") || t.is("INNER") || t.is("LEFT") || t.is("RIGHT") ||
			t.is("FULL") || t.is("CROSS") || t.is("GROUP") || t.is("ORDER") || t.is("LIMIT") || t.is("UNION") ||
			t.is("INTERSECT") || t.is("EXCEPT") || t.is("ON") || t.is("USING") || t.is("QUALIFY") || t.is("HAVING") ||
			t.is("WINDOW") || t.is("TABLESAMPLE") || t.is("WHEN")):
			return i
		}
	}
	return i
}

// systemTime checks a read of the table ref (of dataset, with m) AS OF
// expr: 0 when it reads the table as it is, else the status and message
// it fails with (above).
//
// past is not 0 when the time is a past one inside the window: the time,
// in microseconds since the epoch, to read the table's history at
// (timetravel.go).
func (f front) systemTime(r *http.Request, q queryOptions, dataset, ref string, m partitionMeta, expr string) (past int64, code int, msg string) {
	legacy := false
	body, err := json.Marshal(queryOptions{Query: "SELECT UNIX_MICROS(" + expr + "), UNIX_MICROS(CURRENT_TIMESTAMP())",
		UseLegacySQL: &legacy, DefaultDataset: q.DefaultDataset, ParameterMode: q.ParameterMode, QueryParameters: q.QueryParameters})
	if err != nil {
		return 0, http.StatusInternalServerError, err.Error()
	}
	status, got := f.send(r, http.MethodPost, "/queries", body)
	if status != http.StatusOK {
		return 0, http.StatusBadRequest, errorMessage(got, status)
	}
	var res struct {
		Rows []struct {
			F []struct {
				V *string `json:"v"`
			} `json:"f"`
		} `json:"rows"`
	}
	if json.Unmarshal(got, &res) != nil || len(res.Rows) != 1 || len(res.Rows[0].F) != 2 || res.Rows[0].F[1].V == nil {
		return 0, http.StatusInternalServerError, "cloudburrow: could not read the time of FOR SYSTEM_TIME AS OF"
	}
	if res.Rows[0].F[0].V == nil {
		return 0, http.StatusBadRequest, "FOR SYSTEM_TIME AS OF expression must not be NULL" // UNVERIFIED wording; docs re-read 2026-10-17: https://docs.cloud.google.com/bigquery/docs/access-historical-data
	}
	ts, err1 := strconv.ParseInt(*res.Rows[0].F[0].V, 10, 64)
	now, err2 := strconv.ParseInt(*res.Rows[0].F[1].V, 10, 64)
	if err1 != nil || err2 != nil {
		return 0, http.StatusInternalServerError, "cloudburrow: could not read the time of FOR SYSTEM_TIME AS OF"
	}
	hours := int64(168)
	if st, got := f.get(r, "/datasets/"+url.PathEscape(dataset)); st == http.StatusOK {
		var ds struct {
			Hours string `json:"maxTimeTravelHours"`
		}
		if json.Unmarshal(got, &ds) == nil {
			if h, err := strconv.ParseInt(ds.Hours, 10, 64); err == nil && h > 0 {
				hours = h
			}
		}
	}
	// The engine evaluates each CURRENT_TIMESTAMP() of a query on its own,
	// so the time is now when the expression is CURRENT_TIMESTAMP() itself.
	compact := strings.ToUpper(strings.Join(strings.Fields(expr), ""))
	current := compact == "CURRENT_TIMESTAMP()" || compact == "CURRENT_TIMESTAMP" || ts == now
	tsMs, nowMs := ts/1000, now/1000
	earliest := nowMs - hours*int64(time.Hour/time.Millisecond)
	c, err := strconv.ParseInt(m.Created, 10, 64) // milliseconds (#1310)
	// The table's history starts when it was made, by the engine's clock,
	// which follows the front's (#1466; the emulator keeps creationTime by
	// the system's), and a table made again by CREATE OR REPLACE TABLE
	// keeps the start of the one it replaced: "the data that is replaced
	// or removed can be recovered through the time travel window".
	if start, ok := f.historyStart(r, dataset, ref[strings.LastIndex(ref, ".")+1:]); ok {
		c, err = start/1000, nil
	}
	if err == nil && c > earliest {
		earliest = c
	}
	switch {
	case tsMs < earliest:
		// As https://cloud.google.com/bigquery/docs/time-travel documents it.
		return 0, http.StatusBadRequest, fmt.Sprintf("Invalid snapshot time %d for table %s@%d. Cannot read before %d",
			tsMs, ref, tsMs, earliest)
	case current:
		return 0, 0, ""
	case ts > now:
		return 0, http.StatusNotImplemented, "Not implemented here: FOR SYSTEM_TIME AS OF a time in the future. " +
			"CloudBurrow does not know how BigQuery answers it (docs/compatibility.md). Nothing was run."
	}
	return ts, 0, ""
}

// partitionFilter returns the condition the rows of partition dec of a
// table with m hold, or the status and message of why the decorator is
// refused (above). name is the decorated table's name, for the message.
func partitionFilter(m partitionMeta, dec, name string) (string, int, string) {
	filter, code, msg := partitionRows(m, dec, name)
	if code != 0 || !m.buffered {
		return filter, code, msg
	}
	// A table partitioned by a column holds its streaming buffer's rows
	// in __UNPARTITIONED__, or (by day, near today) in their partition
	// (#1273, streamingbuffer.go).
	if dec == "__UNPARTITIONED__" {
		return "(" + filter + " OR IFNULL(" + bufferedRows + ", FALSE))", 0, ""
	}
	return "(" + filter + " AND NOT IFNULL(" + bufferedRows + ", FALSE))", 0, ""
}

// partitionWriteFilters returns, for a write into partition dec of a table
// with m whose decorator partitionFilter took, the condition each row
// written must hold (the partition's by its column, which a row not yet in
// the table has no streaming buffer mark of) and the condition of the rows
// a WRITE_TRUNCATE replaces: the partition's, but those of its streaming
// buffer, as BigQuery documents that "the streaming buffer is retained
// when you perform a load, query, or copy job that overwrites a partition
// by setting the writeDisposition property to WRITE_TRUNCATE"
// (https://docs.cloud.google.com/bigquery/docs/streaming-data-into-bigquery,
// read 2026-11-29; #1458). An ingestion-time partitioned table's buffered
// rows have _PARTITIONTIME NULL, in no partition but __UNPARTITIONED__,
// whose writes are refused (partitionwrites.go).
func partitionWriteFilters(m partitionMeta, dec, name string) (rows, replaced string) {
	rows, _, _ = partitionRows(m, dec, name)
	if !m.buffered {
		return rows, rows
	}
	return rows, "(" + rows + " AND " + bufferedRows + " IS NULL)"
}

// partitionRows is partitionFilter without the streaming buffer.
func partitionRows(m partitionMeta, dec, name string) (string, int, string) {
	typeOf := func(field string) string {
		for _, fl := range m.Schema.Fields {
			if strings.EqualFold(fl.Name, field) {
				return strings.ToUpper(fl.Type)
			}
		}
		return ""
	}
	switch {
	case m.RangePartitioning != nil:
		rp := m.RangePartitioning
		col := quoteName(rp.Field)
		if rp.Range.Start == "" {
			rp.Range.Start = "0" // the emulator drops a start of 0 (partitionddl.go)
		}
		start, e1 := strconv.ParseInt(rp.Range.Start, 10, 64)
		end, e2 := strconv.ParseInt(rp.Range.End, 10, 64)
		step, e3 := strconv.ParseInt(rp.Range.Interval, 10, 64)
		if e1 != nil || e2 != nil || e3 != nil || step <= 0 {
			return "", http.StatusInternalServerError, "cloudburrow: could not read the table's range partitioning"
		}
		switch dec {
		case "__NULL__":
			return col + " IS NULL", 0, ""
		case "__UNPARTITIONED__":
			return fmt.Sprintf("(%s < %d OR %s >= %d)", col, start, col, end), 0, ""
		}
		v, err := strconv.ParseInt(dec, 10, 64)
		if err != nil || v < start || v >= end || (v-start)%step != 0 {
			return "", http.StatusBadRequest, "Invalid partition decorator " + name // UNVERIFIED wording; docs re-read 2026-10-17: https://docs.cloud.google.com/bigquery/docs/managing-partitioned-table-data
			// Docs re-read 2026-10-17, still unanswered: https://docs.cloud.google.com/bigquery/docs/managing-partitioned-table-data
		}
		hi := v + step
		if hi > end {
			hi = end
		}
		return fmt.Sprintf("(%s >= %d AND %s < %d)", col, v, col, hi), 0, ""
	case m.TimePartitioning == nil:
		return "", http.StatusBadRequest, "Cannot read partition information from a table that is not partitioned: " + name // UNVERIFIED wording; docs re-read 2026-10-17: https://docs.cloud.google.com/bigquery/docs/managing-partitioned-table-data
		// Docs re-read 2026-10-17, still unanswered: https://docs.cloud.google.com/bigquery/docs/managing-partitioned-table-data
	case m.ingestion():
		// The engine keeps each row's _PARTITIONTIME, the start of its
		// partition (#1277).
		switch dec {
		case "__NULL__":
			return "", http.StatusBadRequest, "Invalid partition decorator " + name // UNVERIFIED wording; docs re-read 2026-10-17: https://docs.cloud.google.com/bigquery/docs/managing-partitioned-table-data
			// Docs re-read 2026-10-17, still unanswered: https://docs.cloud.google.com/bigquery/docs/managing-partitioned-table-data
		case "__UNPARTITIONED__":
			return "_PARTITIONTIME IS NULL", 0, ""
		}
		from, _, ok := partitionBounds(m.TimePartitioning.Type, dec)
		if !ok {
			return "", http.StatusBadRequest, "Invalid partition decorator " + name // UNVERIFIED wording; docs re-read 2026-10-17: https://docs.cloud.google.com/bigquery/docs/managing-partitioned-table-data
			// Docs re-read 2026-10-17, still unanswered: https://docs.cloud.google.com/bigquery/docs/managing-partitioned-table-data
		}
		return "_PARTITIONTIME = TIMESTAMP '" + from.Format(utcTimestamp) + "'", 0, ""
	}
	tp := m.TimePartitioning
	col := quoteName(tp.Field)
	expr := col
	if t := typeOf(tp.Field); t == "DATE" || t == "DATETIME" {
		expr = "TIMESTAMP(" + col + ", 'UTC')" // in UTC whatever the default_time_zone (#1456)
	}
	switch dec {
	case "__NULL__":
		return col + " IS NULL", 0, ""
	case "__UNPARTITIONED__":
		return "(" + expr + " < TIMESTAMP '1960-01-01 00:00:00+00' OR " + expr + " >= TIMESTAMP '2160-01-01 00:00:00+00')", 0, ""
	}
	from, to, ok := partitionBounds(tp.Type, dec)
	if !ok {
		return "", http.StatusBadRequest, "Invalid partition decorator " + name // UNVERIFIED wording; docs re-read 2026-10-17: https://docs.cloud.google.com/bigquery/docs/managing-partitioned-table-data
		// Docs re-read 2026-10-17, still unanswered: https://docs.cloud.google.com/bigquery/docs/managing-partitioned-table-data
	}
	return fmt.Sprintf("(%s >= TIMESTAMP '%s' AND %s < TIMESTAMP '%s')", expr, from.Format(utcTimestamp), expr,
		to.Format(utcTimestamp)), 0, ""
}

const sqlTimestamp = "2006-01-02 15:04:05"

// utcTimestamp writes a UTC time as a TIMESTAMP literal's text, its zone
// given, so the project's default_time_zone does not move it (#1456).
const utcTimestamp = "2006-01-02 15:04:05+00"

// partitionBounds returns the start and end of the partition dec of a
// table partitioned by the time unit typ (DAY when empty): YYYYMMDD,
// YYYYMMDDHH, YYYYMM or YYYY.
func partitionBounds(typ, dec string) (from, to time.Time, ok bool) {
	layout := map[string]string{"DAY": "20060102", "HOUR": "2006010215", "MONTH": "200601", "YEAR": "2006"}[strings.ToUpper(typ)]
	if layout == "" {
		layout = "20060102"
	}
	from, err := time.Parse(layout, dec)
	if err != nil || len(dec) != len(layout) {
		return from, to, false
	}
	switch strings.ToUpper(typ) {
	case "HOUR":
		to = from.Add(time.Hour)
	case "MONTH":
		to = from.AddDate(0, 1, 0)
	case "YEAR":
		to = from.AddDate(1, 0, 0)
	default:
		to = from.AddDate(0, 0, 1)
	}
	return from, to, true
}

// ingestionUnit is the partitioning unit of an ingestion-time
// partitioned table: DAY, HOUR, MONTH or YEAR.
func (m partitionMeta) ingestionUnit() string {
	switch u := strings.ToUpper(m.TimePartitioning.Type); u {
	case "HOUR", "MONTH", "YEAR":
		return u
	}
	return "DAY"
}

// ingestionColumns returns what an INSERT into the ingestion-time
// partitioned table m adds to its column list and to each row to write
// the rows into partition dec, or, with dec "", to keep the
// _PARTITIONTIME of rows read from another ingestion-time partitioned
// table (#1277): ", _PARTITIONTIME[, _PARTITIONDATE]" and their values.
// Both are "" for a table that is not ingestion-time partitioned.
func ingestionColumns(m partitionMeta, dec string) (cols, vals string) {
	if !m.ingestion() {
		return "", ""
	}
	unit := m.ingestionUnit()
	t := "TIMESTAMP_TRUNC(_PARTITIONTIME, " + unit + ", 'UTC')"
	if from, _, ok := partitionBounds(unit, dec); ok {
		t = "TIMESTAMP '" + from.Format(utcTimestamp) + "'"
	}
	cols, vals = ", _PARTITIONTIME", ", "+t
	if unit == "DAY" {
		cols, vals = cols+", _PARTITIONDATE", vals+", DATE("+t+", 'UTC')"
	}
	return cols, vals
}

// servePartition answers a request for a decorated table, dataset.table
// (#1273, above): tables.delete deletes the partition's rows;
// tabledata.list and tables.get read them (partitionwrites.go); any other
// request of a partition is 501; any request of a table that is
// not partitioned is refused.
func (f front) servePartition(w http.ResponseWriter, r *http.Request, dataset, table, sub string) {
	i := strings.Index(table, "$")
	base, dec := table[:i], table[i+1:]
	project := projectOf(f.base)
	name := fmt.Sprintf("%s:%s.%s", project, dataset, table)
	m, ok := f.partitionMetaOf(r, dataset, base)
	if !ok {
		writeError(w, http.StatusNotFound, "notFound", fmt.Sprintf("Not found: Table %s", name))
		return
	}
	filter, code, msg := partitionFilter(m, dec, name)
	if code != 0 {
		reason := reasonOf(code, "invalid")
		writeError(w, code, reason, msg)
		return
	}
	if r.Method == http.MethodDelete && sub == "" {
		if msg := f.runDML(r, "DELETE FROM "+quotePath([]string{project, dataset, base})+" WHERE "+filter); msg != "" {
			writeError(w, http.StatusInternalServerError, "internalError", "cloudburrow: could not delete the partition: "+msg)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method == http.MethodGet && sub == "data" {
		f.partitionRows(w, r, dataset, base, filter, m) // partitionwrites.go
		return
	}
	if r.Method == http.MethodGet && sub == "" {
		f.partitionTable(w, r, dataset, base, table, filter) // partitionwrites.go
		return
	}
	writeError(w, http.StatusNotImplemented, "notImplemented", "Not implemented here: "+r.Method+" of a partition ("+
		name+"). CloudBurrow reads a partition in a query (SELECT * FROM `"+dataset+"."+table+"`) and with "+
		"tabledata.list and tables.get, and deletes one (tables.delete); nothing else is built (docs/compatibility.md).")
}

// reasonOf is the ErrorProto reason of a refusal of code: bad for a 400.
func reasonOf(code int, bad string) string {
	switch code {
	case http.StatusBadRequest:
		return bad
	case http.StatusNotImplemented:
		return "notImplemented"
	}
	return "internalError"
}
