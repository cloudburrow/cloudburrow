package spannerfront

// Query insights' Recommendation column (#2388 round 2): the index
// advisor's recommendation for a query, as Google's index-advisor page
// describes it (re-read 2026-12-02,
// <https://docs.cloud.google.com/spanner/docs/index-advisor>): "Spanner
// analyzes your queries to determine if they can benefit from improved
// indexes", recommends only CREATE INDEX and ALTER INDEX statements, and
// shows a recommendation "only ... if it provides a noticeable performance
// benefit".
//
// CloudBurrow's advisor is the front's plan builder's view of the query:
// a query on one table whose WHERE compares columns with a constant or a
// parameter (=, <, <=, >, >=), where neither the primary key nor an index
// starts with one of them, so its plan scans the whole table. It
// recommends an index on the compared columns (the equalities first, then
// one range), storing the other columns the query selects, and shows it
// when the query's sampled plans scanned at least twice the rows they
// returned, and at least advisorMinScanned rows. Google does not publish
// its advisor's rules, the index's name, or when STORING is recommended:
// UNVERIFIED (docs re-read 2026-12-02).

import (
	"fmt"
	"regexp"
	"strings"
)

// advisorMinScanned is the fewest rows a sampled plan scans before the
// advisor counts an index as a noticeable benefit.
const advisorMinScanned = 10

// indexAdvice is the DDL the advisor recommends for sql on sc, or nil.
func indexAdvice(sql string, sc *planSchema) []string {
	if sc == nil {
		return nil
	}
	_, stmt, err := parseStatementSQL(sql, sc.pg)
	if err != nil || stmt.query == nil || len(stmt.query.with) > 0 {
		return nil
	}
	body := stmt.query.body
	if body == nil || body.op != "" || body.sel == nil {
		return nil
	}
	sel := body.sel
	f := sel.from
	if f == nil || f.kind != fromTable || sel.where == nil || f.hints["FORCE_INDEX"] != "" {
		return nil
	}
	tname := strings.Join(f.name, ".")
	t := sc.table(tname)
	if t == nil {
		return nil
	}
	alias := f.alias
	if alias == "" {
		alias = f.name[len(f.name)-1]
	}
	column := func(e *sqlExpr) string {
		if e == nil || e.kind != exCol {
			return ""
		}
		var name string
		switch len(e.path) {
		case 1:
			name = e.path[0]
		case 2:
			if !strings.EqualFold(e.path[0], alias) {
				return ""
			}
			name = e.path[1]
		default:
			return ""
		}
		for _, c := range t.cols {
			if strings.EqualFold(c, name) {
				return c
			}
		}
		return ""
	}
	constant := func(e *sqlExpr) bool { return e != nil && (e.kind == exLit || e.kind == exParam) }
	var eq, rng []string
	var conj func(e *sqlExpr)
	conj = func(e *sqlExpr) {
		if e == nil || e.kind != exBinary || len(e.args) != 2 {
			return
		}
		if e.op == "AND" {
			conj(e.args[0])
			conj(e.args[1])
			return
		}
		c := column(e.args[0])
		if c == "" || !constant(e.args[1]) {
			c = column(e.args[1])
			if c == "" || !constant(e.args[0]) {
				return
			}
		}
		switch e.op {
		case "=":
			eq = appendNew(eq, c)
		case "<", "<=", ">", ">=":
			rng = appendNew(rng, c)
		}
	}
	conj(sel.where)
	if len(eq) == 0 && len(rng) == 0 {
		return nil
	}
	compared := append(append([]string(nil), eq...), rng...)
	leads := func(name string) bool {
		for _, c := range compared {
			if strings.EqualFold(c, name) {
				return true
			}
		}
		return false
	}
	// a seek on the primary key or an index already serves it
	if len(t.pk) > 0 && leads(t.pk[0].name) {
		return nil
	}
	for _, ix := range sc.indexes {
		if strings.EqualFold(ix.table, t.name) && len(ix.keys) > 0 && leads(ix.keys[0].name) {
			return nil
		}
	}
	keys := append([]string(nil), eq...)
	for _, c := range rng {
		if !containsFold(keys, c) {
			keys = append(keys, c)
			break
		}
	}
	// the columns the query selects that the index's key and the primary
	// key do not hold (SELECT * reads them back from the table)
	var storing []string
	star := false
	for _, it := range sel.list {
		if it.e != nil && it.e.kind == exStar {
			star = true
			continue
		}
		if c := column(it.e); c != "" && !containsFold(keys, c) && !isKeyCol(t, c) {
			storing = appendNew(storing, c)
		}
	}
	if star {
		storing = nil
	}
	name := "IDX_" + t.name + "_" + strings.Join(keys, "_")
	if sc.pg {
		name = strings.ToLower(name)
	}
	for i, base := 2, name; sc.index(name) != nil; i++ {
		name = fmt.Sprintf("%s_%d", base, i)
	}
	quote := func(s string) string { return advisorIdent(s, sc.pg) }
	qcols := func(cs []string) string {
		out := make([]string, len(cs))
		for i, c := range cs {
			out[i] = quote(c)
		}
		return strings.Join(out, ", ")
	}
	ddl := "CREATE INDEX " + quote(name) + " ON " + advisorTable(t.name, sc.pg) + "(" + qcols(keys) + ")"
	if len(storing) > 0 {
		if sc.pg {
			ddl += " INCLUDE (" + qcols(storing) + ")"
		} else {
			ddl += " STORING (" + qcols(storing) + ")"
		}
	}
	return []string{ddl}
}

func appendNew(s []string, v string) []string {
	if containsFold(s, v) {
		return s
	}
	return append(s, v)
}

func containsFold(s []string, v string) bool {
	for _, x := range s {
		if strings.EqualFold(x, v) {
			return true
		}
	}
	return false
}

func isKeyCol(t *planTable, c string) bool {
	for _, k := range t.pk {
		if strings.EqualFold(k.name, c) {
			return true
		}
	}
	return false
}

var plainIdent = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// advisorIdent is an identifier as the dialect writes it: quoted only
// when it is not a plain one (or, in PostgreSQL, has upper case), as a
// person writes the DDL.
func advisorIdent(s string, pg bool) string {
	if pg {
		if plainIdent.MatchString(s) && s == strings.ToLower(s) {
			return s
		}
		return quoteIdent(s, true)
	}
	if plainIdent.MatchString(s) {
		return s
	}
	return quoteIdent(s, false)
}

// advisorTable is a table's name, a schema-qualified one part by part.
func advisorTable(name string, pg bool) string {
	parts := strings.Split(name, ".")
	for i, p := range parts {
		parts[i] = advisorIdent(p, pg)
	}
	return strings.Join(parts, ".")
}

// noticeable says whether a sampled plan shows the benefit the advisor
// asks for: it scanned at least advisorMinScanned rows and twice the rows
// it returned.
func noticeable(scanned, returned int64) bool {
	return scanned >= advisorMinScanned && scanned >= 2*returned
}
