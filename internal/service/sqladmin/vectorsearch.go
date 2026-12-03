package sqladmin

import (
	"fmt"
	"strings"
)

// Cloud SQL for MySQL's ANN search and its KNN fallback (#2463), as
// docs.cloud.google.com/sql/docs/mysql/search-filter-vector-embeddings
// gives them (read 2026-12-03): "an ANN search falls back to a KNN
// search" when "There's no vector index on the base table", the index
// "uses a different distance measure from the distance_measure
// parameter", "The LIMIT specified is greater than 10000", "There is no
// LIMIT specified" or "The current query involves more than one
// approx_distance call on the same base table"; each case is counted in
// the status variable that SHOW global status LIKE
// '%cloudsql_vector_knn_fallback%' shows and "push[es] a warning to the
// client indicating that exact search was performed and the reason why".
// An ANN search counts in the index's QUERIES ("Number of ANN queries on
// this index since server start", information-schema).
//
// The connector wraps the first approx_distance call on each base table in
// IF(cloudsql_vector_note(mysql.cloudsql_vector_search(...), 1) <> 0,
// NULL, call). The server's function makes the decision; the loadable
// function counts it once per execution, at the first row, and returns
// 0, so the call's value is returned. mysqld 8.0.46 crashes when a
// subquery or a DETERMINISTIC stored function is an argument of a
// loadable function. A stored function's SIGNAL of a warning does not
// reach the client, so the loadable function pushes the fallback's
// warning itself through mysqld's push_warning (#2469): "All of these
// cases push a warning to the client", so a data change that searches
// (INSERT ... SELECT, UPDATE ... ORDER BY, CREATE TABLE ... AS SELECT)
// pushes it too (#2474). Its code, 1105 (ER_UNKNOWN_ERROR), is not one of
// those mysqld's strict sql_mode raises to an error (its
// Strict_error_handler's list: truncations, out-of-range values,
// division by zero, ...), so the statement succeeds with the warning, as
// a query does. CloudBurrow searches exactly either way. UNVERIFIED (re-read 2026-12-03): the status variable's
// capitalisation and the warning's wording and code (1105), which Google
// does not document; the optimizer's own choice of KNN is not made here.

// The connector finds each call's base table and LIMIT from the
// statement's tokens (vectorlex.go), not from its text (#2509): the table
// is the one the call's first argument, the embedding column, belongs to,
// in the FROM clause (or UPDATE's table list) of the query block the call
// is in, whether the call is in the select list, WHERE or ORDER BY, a
// subquery's block, a derived table's or one side of a UNION. A column
// qualified by a table name or alias takes that table; an unqualified one
// takes the block's first base table. A derived table or a common table
// expression has no index of its own, so a call on one falls back. Google's
// docs (search-filter-vector-embeddings, read 2026-12-03) show the forms
// "ORDER BY approx_distance(...) LIMIT n" after FROM, with or without a
// WHERE filter, and "SELECT approx_distance(...) dist FROM t ORDER BY
// dist LIMIT n"; they show no join
// (UNVERIFIED, re-read 2026-12-03: how Cloud SQL picks the base table of
// an unqualified column in one). "More than one
// approx_distance call on the same base table" counts the calls each
// table has: each base table's first call carries the decision for that
// table.

