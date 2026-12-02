package bigqueryfront

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// DML statements (#1008).
//
// The emulator runs INSERT, UPDATE, DELETE, MERGE and TRUNCATE TABLE and
// changes the rows as BigQuery does, but reports none of it: measured
// against the pinned image through the front, a query job of each
// answered statistics.query.statementType "SELECT" and no
// numDmlAffectedRows or dmlStats, in jobs.insert's answer, jobs.get and
// jobs.list, and jobs.query answered with neither. BigQuery reports the
// statement's type and the rows it changed
// (https://cloud.google.com/bigquery/docs/reference/rest/v2/Job#JobStatistics2,
// https://cloud.google.com/bigquery/docs/reference/rest/v2/jobs/query#response-body),
// and the official clients read them (the Go client's
// QueryStatistics.NumDMLAffectedRows and DMLStats). And a MERGE whose
// source is a subquery failed 400 "MERGE: source must be a single-table
// reference, got *googlesql.ResolvedProjectScan", where BigQuery takes any
// table expression.
//
// So the front counts a lone DML statement's rows itself (serveDML),
// from the table, with queries of its own that change nothing:
//
//   - INSERT, DELETE and TRUNCATE TABLE: the table's rows are counted
//     before and after the statement; the difference is what it inserted
//     or deleted.
//   - UPDATE: the rows its WHERE matches are counted before it runs,
//     SELECT COUNT(*) FROM target WHERE cond. BigQuery counts a row it
//     updates whether or not its values change, and so does this. An
//     UPDATE with a FROM clause the emulator refuses (measured: 400
//     "failed to analyze: Update with joins not supported [at 1:1]"), so
//     the front runs it as a MERGE (updateFrom, #1027).
//   - MERGE: each WHEN clause's rows are counted before it runs, as
//     BigQuery picks them: a pair of target and source rows ON matches
//     takes the first WHEN MATCHED clause whose AND condition holds; a
//     source row no target row matches, the first WHEN NOT MATCHED [BY
//     TARGET]; a target row no source row matches, the first WHEN NOT
//     MATCHED BY SOURCE. The inserted, updated and deleted rows are the
//     sums of the INSERT, UPDATE and DELETE clauses'.
//
// A MERGE from a subquery is run from a table: the subquery is made a
// table of the front's in the target's dataset (CREATE TABLE ... AS, with
// the query's parameters), the statement is sent with the table in its
// place (and the subquery's alias), and the table is deleted after it. The
// job shows the client's text (jobTexts). Inside a script of several
// statements, where the front cannot do that between them, such a MERGE
// is 501 (mergeFromSubquery).
//
// The counts are exact as long as nothing else writes the table while the
// statement runs: the emulator serves one instance's clients, and the
// front does not lock the table. A DML statement inside a script is not
// counted when the emulator runs the script whole: its job reports what
// the emulator reports (#1028), as the pinned emulator (v0.8.1,
// server/handler.go) makes no child jobs and sets no parentJobId,
// numChildJobs, numDmlAffectedRows or dmlStats. A script the front
// carries out a statement at a time is a SCRIPT parent job whose
// statements are child jobs, each DML one counted so (scriptjobs.go,
// #1353).

// dmlStmt is a lone DML statement.
type dmlStmt struct {
	// kind is its statementType: INSERT, UPDATE, DELETE, MERGE or
	// TRUNCATE_TABLE.
	kind string
	// target is the table's path, pathText the path as written, and
	// targetText the path and its alias as written.
	target               []string
	pathText, targetText string
	// where is an UPDATE's WHERE condition, as written.
	where string
	// source is a MERGE's source as written, with its alias; subquery is
	// the source's query when it is one, at subPos:subEnd in the text
	// (parentheses included), and aliasText its alias as written, or "".
	source         string
	subquery       string
	subPos, subEnd int
	aliasText      string
	on             string
	clauses        []mergeClause
	// asMerge is an UPDATE ... FROM as the MERGE the front runs for it
	// (#1027, updateFrom), and fromGap why one is not run, or "".
	asMerge, fromGap string
}

// mergeClause is one WHEN clause of a MERGE.
type mergeClause struct {
	// group is which rows the clause is for: matchedRows,
	// notMatchedByTarget or notMatchedBySource.
	group int
	// cond is its AND condition as written, or "".
	cond string
	// action is UPDATE, DELETE or INSERT.
	action string
}

const (
	matchedRows = iota
	notMatchedByTarget
	notMatchedBySource
)

// dmlCounts are what a DML statement did, as the front reports them.
type dmlCounts struct {
	statementType              string
	inserted, updated, deleted int64
}

func (d dmlCounts) affected() int64 { return d.inserted + d.updated + d.deleted }

// dmlStats is a DmlStats resource: each count, as a string (the REST
// API's int64), left out when it is 0.
func (d dmlCounts) dmlStats() map[string]any {
	s := map[string]any{}
	for k, n := range map[string]int64{"insertedRowCount": d.inserted, "updatedRowCount": d.updated, "deletedRowCount": d.deleted} {
		if n != 0 {
			s[k] = strconv.FormatInt(n, 10)
		}
	}
	return s
}

// patch puts the counts in a Job resource (statistics.query), a
// QueryResponse (numDmlAffectedRows and dmlStats) or a
// GetQueryResultsResponse (numDmlAffectedRows), whichever obj is.
func (d dmlCounts) patch(obj map[string]any) {
	n := strconv.FormatInt(d.affected(), 10)
	_, conf := obj["configuration"]
	_, stats := obj["statistics"]
	switch {
	case conf || stats:
		st, _ := obj["statistics"].(map[string]any)
		if st == nil {
			st = map[string]any{}
			obj["statistics"] = st
		}
		q, _ := st["query"].(map[string]any)
		if q == nil {
			q = map[string]any{}
			st["query"] = q
		}
		q["statementType"] = d.statementType
		q["numDmlAffectedRows"] = n
		q["dmlStats"] = d.dmlStats()
	case obj["kind"] == "bigquery#getQueryResultsResponse":
		obj["numDmlAffectedRows"] = n
	default:
		obj["numDmlAffectedRows"] = n
		obj["dmlStats"] = d.dmlStats()
	}
}

