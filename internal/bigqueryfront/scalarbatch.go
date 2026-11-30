package bigqueryfront

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Scalar queries in batches (#2306).
//
// A query of INFORMATION_SCHEMA.PARTITIONS reads, of each table, whether
// its logical bytes can be counted, whether it has a change table and a
// kept table (each a query of no rows that fails when it cannot be
// analyzed), and how many of its kept records are past the fail-safe
// period: five queries a table, each a request and a job of the engine's,
// so a dataset of 1,000 tables, the most BigQuery lets the view read, took
// 27 s before the query itself began. partitionsRows runs them first in
// batches (withScalars), one query of up to scalarBatch of them, each a
// scalar subquery, and scalar, scalars and scalarInt answer from what the
// batches read. A batch that fails (one of its queries cannot be analyzed)
// is split in two until each query that fails is run on its own, so each
// query answers as it did on its own.

// scalarBatch is how many scalar queries withScalars runs in one query.
const scalarBatch = 50

// scalarsKey is the request context's scalar values (withScalars).
type scalarsKey struct{}

// scalarResult is a scalar query's value, or ok false when it failed.
type scalarResult struct {
	v  int64
	ok bool
}

// cachedScalar is the value withScalars read of sql, if it did.
func cachedScalar(r *http.Request, sql string) (scalarResult, bool) {
	m, _ := r.Context().Value(scalarsKey{}).(map[string]scalarResult)
	res, ok := m[sql]
	return res, ok
}

// withScalars runs each of sqls, a query of one INT64 value, in batches,
// and returns r with their values, which scalar, scalars (of one column)
// and scalarInt then answer from instead of running them again.
func (f front) withScalars(r *http.Request, sqls []string) *http.Request {
	m, _ := r.Context().Value(scalarsKey{}).(map[string]scalarResult)
	if m == nil {
		m = map[string]scalarResult{}
		r = r.WithContext(context.WithValue(r.Context(), scalarsKey{}, m))
	}
	var todo []string
	for _, s := range sqls {
		if _, ok := m[s]; !ok {
			m[s] = scalarResult{} // until read; also drops duplicates
			todo = append(todo, s)
		}
	}
	for i := 0; i < len(todo); i += scalarBatch {
		f.scalarGroup(r, todo[i:min(i+scalarBatch, len(todo))], m)
	}
	return r
}

// scalarGroup reads sqls in one query into m, or, when it fails, each half
// on its own.
func (f front) scalarGroup(r *http.Request, sqls []string, m map[string]scalarResult) {
	if len(sqls) == 1 {
		n, ok := f.scalarIntUncached(r, sqls[0])
		m[sqls[0]] = scalarResult{v: n, ok: ok}
		return
	}
	parts := make([]string, len(sqls))
	for i, s := range sqls {
		parts[i] = fmt.Sprintf("SELECT %d AS i, (%s) AS v", i, s)
	}
	legacy := false
	body, err := json.Marshal(queryOptions{UseLegacySQL: &legacy, Query: "SELECT i, v FROM (" + strings.Join(parts, " UNION ALL ") + ")"})
	if err == nil {
		status, got := f.send(r, http.MethodPost, "/queries", body)
		var res struct {
			Rows []struct {
				F []struct {
					V *string `json:"v"`
				} `json:"f"`
			} `json:"rows"`
		}
		if status == http.StatusOK && json.Unmarshal(got, &res) == nil && len(res.Rows) == len(sqls) {
			read := make([]bool, len(sqls))
			for _, row := range res.Rows {
				if len(row.F) != 2 || row.F[0].V == nil {
					continue
				}
				i, err := strconv.Atoi(*row.F[0].V)
				if err != nil || i < 0 || i >= len(sqls) {
					continue
				}
				if row.F[1].V == nil {
					continue // NULL, which scalarInt fails on: run on its own below
				}
				if v, err := strconv.ParseInt(strings.TrimSpace(*row.F[1].V), 10, 64); err == nil {
					m[sqls[i]] = scalarResult{v: v, ok: true}
					read[i] = true
				}
			}
			for i, s := range sqls {
				if !read[i] {
					n, ok := f.scalarIntUncached(r, s)
					m[s] = scalarResult{v: n, ok: ok}
				}
			}
			return
		}
	}
	half := len(sqls) / 2
	f.scalarGroup(r, sqls[:half], m)
	f.scalarGroup(r, sqls[half:], m)
}

// frozenNowKey is the request context's time of the front's clock
// (withFrozenNow).
type frozenNowKey struct{}

// withFrozenNow returns r with now as the time nowOf reads, so that the
// queries a request makes of the time (keptCompact's) are the same text
// when withScalars reads them first and when they are run.
func withFrozenNow(r *http.Request, now time.Time) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), frozenNowKey{}, now))
}

// nowOf is the front's clock, or the time withFrozenNow gave r.
func (f front) nowOf(r *http.Request) time.Time {
	if t, ok := r.Context().Value(frozenNowKey{}).(time.Time); ok {
		return t
	}
	return f.now()
}
