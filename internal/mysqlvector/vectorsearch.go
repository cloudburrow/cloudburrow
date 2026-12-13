package mysqlvector

import (
	"bytes"
	"encoding/json"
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
// IF(cloudsql_vector_first() <> 0 AND
// cloudsql_vector_note(mysql.cloudsql_vector_search(...), 1) <> 0, NULL,
// call). The server's function makes the decision; the loadable function
// counts it once per execution, at the first row, and returns 0, so the
// call's value is returned. cloudsql_vector_first() is 1 only at the
// first row of an execution, and mysqld stops an AND at its first false
// operand, so the stored function, which reads information_schema, runs
// once per execution, not for every row the block reads or every outer
// row of a correlated subquery (#2540: a correlated subquery over 1000
// rows inside a 1000-row query took minutes). mysqld 8.0.46 crashes when a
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
// in a block of one table takes that table. In a join, an unqualified
// column belongs to the one table that has a column of that name, as MySQL
// resolves it (#2515): the connector cannot see the schema, so it passes
// the column and the block's tables (then each outer block's) to the
// server's mysql.cloudsql_vector_search_in, which looks the column up in
// information_schema.COLUMNS; a column two tables both have is MySQL's
// own error 1052, "Column ... is ambiguous", which mysqld raises on the
// call before any row. A derived table or a common table expression has
// no index of its own, so a call on one falls back; one whose column list
// leaves the column out cannot have it. Google's docs
// (search-filter-vector-embeddings, read 2026-12-03) show the forms
// "ORDER BY approx_distance(...) LIMIT n" after FROM, with or without a
// WHERE filter, and "SELECT approx_distance(...) dist FROM t ORDER BY
// dist LIMIT n"; they show no join
// (UNVERIFIED, re-read 2026-12-03: how Cloud SQL picks the base table of
// an unqualified column in one). "More than one
// approx_distance call on the same base table" counts the calls each
// table has: each base table's first call carries the decision for that
// table; in a statement with a call the server resolves, the server
// counts them, and a later call's decision, 's', is not counted.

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
		opts, limit string
		target      vecTarget
	}
	var calls []call
	count := map[string]int{}
	runtime := false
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
			target := baseTable(toks, match, parent, ctes, lo, hi, g, args[0])
			key := target.DB + "\x00" + target.Table
			if target.Col != "" {
				// #2515: the server finds the table; each such call is
				// its own key here.
				key = fmt.Sprintf("\x01%d", len(calls))
				runtime = true
			}
			count[key]++
			opts := "NULL"
			if o := args[2]; len(o) > 0 && plainOptions(o) {
				opts = q[o[0].start:o[len(o)-1].end]
			}
			calls = append(calls, call{open: i, close: match[i+1], key: key, opts: opts,
				limit: blockLimit(toks, parent, lo, hi, g), target: target})
			i = match[i+1] - 1 // a call in another's arguments is not searched
		}
	}
	if len(calls) == 0 {
		return q, false
	}
	targets := ""
	if runtime {
		ts := make([]vecTarget, len(calls))
		for k, c := range calls {
			ts[k] = c.target
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(ts); err != nil {
			return q, false
		}
		targets = sqlString(strings.TrimSpace(buf.String()))
	}
	var b strings.Builder
	last := 0
	seen := map[string]bool{}
	for k, c := range calls {
		if seen[c.key] {
			continue
		}
		seen[c.key] = true
		start, end := toks[c.open].start, toks[c.close].end
		b.WriteString(q[last:start])
		if runtime {
			fmt.Fprintf(&b, "IF(cloudsql_vector_first() <> 0 AND cloudsql_vector_note(mysql.cloudsql_vector_search_in(DATABASE(), %s, %d, %s, %s), 1) <> 0, NULL, %s)", targets, k, c.opts, c.limit, q[start:end])
		} else {
			dbSQL, tableSQL := "NULL", "NULL"
			if c.target.DB != "" {
				dbSQL = sqlString(c.target.DB)
			}
			if c.target.Table != "" {
				tableSQL = sqlString(c.target.Table)
			}
			fmt.Fprintf(&b, "IF(cloudsql_vector_first() <> 0 AND cloudsql_vector_note(mysql.cloudsql_vector_search(DATABASE(), %s, %s, %s, %s, %d), 1) <> 0, NULL, %s)", dbSQL, tableSQL, c.opts, c.limit, count[c.key], q[start:end])
		}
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
// the statement, upper case, with the columns of an explicit column list
// (nil when it has none).
func cteNames(toks []sqlTok, match []int) map[string][]string {
	names := map[string][]string{}
	for i := 0; i < len(toks); i++ {
		if !toks[i].is("WITH") {
			continue
		}
		j := i + 1
		if j < len(toks) && toks[j].is("RECURSIVE") {
			j++
		}
		for j < len(toks) && toks[j].nameLike() {
			name := strings.ToUpper(toks[j].word())
			names[name] = nil
			j++
			if j < len(toks) && toks[j].punct('(') && match[j] > 0 {
				names[name] = nameList(toks, match, j)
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

// nameList reads the names of the column list whose ( is at token o;
// nil when it is not a plain list of names.
func nameList(toks []sqlTok, match []int, o int) []string {
	cols := []string{}
	for j := o + 1; j < match[o]; j++ {
		if (j-o)%2 == 1 && toks[j].nameLike() {
			cols = append(cols, toks[j].word())
		} else if (j-o)%2 == 0 && toks[j].punct(',') {
			continue
		} else {
			return nil
		}
	}
	return cols
}

// tableRef is one table of a FROM clause.
type tableRef struct {
	db, name, alias string
	base            bool     // a base table: not derived, not a CTE
	cols            []string // a derived table's or CTE's columns, when its column list names them
	open            int      // a derived table's ( token
	lateral         bool     // a LATERAL derived table
	lo, hi          int      // a base table's tokens, name to its alias and index hints (#2666)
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
func tableRefs(toks []sqlTok, match, parent []int, ctes map[string][]string, i, hi, g int) []tableRef {
	var refs []tableRef
	lateral := false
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
			lateral = true
			i++
			continue
		case t.punct('(') && match[i] > 0:
			if !isSubquery(toks, i) {
				// Parenthesised joins.
				refs = append(refs, tableRefs(toks, match, parent, ctes, i+1, match[i], i)...)
				i = match[i] + 1
				continue
			}
			ref := tableRef{open: i, lateral: lateral}
			lateral = false
			i = match[i] + 1
			i = readAlias(toks, at, i, &ref)
			if ref.alias != "" && at(i) && toks[i].punct('(') && match[i] > 0 {
				ref.cols = nameList(toks, match, i) // its column list
				i = match[i] + 1
			}
			refs = append(refs, ref)
			continue
		case t.nameLike():
			ref := tableRef{name: t.word(), base: true, lo: i}
			i++
			if at(i+1) && toks[i].punct('.') && toks[i+1].nameLike() {
				ref.db, ref.name = ref.name, toks[i+1].word()
				i += 2
			}
			if cols, ok := ctes[strings.ToUpper(ref.name)]; ref.db == "" && ok {
				ref.base, ref.cols = false, cols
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
			ref.hi = i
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

// vecTarget is the base table of an approx_distance call, as the
// server's decision takes it: DB ("" for the session's) and Table ("" when
// it is not a base table), or, for an unqualified column that more than
// one table of its block could have (#2515), Col and the Scopes the server
// looks it up in.
type vecTarget struct {
	DB     string     `json:"d,omitempty"`
	Table  string     `json:"t,omitempty"`
	Col    string     `json:"c,omitempty"`
	Scopes []vecScope `json:"s,omitempty"`
}

// vecScope is one query block's tables, for the column lookup: its base
// tables, and whether it also has a derived table or a CTE, whose columns
// the server cannot look up.
type vecScope struct {
	Base    []vecTable `json:"b"`
	Derived int        `json:"x,omitempty"`
}

// vecTable is one base table of a scope.
type vecTable struct {
	DB    string `json:"d,omitempty"`
	Table string `json:"t"`
}

// blockRefs reads the FROM clause (or UPDATE's table list) of the block
// [lo, hi) of group g; nil when it has none.
func blockRefs(toks []sqlTok, match, parent []int, ctes map[string][]string, lo, hi, g int) []tableRef {
	for j := lo; j < hi; j++ {
		if parent[j] != g {
			continue
		}
		if toks[j].is("FROM") || toks[j].is("UPDATE") {
			start := j + 1
			for start < hi && (toks[start].is("LOW_PRIORITY") || toks[start].is("IGNORE")) {
				start++
			}
			return tableRefs(toks, match, parent, ctes, start, hi, g)
		}
	}
	return nil
}

// mayHave reports whether r can have column col: a base table or a
// derived table may, unless its column list leaves col out.
func (r tableRef) mayHave(col string) bool {
	if r.base || r.cols == nil {
		return true
	}
	for _, c := range r.cols {
		if strings.EqualFold(c, col) {
			return true
		}
	}
	return false
}

// scopeOf gives a block's tables as a lookup scope for column col.
func scopeOf(refs []tableRef, col string) vecScope {
	s := vecScope{Base: []vecTable{}}
	for _, r := range refs {
		switch {
		case r.base && r.db == "" && strings.EqualFold(r.name, "DUAL"):
			// FROM DUAL: no table.
		case r.base:
			s.Base = append(s.Base, vecTable{DB: r.db, Table: r.name})
		case r.mayHave(col):
			s.Derived = 1
		}
	}
	return s
}

// baseTable gives the base table of the column a call's first argument
// names, in the block [lo, hi) of group g. A qualified column takes the
// table its qualifier names. An unqualified one in a block of one table
// takes that table; in a block of more than one (a join, #2515) it takes
// the table that has a column of that name, which only the server knows:
// MySQL looks a column up in the block's own tables, then in each outer
// block's, and refuses one that two tables of a block both have ("Column
// ... is ambiguous", 1052). So the target names the column and those
// scopes, innermost first.
func baseTable(toks []sqlTok, match, parent []int, ctes map[string][]string, lo, hi, g int, col []sqlTok) vecTarget {
	refs := blockRefs(toks, match, parent, ctes, lo, hi, g)
	if refs == nil {
		return vecTarget{}
	}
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
	pick := func(r tableRef) vecTarget {
		if !r.base {
			return vecTarget{}
		}
		return vecTarget{DB: r.db, Table: r.name}
	}
	switch len(parts) {
	case 1:
		// The tables that can have the column: a derived table or CTE
		// whose column list leaves it out cannot.
		var may []tableRef
		for _, r := range refs {
			if r.mayHave(parts[0]) {
				may = append(may, r)
			}
		}
		// In a subquery, a column no table of the block has is an outer
		// block's (a correlated reference, #2520): only the server can
		// tell, so a block of one base table, or of none that can have
		// it, goes to the server too when an outer block it sees has a
		// table.
		outer := outerBlocks(toks, match, parent, ctes, g)
		seen := false
		for _, o := range outer {
			if s := scopeOf(o, parts[0]); len(s.Base) > 0 || s.Derived > 0 {
				seen = true
			}
		}
		if len(may) == 1 && !(seen && may[0].base) {
			return pick(may[0])
		}
		if len(may) > 1 || seen {
			t := vecTarget{Col: parts[0], Scopes: []vecScope{scopeOf(refs, parts[0])}}
			for _, o := range outer {
				t.Scopes = append(t.Scopes, scopeOf(o, parts[0]))
			}
			return t
		}
		if len(may) == 0 {
			return vecTarget{}
		}
	case 2, 3:
		// A qualifier names a table of the block, else of the innermost
		// outer block it sees that has it (#2520).
		for _, rs := range append([][]tableRef{refs}, outerBlocks(toks, match, parent, ctes, g)...) {
			if r, ok := qualifiedRef(rs, parts); ok {
				return pick(r)
			}
		}
		return vecTarget{}
	}
	for _, r := range refs {
		if r.base {
			return pick(r)
		}
	}
	return vecTarget{}
}

// qualifiedRef finds the table a column's qualifier (parts without the
// column's own name) names among refs: an alias, else an unaliased
// table's name, or db.table.
func qualifiedRef(refs []tableRef, parts []string) (tableRef, bool) {
	if len(parts) == 2 {
		for _, r := range refs {
			if r.alias != "" && strings.EqualFold(r.alias, parts[0]) {
				return r, true
			}
		}
		for _, r := range refs {
			if r.alias == "" && strings.EqualFold(r.name, parts[0]) {
				return r, true
			}
		}
		return tableRef{}, false
	}
	for _, r := range refs {
		if r.alias == "" && strings.EqualFold(r.db, parts[0]) && strings.EqualFold(r.name, parts[1]) {
			return r, true
		}
	}
	return tableRef{}, false
}

// outerBlocks gives the tables of each outer block the block of group g
// sees, innermost first, as MySQL resolves an outer reference: a
// subquery sees its enclosing block's tables; a derived table does not
// see the tables of the FROM clause it is in, unless it is LATERAL, and
// then only those before it, but does see the blocks around that one
// (MySQL 8.0.14 and later); a parenthesised SELECT of a UNION sees no
// other SELECT's tables. A block without FROM adds nothing.
func outerBlocks(toks []sqlTok, match, parent []int, ctes map[string][]string, g int) [][]tableRef {
	var out [][]tableRef
	for o := g; o >= 0; {
		olo, ohi, og := queryBlock(toks, match, parent, o)
		refs := blockRefs(toks, match, parent, ctes, olo, ohi, og)
		switch k, lateral := derivedIn(match, parent, refs, o); {
		case k < 0:
			if refs != nil {
				out = append(out, refs)
			}
		case lateral:
			out = append(out, refs[:k:k])
		}
		o = og
	}
	return out
}

// derivedIn gives the index in refs of the derived table whose ( is at
// token o, and whether it is LATERAL; -1 when it is not one of refs. A
// subquery in extra parentheses, ((SELECT ...)), counts by its outermost
// one.
func derivedIn(match, parent []int, refs []tableRef, o int) (int, bool) {
	for {
		for k, r := range refs {
			if !r.base && r.open == o && o > 0 {
				return k, r.lateral
			}
		}
		p := parent[o]
		if p < 0 || p != o-1 || match[p] != match[o]+1 {
			return -1, false
		}
		o = p
	}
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