// runQuery serves a query from jobs.query or (insert) a query job: a lone
// DML statement through serveDML, a script with a MERGE from a subquery
// 501, a query with CREATE VIEW through keepViewTexts (#1014), anything
// else through serveQuery.
func (f front) runQuery(w http.ResponseWriter, r *http.Request, q queryOptions, insert bool) {
	if q.UseLegacySQL == nil || !*q.UseLegacySQL {
		if code, reason, msg := queryCollationRefusal(q.Query); code != 0 { // #1508, collationddl.go
			f.failBeforeRun(w, r, q, insert, "_cloudburrow", code, rowError{Reason: reason, Message: msg})
			return
		}
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && !dryRun(r, insert) && f.refuseLinkedQuery(w, r, q, insert) { // #1423, loglinks.go
		return
	}
	if !insert && !dryRun(r, insert) && f.refuseHubQuery(w, r, q, insert, false) { // #1960, hublinks.go; a query job's is checkJob's
		return
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && dryRun(r, insert) && f.dryRunUntilStop(w, r, q, insert) { // #1456, scriptdrystop.go
		return
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && f.alterProjectOptions(w, r, q, insert) { // #1375, #1417, projectoptions.go
		return
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && f.serveGeneratedColumns(w, r, q, insert) { // #1778, autoembed.go
		return
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && (f.modelStatements(w, r, q, insert) || f.mlFunctions(w, r, q, insert)) { // #1465, models.go, modelfuncs.go
		return
	}
	if q.UseLegacySQL != nil && *q.UseLegacySQL && f.onlyGoogleSQL(r, insert) { // #1417, projectoptions.go
		f.failBeforeRun(w, r, q, insert, "_cloudburrow", http.StatusBadRequest, rowError{Reason: "invalidQuery",
			Message: "Legacy SQL is not allowed: the project's default_sql_dialect_option is only_google_sql"})
		return
	}
	if q.UseLegacySQL != nil && *q.UseLegacySQL && f.refuseLegacyAlterTable(w, r, q, insert) { // #1456, legacyddl.go
		return
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && f.withDefaultTimeZone(w, r, q, insert) { // #1417, timezone.go
		return
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && !dryRun(r, insert) && f.withDefaultCollation(w, r, q, insert) { // #1459, collation.go
		return
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && !dryRun(r, insert) && f.withScriptDefaultCollation(w, r, q, insert) { // #1516, collation.go
		return
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && !dryRun(r, insert) && f.withDefaultTableKey(w, r, q, insert) { // #1456, projectdefaults.go
		return
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && !dryRun(r, insert) && r.Context().Value(optionsKey{}) == nil {
		if st, ok := parseMVStatement(q.Query); ok { // #1390, materializedviews.go
			f.serveMV(w, r, q, insert, st)
			return
		}
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && !dryRun(r, insert) && f.icebergs != nil {
		if p, ok := exportMetadataStatement(q.Query); ok { // #1427, iceberg.go
			f.serveExportMetadata(w, r, q, insert, p)
			return
		}
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && r.Context().Value(optionsKey{}) == nil && f.serveObjectTableStatements(w, r, q, insert) { // #1783, objecttables.go
		return
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && f.checkReads(w, r, q, insert) { // #1390, tableoptions.go
		return
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && !dryRun(r, insert) && !txnRequest(r) && schemataInTurn(q.Query) {
		f.runScript(w, r, q, insert) // #1417, location.go: SCHEMATA read in its turn
		return
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && !dryRun(r, insert) && !txnRequest(r) && schemataInTurnTemp(q.Query) &&
		f.runTempScript(w, r, q, insert) { // #1562, location.go: in a TEMP script's session
		return
	}
	if q.UseLegacySQL == nil || !*q.UseLegacySQL {
		refs := informationSchemaJobs(q.Query)
		if links := unqualifiedSchemataLinks(q.Query, projectOf(f.base)); len(links) > 0 { // #1392, infoschemaprivileges.go
			refs = append(refs, links...)
			sort.Slice(refs, func(i, j int) bool { return refs[i].pos < refs[j].pos })
		}
		if len(refs) > 0 { // #1275, infoschemajobs.go
			f.withInformationSchemaJobs(w, r, q, refs, insert)
			return
		}
		if refs := informationSchemaViews(q.Query); len(refs) > 0 { // #1274, infoschemaviews.go
			f.withInformationSchemaViews(w, r, q, refs, insert)
			return
		}
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && dryRun(r, insert) && f.dryRunSchemaDDL(w, r, q, insert) { // #1562, schemaddldry.go
		return
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && !dryRun(r, insert) && f.undropSchema(w, r, q, insert) { // #1460, dropped.go
		return
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && !dryRun(r, insert) && f.alterSchema(w, r, q, insert) { // #1522, alterschema.go
		return
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && !dryRun(r, insert) && f.keepQueryDrops(w, r, q, insert) { // #1460, dropped.go
		return
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && f.changeReads(w, r, q, insert) { // #1418, changehistory.go
		return
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && !dryRun(r, insert) && f.partitionReads(w, r, q, insert) { // #1273, #1276, #1277, partitionreads.go
		return
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && !dryRun(r, insert) {
		if v, msg, ok := parseViewColumnOptions(q.Query); ok { // #2104, viewcolumnoptions.go
			if msg != "" {
				writeError(w, http.StatusBadRequest, "invalidQuery", msg)
				return
			}
			f.alterViewColumn(w, r, q, v, insert)
			return
		}
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && r.Context().Value(optionsKey{}) == nil && !dryRun(r, insert) {
		if d, msg, ok := parseDDLOptions(q.Query); ok { // #1251, ddloptions.go
			if d.invalid != "" && msg == "" { // #1390
				f.failBeforeRun(w, r, q, insert, "_cloudburrow", http.StatusBadRequest, rowError{Reason: "invalidQuery", Message: d.invalid})
				return
			}
			if msg != "" {
				writeError(w, http.StatusNotImplemented, "notImplemented", "Not implemented here: "+msg+", so nothing was run.")
				return
			}
			if d.sets() {
				f.ddlWithOptions(w, r, q, d, insert)
				return
			}
		}
	}
	if q.UseLegacySQL == nil || !*q.UseLegacySQL {
		if sql, ok := rewriteTableLikeCopy(q.Query); ok { // #1239, tablelikecopy.go
			// Sent on as CREATE TABLE AS SELECT; the job keeps the
			// client's text, as rewriteQuery's do.
			if !setQueryText(r, insert, sql) {
				writeError(w, http.StatusInternalServerError, "internalError", "cloudburrow: could not rewrite the query")
				return
			}
			client := jobText{query: q.Query}
			q.Query = sql
			rec := newRecorder()
			f.runQuery(rec, r, q, insert)
			f.clientText(w, rec, client)
			return
		}
	}
	if q.UseLegacySQL == nil || !*q.UseLegacySQL {
		if v, ok := parseViewColumnList(q.Query); ok { // #1240, viewcolumns.go
			f.createViewWithColumns(w, r, q, v, insert)
			return
		}
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && !dryRun(r, insert) {
		if st, unsupported, ok := parseCloneDDL(q.Query); ok { // #1002, cloneddl.go
			if unsupported != "" {
				writeError(w, http.StatusNotImplemented, "notImplemented", "Not implemented here: "+unsupported+
					". Nothing was run.")
				return
			}
			f.serveCloneDDL(w, r, q, insert, st)
			return
		}
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && f.refuseSnapshotQuery(w, r, q, insert) { // #1002, snapshots.go
		return
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && dryRun(r, insert) {
		if stmt, ok := loneSparkProc(q.Query); ok { // #2104, sparkprocs.go
			f.dryRunSparkProc(w, r, q, stmt, insert)
			return
		}
		if stmt, ok := loneAlterTable(q.Query); ok { // #1416, altertabledry.go
			f.dryRunAlter(w, r, q, stmt, insert)
			return
		}
		if views, ok := scriptViewLists(q.Query, false); ok { // #1416, viewcolumnstemp.go
			f.tempScriptViews(w, r, q, views, insert)
			return
		}
	}
	if (q.UseLegacySQL == nil || !*q.UseLegacySQL) && dryRun(r, insert) && strings.Contains(q.Query, ";") &&
		checkDDL(q.Query).statements > 1 { // #1459, scriptdryrun.go
		f.dryRunScript(w, r, q, insert)
		return
	}
	if insert && (q.UseLegacySQL == nil || !*q.UseLegacySQL) && dryRun(r, insert) { // #2266, dryschema.go
		f.dryRunSchema(w, r, q)
		return
	}
	if q.UseLegacySQL != nil && *q.UseLegacySQL || dryRun(r, insert) {
		f.serveQuery(w, r, q, insert)
		return
	}
	if !txnRequest(r) && sessionOf(r) == nil {
		if s, ok := tempSessionScript(q.Query); ok && s.useSession() { // #1434, #1459, tempsession.go
			f.runTempSession(w, r, q, insert, s)
			return
		}
	}
	if !txnRequest(r) && (hasControlFlow(q.Query) || runsInTurn(q.Query)) { // #1201, scriptflow.go; a transaction's probe is the emulator's (transactions.go); #1037, execimmediate.go
		f.runScript(w, r, q, insert)
		return
	}
	if !txnRequest(r) {
		if views, ok := tempScriptViewLists(q.Query); ok { // #1335, viewcolumnstemp.go
			f.tempScriptViews(w, r, q, views, insert)
			return
		}
	}
	if !txnRequest(r) && rowCountInOneRequest(q.Query) { // #1037, execimmediate.go
		writeError(w, http.StatusNotImplemented, "notImplemented", "Not implemented here: @@row_count in a script with a "+
			"TEMP table or function. CloudBurrow keeps @@row_count when it runs a script a statement at a time, but a TEMP "+
			"table or function lasts only for the request that made it, and the emulator behind CloudBurrow does not know "+
			"@@row_count. Nothing was run.")
		return
	}
	if sent, changed, code, msg := rangeParameters(q); code != 0 { // #1111, rangeparams.go
		reason := "notImplemented"
		if code == http.StatusBadRequest {
			reason = "invalidQuery"
		}
		writeError(w, code, reason, msg)
		return
	} else if changed {
		f.runRangeQuery(w, r, q, sent, insert)
		return
	}
	v := checkDDL(q.Query)
	if v.code == http.StatusNotImplemented && !txnRequest(r) && splitCures(q.Query) { // #1459, scriptflow.go
		f.runScript(w, r, q, insert)
		return
	}
	if v.code != 0 {
		f.serveQuery(w, r, q, insert)
		return
	}
	if v.statements > 1 && !txnRequest(r) && sessionOf(r) == nil && splitCures(q.Query) {
		// #1459, scriptflow.go: every other script of several statements
		// with no TEMP table or function is carried out a statement at a
		// time too, as BigQuery runs a script: each statement a child job,
		// and a failure keeps what the statements before it did, through
		// jobs.query as through a query job.
		f.runScript(w, r, q, insert)
		return
	}
	if !txnRequest(r) { // #1249, scriptflow.go; after checkDDL, which refuses what runScript would
		switch earlierQuery(q.Query) {
		case scriptSplits:
			f.runScript(w, r, q, insert)
			return
		case scriptKeepsTemp:
			writeError(w, http.StatusNotImplemented, "notImplemented", "Not implemented here: a query before the "+
				"last statement, or an ASSERT, in a script with a TEMP table or function. The emulator does not raise such a query's runtime "+
				"error, which fails the script in BigQuery, nor check an ASSERT, and CloudBurrow cannot run the statements one at a time "+
				"because a TEMP table or function lasts only for the request that made it. Nothing was run.")
			return
		}
	}
	if v.statements == 1 {
		if _, ok := parseDML(q.Query); ok {
			// Its table names qualified first (#1015), as serveQuery
			// qualifies them, so its counts are of the tables it changes.
			f.rewriteQuery(w, r, q, insert, func(w http.ResponseWriter, r *http.Request, q queryOptions, insert bool) {
				if d, ok := parseDML(q.Query); ok {
					f.serveDML(w, r, q, d, insert)
					return
				}
				f.checkQuery(w, r, q, insert)
			})
			return
		}
	} else if msg := mergeFromSubquery(q.Query); msg != "" {
		if !txnRequest(r) && splitCures(q.Query) { // #1459: each MERGE run on its own
			f.runScript(w, r, q, insert)
			return
		}
		writeError(w, http.StatusNotImplemented, "notImplemented", msg)
		return
	}
	if f.views != nil && madeViews(v) {
		f.keepViewTexts(w, r, q, v, insert)
		return
	}
	f.serveQuery(w, r, q, insert)
}

// dryRun reports whether r's query is a dry run: jobs.query's dryRun, or
// (insert) a job's configuration.dryRun.
func dryRun(r *http.Request, insert bool) bool {
	b, err := readBody(r)
	if err != nil {
		return false
	}
	var body struct {
		DryRun        bool `json:"dryRun"`
		Configuration struct {
			DryRun bool `json:"dryRun"`
		} `json:"configuration"`
	}
	if json.Unmarshal(b, &body) != nil {
		return false
	}
	if insert {
		return body.Configuration.DryRun
	}
	return body.DryRun
}

// serveDML runs a lone DML statement and reports its counts (above). A
// statement whose table the front cannot read or count is sent on as
// serveQuery sends it, and the emulator answers it.
func (f front) serveDML(w http.ResponseWriter, r *http.Request, q queryOptions, d dmlStmt, insert bool) {
	ds, table, ok := tableOf(q, d.target)
	if !ok {
		f.serveQuery(w, r, q, insert)
		return
	}
	status, got := f.get(r, tablePath(ds, table))
	var meta struct {
		Type string `json:"type"`
	}
	if status != http.StatusOK || json.Unmarshal(got, &meta) != nil || meta.Type != "" && !strings.EqualFold(meta.Type, "TABLE") {
		f.serveQuery(w, r, q, insert)
		return
	}
	counts := dmlCounts{statementType: d.kind}
	base := q.Query
	if d.kind == "UPDATE" && (d.fromGap != "" || d.asMerge != "") {
		md, ok := parseDML(d.asMerge)
		if d.fromGap != "" || !ok {
			writeError(w, http.StatusNotImplemented, "notImplemented", "Not implemented here: "+d.fromGap+
				". The emulator behind CloudBurrow does not run UPDATE ... FROM; CloudBurrow runs one whose FROM clause is one table "+
				"or subquery, with its alias, as a MERGE (#1027). Nothing was run.")
			return
		}
		d, base = md, d.asMerge
	}
	// A table receiving change data capture refuses mutating DML
	// (storagewritecdc.go, #2003).
	if msg := f.cdcDMLRefusal(r, d, ds, table); msg != "" {
		f.failBeforeRun(w, r, q, insert, ds, http.StatusBadRequest, rowError{Reason: "invalidQuery", Message: msg})
		return
	}
	// The front's own change data capture DELETEs (storagewritecdc.go,
	// #1999) change rows just streamed, as BigQuery's apply jobs do.
	if msg := f.bufferedChange(r, q, d, ds, table); msg != "" && !isChangeApply(r.Context()) {
		f.failBeforeRun(w, r, q, insert, ds, http.StatusBadRequest, rowError{Reason: "badRequest", Message: msg})
		return
	}
	text := base
	var before int64
	switch d.kind {
	case "INSERT", "DELETE", "TRUNCATE_TABLE":
		n, ok := f.countRows1(r, q, "SELECT COUNT(*) FROM "+d.pathText)
		if !ok {
			f.serveQuery(w, r, q, insert)
			return
		}
		before = n[0]
	case "UPDATE":
		n, ok := f.countRows1(r, q, "SELECT COUNT(*) FROM "+d.targetText+" WHERE "+d.where)
		if !ok {
			f.serveQuery(w, r, q, insert)
			return
		}
		counts.updated = n[0]
	case "MERGE":
		source := d.source
		if d.subquery != "" {
			scratch := strings.Replace(scratchTable(), "_replace_", "_merge_", 1)
			scratchPath := quotePath([]string{resultsDataset, scratch}) // scratch.go
			body, err := json.Marshal(queryOptions{Query: "CREATE TABLE " + scratchPath + " AS " + d.subquery,
				UseLegacySQL: q.UseLegacySQL, DefaultDataset: q.DefaultDataset, ParameterMode: q.ParameterMode,
				QueryParameters: q.QueryParameters})
			if err != nil {
				writeError(w, http.StatusInternalServerError, "internalError", err.Error())
				return
			}
			status, got := f.send(r, http.MethodPost, "/queries", body)
			if status != http.StatusOK {
				// The subquery does not run: its error is the statement's.
				f.send(r, http.MethodDelete, tablePath(resultsDataset, scratch), nil)
				got = unname(dropPositions(unscratch(got, scratch, "")), dmlNames(projectOf(f.base), ds, table))
				writeRaw(w, status, []byte(strings.ReplaceAll(string(got), scratch, "the MERGE's source")))
				return
			}
			defer f.send(r, http.MethodDelete, tablePath(resultsDataset, scratch), nil)
			text = base[:d.subPos] + scratchPath + base[d.subEnd:]
			source = scratchPath + " " + d.aliasText
		}
		n, ok := f.countRows1(r, q, mergeCounts(d, source))
		if !ok || len(n) != len(d.clauses) {
			f.serveQuery(w, r, q, insert)
			return
		}
		for i, c := range d.clauses {
			switch c.action {
			case "INSERT":
				counts.inserted += n[i]
			case "UPDATE":
				counts.updated += n[i]
			case "DELETE":
				counts.deleted += n[i]
			}
		}
	}
	// An error names the table as the client does (#1026, dmlNames).
	client := jobText{names: dmlNames(projectOf(f.base), ds, table)}
	if text != q.Query {
		if !setQueryText(r, insert, text) {
			writeError(w, http.StatusInternalServerError, "internalError", "cloudburrow: could not rewrite the query")
			return
		}
		client.query = q.Query
	}
	rec := newRecorder()
	f.next.ServeHTTP(rec, r)
	var job map[string]any
	if insert && rec.status == http.StatusOK {
		_ = json.Unmarshal(rec.body.Bytes(), &job)
	}
	if _, failed := queryFailure(rec, job); failed {
		if text != q.Query {
			// A position is in the statement the front ran, not the
			// client's (#1026).
			b := dropPositions(rec.body.Bytes())
			rec.body.Reset()
			rec.body.Write(b)
		}
		f.answer(w, rec, client)
		return
	}
	switch d.kind {
	case "INSERT", "DELETE", "TRUNCATE_TABLE":
		n, ok := f.countRows1(r, q, "SELECT COUNT(*) FROM "+d.pathText)
		if !ok {
			// The statement ran, and what it did cannot be told.
			f.answer(w, rec, client)
			return
		}
		if d.kind == "INSERT" {
			counts.inserted = n[0] - before
		} else {
			counts.deleted = before - n[0]
		}
	}
	if counts.affected() > 0 {
		f.noteWrite(ds, table) // lastModifiedTime (tablemodified.go, #2105)
	}
	client.dml = &counts
	f.answer(w, rec, client)
}

// dmlNames maps the name the emulator gives a table in its errors, its
// storage name <project>_<dataset>_<table>, to dataset.table (#1026).
// Measured through the front: INSERT INTO t (nosuch) VALUES (1) failed
// "failed to analyze: Column nosuch is not present in table
// w994-local_probe_t [at 1:16]" for the table probe.t of the project
// w994-local.
func dmlNames(project, dataset, table string) map[string]string {
	if project == "" || dataset == "" || table == "" {
		return nil
	}
	return map[string]string{project + "_" + dataset + "_" + table: dataset + "." + table}
}

// errorPosition is the [at line:column] the emulator ends an error with.
var errorPosition = regexp.MustCompile(` ?\[at [0-9]+:[0-9]+\]`)

// dropPositions drops each [at line:column] from an error the emulator
// wrote of a statement the front rewrote (a MERGE from a subquery run from
// a table, an UPDATE ... FROM run as a MERGE), which points into that
// statement, not the client's (#1026).
func dropPositions(b []byte) []byte { return errorPosition.ReplaceAll(b, nil) }

// countRows1 runs sel, a query giving one row of INT64 columns, as the
// statement q's options give it (its default dataset and parameters), and
// returns the row's values.
func (f front) countRows1(r *http.Request, q queryOptions, sel string) ([]int64, bool) {
	legacy := false
	body, err := json.Marshal(queryOptions{Query: sel, UseLegacySQL: &legacy, DefaultDataset: q.DefaultDataset,
		ParameterMode: q.ParameterMode, QueryParameters: q.QueryParameters})
	if err != nil {
		return nil, false
	}
	status, got := f.send(r, http.MethodPost, "/queries", body)
	var res struct {
		Rows []struct {
			F []struct {
				V any `json:"v"`
			} `json:"f"`
		} `json:"rows"`
	}
	if status != http.StatusOK || json.Unmarshal(got, &res) != nil || len(res.Rows) != 1 {
		return nil, false
	}
	out := make([]int64, 0, len(res.Rows[0].F))
	for _, c := range res.Rows[0].F {
		s, _ := c.V.(string)
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

// mergeCounts is the query that counts the rows each of a MERGE's clauses
// takes (above), one column per clause, in order, source being the
// source's table (or subquery) and alias.
func mergeCounts(d dmlStmt, source string) string {
	holds := func(cond string) string {
		if cond == "" {
			return "TRUE"
		}
		return "COALESCE((" + cond + "), FALSE)"
	}
	var parts [3][]string
	var prior [3][]string
	for i, c := range d.clauses {
		pick := append(append([]string{}, prior[c.group]...), holds(c.cond))
		parts[c.group] = append(parts[c.group], fmt.Sprintf("COUNTIF(%s) AS c%d", strings.Join(pick, " AND "), i))
		prior[c.group] = append(prior[c.group], "NOT "+holds(c.cond))
	}
	from := [3]string{
		matchedRows:        "FROM " + d.targetText + " INNER JOIN " + source + " ON " + d.on,
		notMatchedByTarget: "FROM " + source + " WHERE NOT EXISTS (SELECT 1 FROM " + d.targetText + " WHERE " + d.on + ")",
		notMatchedBySource: "FROM " + d.targetText + " WHERE NOT EXISTS (SELECT 1 FROM " + source + " WHERE " + d.on + ")",
	}
	var subs []string
	for g := range parts {
		if len(parts[g]) > 0 {
			subs = append(subs, "(SELECT "+strings.Join(parts[g], ", ")+" "+from[g]+")")
		}
	}
	cols := make([]string, len(d.clauses))
	for i := range d.clauses {
		cols[i] = fmt.Sprintf("c%d", i)
	}
	return "SELECT " + strings.Join(cols, ", ") + " FROM " + strings.Join(subs, " CROSS JOIN ")
}

// parseDML reads sql as one INSERT, UPDATE, DELETE, MERGE or TRUNCATE
// TABLE statement, and reports false for anything else, or a statement
// whose parts it cannot find (which is then sent on as it is).
func parseDML(sql string) (dmlStmt, bool) {
	var d dmlStmt
	toks, ok := lex(sql)
	if !ok {
		return d, false
	}
	var t []token
	for _, s := range splitStatements(toks) {
		if len(s) == 0 {
			continue
		}
		if t != nil {
			return d, false
		}
		t = s
	}
	if len(t) < 2 || t[0].kind != tokWord {
		return d, false
	}
	text := func(a, b int) string { return sql[t[a].pos:t[b-1].end] }
	readPath := func(i int) ([]string, int, bool) {
		parts, j := path(t, i)
		return parts, j, len(parts) > 0 && j > i
	}
	switch strings.ToUpper(t[0].text) {
	case "INSERT", "DELETE", "TRUNCATE":
		i := 1
		switch {
		case t[0].is("TRUNCATE") && !t[1].is("TABLE"):
			return d, false
		case t[0].is("TRUNCATE"), t[0].is("INSERT") && t[1].is("INTO"), t[0].is("DELETE") && t[1].is("FROM"):
			i = 2
		}
		parts, j, ok := readPath(i)
		if !ok {
			return d, false
		}
		d.kind = strings.ToUpper(t[0].text)
		if d.kind == "TRUNCATE" {
			d.kind = "TRUNCATE_TABLE"
		}
		d.target, d.pathText = parts, text(i, j)
		if d.kind == "DELETE" {
			// Its alias and WHERE, for the streaming buffer's check
			// (#1273, bufferedChange).
			k := aliasEnd(t, j, "WHERE")
			d.targetText = text(i, k)
			if k < len(t) && t[k].is("WHERE") && k+1 < len(t) {
				d.where = text(k+1, len(t))
			}
		}
		return d, true
	case "UPDATE":
		parts, j, ok := readPath(1)
		if !ok {
			return d, false
		}
		k := aliasEnd(t, j, "SET")
		if k >= len(t) || !t[k].is("SET") {
			return d, false
		}
		d.kind, d.target, d.pathText, d.targetText = "UPDATE", parts, text(1, j), text(1, k)
		wh := topWord(t, k+1, "FROM", "WHERE")
		if wh < 0 || wh+1 >= len(t) {
			return d, false
		}
		if t[wh].is("FROM") {
			return updateFrom(sql, t, d, k, wh)
		}
		d.where = text(wh+1, len(t))
		return d, true
	case "MERGE":
		return parseMerge(sql, t)
	}
	return d, false
}

// updateFrom reads an UPDATE with a FROM clause at t[from] (parseDML), its
// SET clause at t[set], into d, which has its target. BigQuery runs
// UPDATE target SET ... FROM source WHERE cond
// (https://cloud.google.com/bigquery/docs/reference/standard-sql/dml-syntax#update_statement);
// with one source, a table or a subquery, it is run as
// MERGE target USING source ON cond WHEN MATCHED THEN UPDATE SET ...,
// which updates the same rows, each target row the source matches. A FROM
// clause of several items (a comma or a JOIN) is a subquery of them
// (fromItemNames, #1459), one CloudBurrow does not read fromGap (501). With no
// WHERE it is sent on as it is: BigQuery requires one.
func updateFrom(sql string, t []token, d dmlStmt, set, from int) (dmlStmt, bool) {
	text := func(a, b int) string { return sql[t[a].pos:t[b-1].end] }
	where := topWord(t, from+1, "WHERE")
	if where < 0 || where+1 >= len(t) || where == from+1 {
		return dmlStmt{}, false
	}
	s, e := from+1, from+1
	var src []string
	if t[s].punct("(") {
		c := closeParen(t, s)
		if c < 0 || c >= where {
			return dmlStmt{}, false
		}
		e = c + 1
		if !t[s+1].is("SELECT") && !t[s+1].is("WITH") {
			e = -1 // a parenthesized join, not a subquery
		}
	} else if src, e = path(t, s); e == s {
		e = -1
	}
	if e < 0 || aliasEnd(t, e, "WHERE") != where {
		// #1459: several FROM items (a comma, a JOIN, UNNEST) are one
		// source, a subquery that selects each item's range variable as a
		// column of its name: a table's row as a STRUCT, an UNNEST's
		// element, a WITH OFFSET's offset. The statement's u.col then
		// reads field col of the source's column u, the same value.
		names, bare, ok := fromItemNames(t, from+1, where)
		if !ok || len(names) == 0 {
			d.fromGap = "UPDATE ... FROM with a FROM clause CloudBurrow does not read (only tables, subqueries and UNNEST " +
				"joined by commas or JOIN ... ON/USING)"
			return d, true
		}
		target := d.targetText
		if d.targetText == d.pathText && len(d.target) > 0 {
			target += " AS " + quotePath(d.target[len(d.target)-1:])
		}
		cols := make([]string, len(names))
		for i, n := range names {
			cols[i] = quotePath([]string{n})
		}
		// A table with no alias is named by its table name, which the
		// front's qualified path (`p.ds.u`) no longer gives it, as above.
		var items strings.Builder
		last := t[from+1].pos
		for _, b := range bare {
			items.WriteString(sql[last:t[b.end-1].end] + " AS " + quotePath([]string{b.name}))
			last = t[b.end-1].end
		}
		items.WriteString(sql[last:t[where-1].end])
		d.asMerge = "MERGE " + target + " USING (SELECT " + strings.Join(cols, ", ") + " FROM " + items.String() +
			") AS `_cb_from` ON " + text(where+1, len(t)) + " WHEN MATCHED THEN UPDATE SET " + text(set+1, from)
		return d, true
	}
	// A table with no alias is named in the statement by its table name,
	// as BigQuery allows; once the front has qualified it as one quoted
	// path (`p.ds.orders`) the engine no longer knows it by that name
	// ("Unrecognized name: orders"), so the MERGE names it explicitly.
	target, source := d.targetText, text(from+1, where)
	if d.targetText == d.pathText && len(d.target) > 0 {
		target += " AS " + quotePath(d.target[len(d.target)-1:])
	}
	if len(src) > 0 && e == where {
		source += " AS " + quotePath(src[len(src)-1:])
	}
	d.asMerge = "MERGE " + target + " USING " + source + " ON " + text(where+1, len(t)) +
		" WHEN MATCHED THEN UPDATE SET " + text(set+1, from)
	return d, true
}

// fromItemNames reads the FROM items at t[i:end] of an UPDATE ... FROM
// (https://cloud.google.com/bigquery/docs/reference/standard-sql/dml-syntax#update_statement,
// "from_clause"): tables, subqueries and UNNEST, each with or without an
// alias (a table's is its name's last part), and a WITH OFFSET alias,
// joined by commas or [INNER|CROSS|LEFT|RIGHT|FULL [OUTER]] JOIN with ON
// or USING. It returns the names the statement can refer to them by, and
// false for what it does not read (FOR SYSTEM_TIME AS OF, TABLESAMPLE, a
// parenthesized join).
// bareItem is a FROM item's table with no alias: the index after its
// path, and its name, the path's last part.
type bareItem struct {
	end  int
	name string
}

func fromItemNames(t []token, i, end int) (names []string, bare []bareItem, ok bool) {
	isJoinWord := func(k int) bool {
		for _, w := range []string{"JOIN", "INNER", "CROSS", "LEFT", "RIGHT", "FULL", "OUTER"} {
			if t[k].is(w) {
				return true
			}
		}
		return false
	}
	alias := func(k int) (string, int) {
		switch {
		case k+1 < end && t[k].is("AS") && (t[k+1].kind == tokWord || t[k+1].kind == tokQuoted):
			return t[k+1].text, k + 2
		case k < end && (t[k].kind == tokQuoted || t[k].kind == tokWord && !isJoinWord(k) &&
			!t[k].is("ON") && !t[k].is("USING") && !t[k].is("WITH") && !t[k].is("FOR") && !t[k].is("TABLESAMPLE")):
			return t[k].text, k + 1
		}
		return "", k
	}
	for i < end {
		name := ""
		switch {
		case t[i].punct("("):
			c := closeParen(t, i)
			if c < 0 || c >= end || i+1 < end && !t[i+1].is("SELECT") && !t[i+1].is("WITH") {
				return nil, nil, false
			}
			i = c + 1
		case t[i].is("UNNEST") && i+1 < end && t[i+1].punct("("):
			c := closeParen(t, i+1)
			if c < 0 || c >= end {
				return nil, nil, false
			}
			i = c + 1
		default:
			parts, e := path(t, i)
			if len(parts) == 0 || e == i {
				return nil, nil, false
			}
			name, i = parts[len(parts)-1], e
			if a, _ := alias(i); a == "" {
				bare = append(bare, bareItem{end: i, name: name})
			}
		}
		if a, k := alias(i); a != "" {
			name, i = a, k
		}
		if name != "" {
			names = append(names, name)
		}
		if i+1 < end && t[i].is("WITH") && t[i+1].is("OFFSET") {
			i += 2
			if a, k := alias(i); a != "" {
				names = append(names, a)
				i = k
			} else {
				names = append(names, "offset")
			}
		}
		if i < end && t[i].is("ON") {
			k, depth := i+1, 0
		on:
			for ; k < end; k++ {
				switch {
				case t[k].punct("(") || t[k].punct("["):
					depth++
				case t[k].punct(")") || t[k].punct("]"):
					depth--
				case depth == 0 && (t[k].punct(",") || isJoinWord(k)):
					break on
				}
			}
			i = k
		} else if i+1 < end && t[i].is("USING") && t[i+1].punct("(") {
			c := closeParen(t, i+1)
			if c < 0 || c >= end {
				return nil, nil, false
			}
			i = c + 1
		}
		switch {
		case i >= end:
			return names, bare, true
		case t[i].punct(","):
			i++
		case isJoinWord(i):
			for i < end && isJoinWord(i) && !t[i].is("JOIN") {
				i++
			}
			if i >= end || !t[i].is("JOIN") {
				return nil, nil, false
			}
			i++
		default:
			return nil, nil, false
		}
	}
	return nil, nil, false
}

// parseMerge reads a MERGE statement's tokens t (parseDML).
func parseMerge(sql string, t []token) (dmlStmt, bool) {
	var d dmlStmt
	text := func(a, b int) string { return sql[t[a].pos:t[b-1].end] }
	i := 1
	if t[i].is("INTO") {
		i++
	}
	parts, j := path(t, i)
	if len(parts) == 0 || j == i {
		return d, false
	}
	k := aliasEnd(t, j, "USING")
	if k >= len(t) || !t[k].is("USING") || k+1 >= len(t) {
		return d, false
	}
	d.kind, d.target, d.pathText, d.targetText = "MERGE", parts, text(i, j), text(i, k)
	s := k + 1
	e := s
	if t[s].punct("(") {
		c := closeParen(t, s)
		if c < 0 || c == s+1 {
			return d, false
		}
		d.subquery, d.subPos, d.subEnd = text(s+1, c), t[s].pos, t[c].end
		e = c + 1
	} else {
		var src []string
		if src, e = path(t, s); len(src) == 0 || e == s {
			return d, false
		}
	}
	m := aliasEnd(t, e, "ON")
	if m >= len(t) || !t[m].is("ON") {
		return d, false
	}
	d.source = text(s, m)
	if m > e {
		d.aliasText = text(e, m)
	}
	w := topWord(t, m+1, "WHEN")
	if w <= m+1 {
		return d, false
	}
	d.on = text(m+1, w)
	for w >= 0 {
		next := topWord(t, w+1, "WHEN")
		end := next
		if end < 0 {
			end = len(t)
		}
		c, ok := mergeClauseOf(sql, t[w:end])
		if !ok {
			return d, false
		}
		d.clauses = append(d.clauses, c)
		w = next
	}
	return d, true
}

// mergeClauseOf reads one WHEN clause's tokens.
func mergeClauseOf(sql string, t []token) (mergeClause, bool) {
	var c mergeClause
	i := 1
	switch {
	case i+1 < len(t) && t[i].is("NOT") && t[i+1].is("MATCHED"):
		c.group, i = notMatchedByTarget, i+2
		if i+1 < len(t) && t[i].is("BY") {
			switch {
			case t[i+1].is("TARGET"):
			case t[i+1].is("SOURCE"):
				c.group = notMatchedBySource
			default:
				return c, false
			}
			i += 2
		}
	case i < len(t) && t[i].is("MATCHED"):
		c.group, i = matchedRows, i+1
	default:
		return c, false
	}
	if i < len(t) && t[i].is("AND") {
		th := topWord(t, i+1, "THEN")
		if th <= i+1 {
			return c, false
		}
		c.cond = sql[t[i+1].pos:t[th-1].end]
		i = th
	}
	if i+1 >= len(t) || !t[i].is("THEN") {
		return c, false
	}
	c.action = strings.ToUpper(t[i+1].text)
	switch {
	case t[i+1].kind != tokWord:
		return c, false
	case c.group == notMatchedByTarget && c.action == "INSERT":
	case c.group != notMatchedByTarget && (c.action == "UPDATE" || c.action == "DELETE"):
	default:
		return c, false
	}
	return c, true
}

// aliasEnd returns the index after a table's alias at t[i] ([AS] alias),
// or i when it has none: stop is the keyword that follows the table.
func aliasEnd(t []token, i int, stop string) int {
	switch {
	case i+1 < len(t) && t[i].is("AS") && (t[i+1].kind == tokWord || t[i+1].kind == tokQuoted):
		return i + 2
	case i < len(t) && (t[i].kind == tokQuoted || t[i].kind == tokWord && !t[i].is(stop)):
		return i + 1
	}
	return i
}

// topWord returns the index of the first of words at t[i:] outside
// parentheses, brackets and CASE ... END, or -1.
func topWord(t []token, i int, words ...string) int {
	depth, cases := 0, 0
	for ; i < len(t); i++ {
		switch {
		case t[i].punct("(") || t[i].punct("["):
			depth++
		case t[i].punct(")") || t[i].punct("]"):
			depth--
		case depth == 0 && t[i].is("CASE"):
			cases++
		case depth == 0 && cases > 0 && t[i].is("END"):
			cases--
		case depth == 0 && cases == 0:
			for _, w := range words {
				if t[i].is(w) {
					return i
				}
			}
		}
	}
	return -1
}

// closeParen returns the index of the ")" that closes the "(" at t[i], or
// -1.
func closeParen(t []token, i int) int {
	depth := 0
	for ; i < len(t); i++ {
		switch {
		case t[i].punct("("):
			depth++
		case t[i].punct(")"):
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return -1
}

// mergeFromSubquery returns why a script of several statements with a
// MERGE whose source is a subquery is not run, or "".
func mergeFromSubquery(sql string) string {
	toks, ok := lex(sql)
	if !ok {
		return ""
	}
	for _, s := range splitStatements(toks) {
		body, _, _ := stripControlFlow(s)
		if len(body) == 0 || !body[0].is("MERGE") {
			continue
		}
		if d, ok := parseMerge(sql, body); ok && d.subquery != "" {
			return "Not implemented here: a MERGE whose source is a subquery, inside a script of several statements. " +
				"BigQuery runs it, but the emulator behind CloudBurrow takes only a table as a MERGE's source (measured: " +
				"400 \"MERGE: source must be a single-table reference\"), and CloudBurrow runs a subquery source from a " +
				"table of its own only for a MERGE run on its own. Nothing was run. Run the MERGE as a query of its own, " +
				"or make the source a table first (CREATE TABLE ... AS the subquery)."
		}
	}
	return ""
}

// bufferedChange returns the error of the DML statement d of the table
// ds.table when it would change a row in the table's streaming buffer, or
// "": "rows that were recently written ... can't be modified with data
// manipulation language (DML), such as UPDATE, DELETE, MERGE, or TRUNCATE
// statements. ... All other rows in the table remain modifiable"
// (https://cloud.google.com/bigquery/docs/data-manipulation-language;
// #1273, streamingbuffer.go). The rows a statement would change are
// counted among the buffered rows alone; an INSERT changes none.
func (f front) bufferedChange(r *http.Request, q queryOptions, d dmlStmt, ds, table string) string {
	if d.kind == "INSERT" {
		return ""
	}
	// The rows in the streaming buffer, and those streamed in the last 30
	// minutes (#1370, streamingbuffer.go).
	var conds []string
	// A window whose held rows all carry their stream time is checked by
	// them: the Write API's rows (gRPC) in it may be changed (#2007).
	if win, ok := f.buffers.window(projectOf(f.base), ds, table); ok && !win.Stamped {
		conds = append(conds, win.cond())
	}
	if c := f.buffers.streamedRecently(projectOf(f.base), ds, table); c != "" {
		conds = append(conds, c)
	}
	if len(conds) == 0 {
		return ""
	}
	alias := strings.TrimSpace(strings.TrimPrefix(d.targetText, d.pathText))
	if len(alias) > 3 && strings.EqualFold(alias[:3], "AS ") {
		alias = strings.TrimSpace(alias[3:])
	}
	if alias == "" && len(d.target) > 0 {
		alias = quoteName(d.target[len(d.target)-1])
	}
	buffered := "(SELECT * FROM " + d.pathText + " WHERE " + strings.Join(conds, " OR ") + ") AS " + alias
	var n int64
	switch d.kind {
	case "TRUNCATE_TABLE", "DELETE", "UPDATE":
		sel := "SELECT COUNT(*) FROM " + buffered
		if d.where != "" {
			sel += " WHERE " + d.where
		} else if d.kind != "TRUNCATE_TABLE" {
			return "" // BigQuery requires a WHERE: the emulator answers it
		}
		c, ok := f.countRows1(r, q, sel)
		if !ok || len(c) != 1 {
			return ""
		}
		n = c[0]
	case "MERGE":
		if d.subquery != "" || len(d.clauses) == 0 {
			// The source subquery runs once, in serveDML: a MERGE of one
			// whose target has a buffer is checked against every buffered
			// row it could match.
			c, ok := f.countRows1(r, q, "SELECT COUNT(*) FROM "+buffered)
			if !ok || len(c) != 1 {
				return ""
			}
			n = c[0]
			break
		}
		bd := d
		bd.targetText = buffered
		c, ok := f.countRows1(r, q, mergeCounts(bd, d.source))
		if !ok || len(c) != len(d.clauses) {
			return ""
		}
		for i, cl := range d.clauses {
			if cl.group != notMatchedByTarget && cl.action != "INSERT" {
				n += c[i]
			}
		}
	default:
		return ""
	}
	if n == 0 {
		return ""
	}
	// BigQuery's message and reason, badRequest, as its error-messages page
	// documents them (https://cloud.google.com/bigquery/docs/error-messages,
	// read 2026-10-17), for UPDATE, DELETE and MERGE alike.
	return "UPDATE or DELETE statement over table " + projectOf(f.base) + "." + ds + "." + table +
		" would affect rows in the streaming buffer, which is not supported"
}
