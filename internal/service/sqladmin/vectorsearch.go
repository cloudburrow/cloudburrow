package sqladmin

import (
	"fmt"
	"regexp"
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
// The connector wraps the statement's first approx_distance call in
// IF(cloudsql_vector_note(mysql.cloudsql_vector_search(...), warn) <> 0,
// NULL, call). The server's function makes the decision; the loadable
// function counts it once per execution, at the first row, and returns
// 0, so the call's value is returned. mysqld 8.0.46 crashes when a
// subquery or a DETERMINISTIC stored function is an argument of a
// loadable function. A stored function's SIGNAL of a warning does not
// reach the client, so the loadable function pushes the fallback's
// warning itself through mysqld's push_warning (#2469), in a query only.
// CloudBurrow searches exactly either way. UNVERIFIED (re-read 2026-12-03): the status variable's
// capitalisation and the warning's wording and code (1105), which Google
// does not document; the optimizer's own choice of KNN is not made here.

var (
	approxCall  = regexp.MustCompile(`(?i)\bapprox_distance\s*\(`)
	approxFrom  = regexp.MustCompile(`(?is)\bFROM\s+` + vectorIdent + `(?:\s*\.\s*` + vectorIdent + `)?`)
	approxLimit = regexp.MustCompile(`(?i)\bLIMIT\s+(\?|[0-9]+)(?:\s*(,|OFFSET)\s*(\?|[0-9]+))?`)
	approxOpts  = regexp.MustCompile(`^\s*('(?:[^'\\]|''|\\.)*')\s*$`)
)

// rewriteApproxDistance wraps q's first approx_distance call in the
// search decision; ok is false when q has none in its code.
func rewriteApproxDistance(q string, code []bool) (string, bool) {
	var calls [][]int
	for _, loc := range approxCall.FindAllStringIndex(q, -1) {
		if code[loc[0]] {
			calls = append(calls, loc)
		}
	}
	if len(calls) == 0 {
		return q, false
	}
	open := calls[0][1] - 1
	args, end := callArgs(q, code, open)
	if end < 0 || len(args) != 3 {
		// Not a call this rewrites; approx_distance itself refuses a
		// wrong argument count.
		return q, false
	}
	db, table := "NULL", "NULL"
	for _, m := range approxFrom.FindAllStringSubmatchIndex(q, -1) {
		if m[0] < calls[0][0] || !code[m[0]] {
			continue
		}
		if m[4] >= 0 {
			db, table = sqlString(unquoteIdent(q[m[2]:m[3]])), sqlString(unquoteIdent(q[m[4]:m[5]]))
		} else {
			table = sqlString(unquoteIdent(q[m[2]:m[3]]))
		}
		break
	}
	limit := "NULL"
	for _, m := range approxLimit.FindAllStringSubmatchIndex(q, -1) {
		if !code[m[0]] {
			continue
		}
		n := q[m[2]:m[3]]
		if m[4] >= 0 && strings.EqualFold(q[m[4]:m[5]], ",") {
			n = q[m[6]:m[7]]
		}
		if n == "?" {
			// A placeholder's value is not known here: within the limit.
			n = "-1"
		}
		limit = n
	}
	opts := "NULL"
	if m := approxOpts.FindStringSubmatch(args[2]); m != nil {
		opts = m[1]
	}
	warn := 0
	if approxQuery(q, code) {
		warn = 1
	}
	decision := fmt.Sprintf("IF(cloudsql_vector_note(mysql.cloudsql_vector_search(DATABASE(), %s, %s, %s, %s, %d), %d) <> 0, NULL, ", db, table, opts, limit, len(calls), warn)
	return q[:calls[0][0]] + decision + q[calls[0][0]:end+1] + ")" + q[end+1:], true
}

// approxQuery reports whether q is a query (SELECT, WITH, TABLE, VALUES
// or a parenthesised one), whose fallback warning the server pushes
// (#2469); a data change's is not, as a strict sql_mode would make it an
// error.
func approxQuery(q string, code []bool) bool {
	for i := 0; i < len(q); i++ {
		if !code[i] || q[i] == ' ' || q[i] == '\t' || q[i] == '\n' || q[i] == '\r' {
			continue
		}
		if q[i] == '(' {
			return true
		}
		rest := strings.ToUpper(q[i:])
		for _, kw := range []string{"SELECT", "WITH", "TABLE", "VALUES"} {
			if strings.HasPrefix(rest, kw) && (len(rest) == len(kw) || !isIdentByte(rest[len(kw)])) {
				return true
			}
		}
		return false
	}
	return false
}

func isIdentByte(c byte) bool {
	return c == '_' || c == '$' || (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

// callArgs splits the arguments of the call whose '(' is at open, at its
// top-level commas in code, and returns them with the index of its ')';
// end is -1 when the call is not closed.
func callArgs(q string, code []bool, open int) (args []string, end int) {
	depth, start := 0, open+1
	for i := open; i < len(q); i++ {
		if !code[i] {
			continue
		}
		switch q[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return append(args, q[start:i]), i
			}
		case ',':
			if depth == 1 {
				args = append(args, q[start:i])
				start = i + 1
			}
		}
	}
	return nil, -1
}