// rewriteApproxDistance wraps the first approx_distance call of each base
// table in q in the search decision; ok is false when q has no call in
// its code.
func rewriteApproxDistance(q string) (string, bool) {
	toks := lexSQL(q)
	if len(toks) == 0 {
		return q, false
	}
	match := matchParens(toks)
	parent := parentGroups(toks, match)
	ctes := cteNames(toks, match)
	type call struct {
		open, close int // token indexes of its ( and )
		key         string
		decision    string
	}
	var calls []call
	count := map[string]int{}
	for i := 0; i+1 < len(toks); i++ {
		if toks[i].word() != "" && strings.EqualFold(toks[i].word(), "approx_distance") && toks[i].kind != tokString &&
			toks[i+1].punct('(') && match[i+1] > 0 && (i == 0 || !toks[i-1].punct('.')) {
			args := splitArgs(toks, match, i+1)
			if len(args) != 3 {
				// Not a call this rewrites; approx_distance itself
				// refuses a wrong argument count.
				continue
			}
			lo, hi, g := queryBlock(toks, match, parent, i)
			db, table := baseTable(toks, match, parent, ctes, lo, hi, g, args[0])
			key := db + "\x00" + table
			count[key]++
			opts := "NULL"
			if o := args[2]; len(o) > 0 && plainOptions(o) {
				opts = q[o[0].start:o[len(o)-1].end]
			}
			dbSQL, tableSQL := "NULL", "NULL"
			if db != "" {
				dbSQL = sqlString(db)
			}
			if table != "" {
				tableSQL = sqlString(table)
			}
			calls = append(calls, call{open: i, close: match[i+1], key: key,
				decision: fmt.Sprintf("DATABASE(), %s, %s, %s, %s", dbSQL, tableSQL, opts, blockLimit(toks, parent, lo, hi, g))})
			i = match[i+1] - 1 // a call in another's arguments is not searched
		}
	}
	if len(calls) == 0 {
		return q, false
	}
	var b strings.Builder
	last := 0
	seen := map[string]bool{}
	for _, c := range calls {
		if seen[c.key] {
			continue
		}
		seen[c.key] = true
		start, end := toks[c.open].start, toks[c.close].end
		b.WriteString(q[last:start])
		fmt.Fprintf(&b, "IF(cloudsql_vector_note(mysql.cloudsql_vector_search(%s, %d), 1) <> 0, NULL, %s)", c.decision, count[c.key], q[start:end])
		last = end
	}
	b.WriteString(q[last:])
	return b.String(), true
}

// matchParens maps each ( to its ) and each ) to its (; -1 when unmatched.
func matchParens(toks []sqlTok) []int {
	m := make([]int, len(toks))
	var stack []int
	for i, t := range toks {
		m[i] = -1
		switch {
		case t.punct('('):
			stack = append(stack, i)
		case t.punct(')') && len(stack) > 0:
			o := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			m[o], m[i] = i, o
		}
	}
	return m
}

// parentGroups gives each token the index of the ( of the innermost
// group around it, or -1 at the top level; a paren's own group is the
// one around it.
func parentGroups(toks []sqlTok, match []int) []int {
	p := make([]int, len(toks))
	var stack []int
	for i, t := range toks {
		if t.punct(')') && match[i] >= 0 && len(stack) > 0 {
			stack = stack[:len(stack)-1]
		}
		p[i] = -1
		if len(stack) > 0 {
			p[i] = stack[len(stack)-1]
		}
		if t.punct('(') && match[i] >= 0 {
			stack = append(stack, i)
		}
	}
	return p
}

// isSubquery reports whether the group opened at o is a query: its first
// token, past any further (, starts one.
func isSubquery(toks []sqlTok, o int) bool {
	for j := o + 1; j < len(toks); j++ {
		if toks[j].punct('(') {
			continue
		}
		return toks[j].is("SELECT") || toks[j].is("WITH") || toks[j].is("VALUES") || toks[j].is("TABLE")
	}
	return false
}

// queryBlock gives the token range [lo, hi) of the query block token i is
// in: its innermost enclosing subquery or the statement, narrowed to the
// SELECT of a UNION, EXCEPT or INTERSECT, and to one statement of several;
// g is the ( of the subquery, or -1.
func queryBlock(toks []sqlTok, match, parent []int, i int) (lo, hi, g int) {
	g = parent[i]
	for g >= 0 && !isSubquery(toks, g) {
		g = parent[g]
	}
	lo, hi = 0, len(toks)
	if g >= 0 {
		lo, hi = g+1, match[g]
	}
	for j := lo; j < hi; j++ {
		if parent[j] != g {
			continue
		}
		t := toks[j]
		if t.punct(';') || t.is("UNION") || t.is("EXCEPT") || t.is("INTERSECT") {
			if j < i {
				lo = j + 1
			} else {
				hi = j
				break
			}
		}
	}
	return lo, hi, g
}

// splitArgs splits the arguments of the call whose ( is at token o.
func splitArgs(toks []sqlTok, match []int, o int) [][]sqlTok {
	c := match[o]
	if c == o+1 {
		return nil
	}
	var args [][]sqlTok
	start, depth := o+1, 0
	for j := o + 1; j < c; j++ {
		switch {
		case toks[j].punct('('):
			depth++
		case toks[j].punct(')'):
			depth--
		case toks[j].punct(',') && depth == 0:
			args = append(args, toks[start:j])
			start = j + 1
		}
	}
	return append(args, toks[start:c])
}

