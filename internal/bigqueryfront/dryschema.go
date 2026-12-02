package bigqueryfront

import (
	"encoding/json"
	"net/http"
)

// dryRunSchema serves a GoogleSQL query job's dry run with the result's
// schema in its statistics (statistics.query.schema: "The schema of the
// results. Present only for successful dry run of non-legacy SQL
// queries", JobStatistics2 in the v2 REST reference, read 2026-12-01),
// which the emulator leaves out. Beam's BigQueryIO reads a query's schema
// so before its pipeline runs (#2266: Google's Managed I/O to Managed I/O
// template's BIGQUERY source with a query failed on a null schema). The
// schema is the query's as a SELECT's subquery (lone); a statement that is
// not one (DDL, DML, a script) keeps the emulator's answer.
func (f front) dryRunSchema(w http.ResponseWriter, r *http.Request, q queryOptions) {
	rec := newRecorder()
	f.serveQuery(rec, r, q, true)
	if rec.status != 0 && rec.status != http.StatusOK {
		rec.copyTo(w)
		return
	}
	var resp map[string]any
	if json.Unmarshal(rec.body.Bytes(), &resp) != nil {
		rec.copyTo(w)
		return
	}
	st, _ := resp["statistics"].(map[string]any)
	qs, _ := st["query"].(map[string]any)
	if qs == nil || qs["schema"] != nil {
		rec.copyTo(w)
		return
	}
	if t, _ := qs["statementType"].(string); t != "" && t != "SELECT" {
		rec.copyTo(w)
		return
	}
	lq, _, _, _ := rangeParameters(q) // as serveQuery sends them (#1111)
	fields, status, _ := f.lone(r, lq, lq.Query)
	if status != http.StatusOK || len(fields) == 0 {
		rec.copyTo(w)
		return
	}
	qs["schema"] = map[string]any{"fields": fields}
	writeRecorded(w, rec, resp)
}