// plainOptions reports whether an options argument can be evaluated a
// second time in the decision: string literals (with an introducer) and
// user variables, never a placeholder, whose value is not known here.
func plainOptions(arg []sqlTok) bool {
	for _, t := range arg {
		switch {
		case t.kind == tokString, t.kind == tokVar:
		case t.kind == tokIdent && strings.HasPrefix(t.text, "_"):
		default:
			return false
		}
	}
	return true
}

// cteNames lists the names WITH gives common table expressions anywhere in
// the statement, upper case.
func cteNames(toks []sqlTok, match []int) map[string]bool {
	names := map[string]bool{}
	for i := 0; i < len(toks); i++ {
		if !toks[i].is("WITH") {
			continue
		}
		j := i + 1
		if j < len(toks) && toks[j].is("RECURSIVE") {
			j++
		}
		for j < len(toks) && toks[j].nameLike() {
			names[strings.ToUpper(toks[j].word())] = true
			j++
			if j < len(toks) && toks[j].punct('(') && match[j] > 0 {
				j = match[j] + 1 // its column list
			}
			if j < len(toks) && toks[j].is("AS") {
				j++
			}
			if j < len(toks) && toks[j].punct('(') && match[j] > 0 {
				j = match[j] + 1
			}
			if j < len(toks) && toks[j].punct(',') {
				j++
				continue
			}
			break
		}
	}
	return names
}

// tableRef is one table of a FROM clause.
type tableRef struct {
	db, name, alias string
	base            bool // a base table: not derived, not a CTE
}

// stopWords end a table list.
var stopWords = map[string]bool{"WHERE": true, "GROUP": true, "HAVING": true, "ORDER": true, "LIMIT": true, "WINDOW": true,
	"UNION": true, "EXCEPT": true, "INTERSECT": true, "FOR": true, "LOCK": true, "INTO": true, "SET": true, "PROCEDURE": true,
	"QUALIFY": true}

// joinWords join two tables, or end the one before them.
var joinWords = map[string]bool{"JOIN": true, "INNER": true, "CROSS": true, "LEFT": true, "RIGHT": true, "OUTER": true,
	"NATURAL": true, "STRAIGHT_JOIN": true, "FULL": true}

// notAlias are the words that can follow a table name without being its
// alias.
var notAlias = map[string]bool{"ON": true, "USING": true, "PARTITION": true, "USE": true, "FORCE": true, "IGNORE": true, "AS": true}

// tableRefs reads the table list that starts at token i, at the depth of
// group g, up to hi.
func tableRefs(toks []sqlTok, match, parent []int, ctes map[string]bool, i, hi, g int) []tableRef {
	var refs []tableRef
	at := func(j int) bool { return j < hi && parent[j] == g }
	for at(i) {
		t := toks[i]
		if t.kind == tokIdent && stopWords[strings.ToUpper(t.text)] {
			break
		}
		switch {
		case t.punct(',') || (t.kind == tokIdent && joinWords[strings.ToUpper(t.text)]):
			i++
			continue
		case t.is("ON"):
			// The join condition, up to the next join or the list's end.
			for i++; at(i); i++ {
				w := strings.ToUpper(toks[i].text)
				if toks[i].punct(',') || (toks[i].kind == tokIdent && (joinWords[w] || stopWords[w])) {
					break
				}
			}
			continue
		case t.is("USING") || t.is("PARTITION"):
			i++
			if at(i) && toks[i].punct('(') {
				i = match[i] + 1
			}
			continue
		case t.is("LATERAL"):
			i++
			continue
		case t.punct('(') && match[i] > 0:
			if !isSubquery(toks, i) {
				// Parenthesised joins.
				refs = append(refs, tableRefs(toks, match, parent, ctes, i+1, match[i], i)...)
				i = match[i] + 1
				continue
			}
			ref := tableRef{}
			i = match[i] + 1
			i = readAlias(toks, at, i, &ref)
			refs = append(refs, ref)
			continue
		case t.nameLike():
			ref := tableRef{name: t.word(), base: true}
			i++
			if at(i+1) && toks[i].punct('.') && toks[i+1].nameLike() {
				ref.db, ref.name = ref.name, toks[i+1].word()
				i += 2
			}
			if ref.db == "" && ctes[strings.ToUpper(ref.name)] {
				ref.base = false
			}
			if at(i) && toks[i].is("PARTITION") {
				i++
				if at(i) && toks[i].punct('(') {
					i = match[i] + 1
				}
			}
			i = readAlias(toks, at, i, &ref)
			// Index hints: USE|FORCE|IGNORE INDEX|KEY [FOR ...] (...).
			for at(i) && (toks[i].is("USE") || toks[i].is("FORCE") || toks[i].is("IGNORE")) {
				for i++; at(i) && !toks[i].punct('('); i++ {
				}
				if at(i) {
					i = match[i] + 1
				}
				if at(i) && toks[i].punct(',') && at(i+1) && (toks[i+1].is("USE") || toks[i+1].is("FORCE") || toks[i+1].is("IGNORE")) {
					i++
				}
			}
			refs = append(refs, ref)
			continue
		default:
			i++
		}
	}
	return refs
}

// readAlias reads an optional [AS] alias at token i.
func readAlias(toks []sqlTok, at func(int) bool, i int, ref *tableRef) int {
	if at(i) && toks[i].is("AS") {
		i++
	}
	if at(i) && toks[i].nameLike() {
		w := strings.ToUpper(toks[i].text)
		if toks[i].kind != tokIdent || !(stopWords[w] || joinWords[w] || notAlias[w]) {
			ref.alias = toks[i].word()
			i++
		}
	}
	return i
}

// baseTable gives the database ("" for the session's) and table ("" when
// it is not a base table, or not known) of the column a call's first
// argument names, in the block [lo, hi) of group g.
func baseTable(toks []sqlTok, match, parent []int, ctes map[string]bool, lo, hi, g int, col []sqlTok) (db, table string) {
	start := -1
	for j := lo; j < hi; j++ {
		if parent[j] != g {
			continue
		}
		if toks[j].is("FROM") || (toks[j].is("UPDATE") && start < 0) {
			start = j + 1
			for start < hi && (toks[start].is("LOW_PRIORITY") || toks[start].is("IGNORE")) {
				start++
			}
			break
		}
	}
	if start < 0 {
		return "", ""
	}
	refs := tableRefs(toks, match, parent, ctes, start, hi, g)
	// The column's qualifier: a.b or a.b.c.
	var parts []string
	for k, t := range col {
		if k%2 == 0 && t.nameLike() {
			parts = append(parts, t.word())
		} else if k%2 == 1 && t.punct('.') {
			continue
		} else {
			parts = nil
			break
		}
	}
	if len(col)%2 == 0 {
		parts = nil
	}
	pick := func(r tableRef) (string, string) {
		if !r.base {
			return "", ""
		}
		return r.db, r.name
	}
	switch len(parts) {
	case 2:
		for _, r := range refs {
			if r.alias != "" && strings.EqualFold(r.alias, parts[0]) {
				return pick(r)
			}
		}
		for _, r := range refs {
			if r.alias == "" && strings.EqualFold(r.name, parts[0]) {
				return pick(r)
			}
		}
		return "", ""
	case 3:
		for _, r := range refs {
			if r.alias == "" && strings.EqualFold(r.db, parts[0]) && strings.EqualFold(r.name, parts[1]) {
				return pick(r)
			}
		}
		return "", ""
	}
	for _, r := range refs {
		if r.base {
			return r.db, r.name
		}
	}
	return "", ""
}

// blockLimit gives the row count of the block's LIMIT as SQL: NULL when
// it has none, -1 for a placeholder, whose value is not known here.
func blockLimit(toks []sqlTok, parent []int, lo, hi, g int) string {
	limit := "NULL"
	for j := lo; j < hi; j++ {
		if parent[j] != g || !toks[j].is("LIMIT") || j+1 >= hi {
			continue
		}
		n := toks[j+1]
		if j+3 < hi && toks[j+2].punct(',') {
			n = toks[j+3] // LIMIT offset, count
		}
		switch n.kind {
		case tokParam:
			limit = "-1"
		case tokNumber:
			limit = n.text
		}
	}
	return limit
}
