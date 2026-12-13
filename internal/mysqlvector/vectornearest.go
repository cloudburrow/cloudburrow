package mysqlvector

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
)

// Cloud SQL for MySQL's Preview ANN predicate, NEAREST(column) TO
// (vector[, 'options']) (#2666), as docs.cloud.google.com/sql/docs/mysql/work-with-vectors-preview
// gives it (read 2026-12-13):
//
//	SELECT title FROM books WHERE NEAREST(embedding) TO (string_to_vector('[1,2,3]'));
//	SELECT title FROM books WHERE NEAREST(embedding) TO (string_to_vector('[1,2,3]'), 'num_neighbors=10');
//	SELECT title FROM books WHERE NEAREST(embedding) TO (string_to_vector('[1,2,3]')) AND printyear > 1991;
//
// "Performing an ANN search supports two parameters. Both are optional":
// num_partitions, the partitions to probe (computed when it is left out),
// and num_neighbors, "the number of neighbors to return", which overrides
// the one the index was created with. The search uses the index's
// distance measure. "The NEAREST..TO predicate is supported only in a
// SELECT statement. Other DML statements don't support NEAREST..TO"; it
// "can be combined with other 'scalar' predicates by using AND or OR. The
// scalar predicates on the table are evaluated after the vector predicates
// are applied"; "Subqueries aren't supported with NEAREST..TO".
//
// The front rewrites the predicate's table, in its FROM clause, to the
// rows the vector predicate gives, a derived table of the same name (its
// alias, else the table's name):
//
//	FROM (SELECT * FROM books ORDER BY approx_distance(embedding, <vector>,
//	  'distance_measure=<the index's>[,num_leaves_to_search=<num_partitions>]')
//	  LIMIT <num_neighbors>) AS `books`
//
// and the predicate itself to TRUE, so the scalar predicates, joins,
// grouping and ordering of the statement apply to those rows. The
// approx_distance call then goes through the search decision as any other
// (rewriteApproxDistance): an ANN search counts in the index's QUERIES, a
// fallback (no index, more than 10000 neighbors, ...) pushes its warning
// and counts in Cloudsql_vector_knn_fallback. num_neighbors defaults to the
// index's (the Preview procedures' num_neighbors, 10 by default; a GA
// index's 10), the measure to L2_SQUARED without an index; the front reads
// both from the server's metadata, for the table its qualifier names or
// the session's database.
//
// UNVERIFIED (re-read 2026-12-13, work-with-vectors-preview; Google documents none of these): the code and
// wording of each refusal (1235 for a form Google says is unsupported,
// 1231 for a bad option); that an option other than the two documented
// ones is refused; that NEAREST..TO on a table without a vector index is
// an exact search with the fallback's warning rather than an error; the
// default num_neighbors of a GA index; that NEAREST..TO must be in the
// WHERE clause and appear once in a statement; that a statement with a
// placeholder ahead of the predicate and one in its vector is refused;
// and that a reference to the table qualified by its database
// (db.books.title) elsewhere in the statement is not supported (the
// derived table has no database).

// nearestInfo is what the server's metadata gives a NEAREST..TO search:
// the index's distance measure and num_neighbors.
type nearestInfo struct {
	Measure   string
	Neighbors int
}

// nearestDefault is a table's without a vector index, or when the
// metadata cannot be read: Google's defaults.
var nearestDefault = nearestInfo{Measure: "L2_SQUARED", Neighbors: 10}

func nearestRefusal(what string) *VectorError {
	return &VectorError{Code: 1235, SQLState: "42000",
		Message: fmt.Sprintf("This version of MySQL doesn't yet support '%s'", what)}
}

// nearestOptions reads NEAREST..TO's options string: num_neighbors and
// num_partitions, each a positive integer; 0 when left out.
func nearestOptions(s string) (neighbors, partitions int, err *VectorError) {
	for _, kv := range strings.Split(s, ",") {
		kv = strings.TrimSpace(kv)
		if kv == "" {
			continue
		}
		k, v, ok := strings.Cut(kv, "=")
		k, v = strings.ToLower(strings.TrimSpace(k)), strings.TrimSpace(v)
		if !ok {
			return 0, 0, &VectorError{Code: 1231, SQLState: "42000",
				Message: fmt.Sprintf("NEAREST..TO option '%s' is not a key=value pair", kv)}
		}
		n, convErr := strconv.Atoi(v)
		switch k {
		case "num_neighbors", "num_partitions":
			if convErr != nil || n < 1 {
				return 0, 0, &VectorError{Code: 1231, SQLState: "42000",
					Message: fmt.Sprintf("Variable '%s' can't be set to the value of '%s'", k, v)}
			}
			if k == "num_neighbors" {
				neighbors = n
			} else {
				partitions = n
			}
		default:
			return 0, 0, &VectorError{Code: 1231, SQLState: "42000",
				Message: fmt.Sprintf("Unknown NEAREST..TO parameter '%s': num_neighbors and num_partitions are supported", k)}
		}
	}
	return neighbors, partitions, nil
}

// stringLiteral is the value of an argument that is one string literal,
// with or without a character set introducer.
func stringLiteral(arg []sqlTok) (string, bool) {
	if len(arg) == 2 && arg[0].kind == tokIdent && strings.HasPrefix(arg[0].text, "_") {
		arg = arg[1:]
	}
	if len(arg) != 1 || arg[0].kind != tokString {
		return "", false
	}
	t := arg[0].text
	if t[0] == '"' {
		return strings.ReplaceAll(t[1:len(t)-1], `""`, `"`), true
	}
	return unquoteSQLString(t[1 : len(t)-1]), true
}

// nearestLookup is how the rewrite reads the server: info gives a table's
// index (db is never ""), withColumn which of tables has column col.
type nearestLookup struct {
	sessionDB  string
	info       func(db, tbl string) nearestInfo
	withColumn func(tables []vecTable, col string) []vecTable
}

// rewriteNearest rewrites q's NEAREST(column) TO (vector[, 'options'])
// predicate; ok is false when q has none.
func rewriteNearest(q string, l nearestLookup) (out string, ok bool, verr *VectorError) {
	if !strings.Contains(strings.ToUpper(q), "NEAREST") {
		return q, false, nil
	}
	toks := lexSQL(q)
	match := matchParens(toks)
	parent := parentGroups(toks, match)
	type pred struct{ at, colOpen, toOpen int }
	var preds []pred
	for i := 0; i+1 < len(toks); i++ {
		if !toks[i].is("NEAREST") || !toks[i+1].punct('(') || match[i+1] < 0 || (i > 0 && toks[i-1].punct('.')) {
			continue
		}
		c := match[i+1]
		if c+2 < len(toks) && toks[c+1].is("TO") && toks[c+2].punct('(') && match[c+2] > 0 {
			preds = append(preds, pred{i, i + 1, c + 2})
		}
	}
	if len(preds) == 0 {
		return q, false, nil
	}
	if len(preds) > 1 {
		return q, false, nearestRefusal("more than one NEAREST..TO predicate in a statement")
	}
	p := preds[0]
	first := 0
	for first < len(toks) && toks[first].punct('(') {
		first++
	}
	if first == len(toks) || !toks[first].is("SELECT") {
		if first < len(toks) && toks[first].is("WITH") {
			return q, false, nearestRefusal("subqueries with NEAREST..TO")
		}
		return q, false, nearestRefusal("NEAREST..TO in a statement other than SELECT")
	}
	for j := range toks {
		if toks[j].punct('(') && match[j] > 0 && isSubquery(toks, j) {
			return q, false, nearestRefusal("subqueries with NEAREST..TO")
		}
	}
	lo, hi, g := queryBlock(toks, match, parent, p.at)
	// The predicate is in its block's WHERE clause.
	inWhere := false
	for j := lo; j < p.at; j++ {
		if parent[j] != g {
			continue
		}
		switch {
		case toks[j].is("WHERE"):
			inWhere = true
		case toks[j].kind == tokIdent && stopWords[strings.ToUpper(toks[j].text)]:
			inWhere = false
		}
	}
	if !inWhere {
		return q, false, nearestRefusal("NEAREST..TO outside a WHERE clause")
	}
	colArgs := splitArgs(toks, match, p.colOpen)
	if len(colArgs) != 1 {
		return q, false, nearestRefusal("NEAREST of anything but one vector column")
	}
	col := colArgs[0]
	var parts []string
	for k, t := range col {
		switch {
		case k%2 == 0 && t.nameLike():
			parts = append(parts, t.word())
		case k%2 == 1 && t.punct('.'):
		default:
			return q, false, nearestRefusal("NEAREST of anything but one vector column")
		}
	}
	if len(col)%2 == 0 || len(parts) > 3 {
		return q, false, nearestRefusal("NEAREST of anything but one vector column")
	}
	toArgs := splitArgs(toks, match, p.toOpen)
	if len(toArgs) < 1 || len(toArgs) > 2 || len(toArgs[0]) == 0 {
		return q, false, &VectorError{Code: 1064, SQLState: "42000",
			Message: "You have an error in your SQL syntax: NEAREST(column) TO (vector[, 'options']) takes a vector and an optional options string"}
	}
	neighbors, partitions := 0, 0
	if len(toArgs) == 2 {
		s, ok := stringLiteral(toArgs[1])
		if !ok {
			return q, false, nearestRefusal("NEAREST..TO options that are not a string literal")
		}
		var oerr *VectorError
		if neighbors, partitions, oerr = nearestOptions(s); oerr != nil {
			return q, false, oerr
		}
	}
	// The column's table.
	refs := blockRefs(toks, match, parent, nil, lo, hi, g)
	var ref tableRef
	found := false
	if len(parts) > 1 {
		ref, found = qualifiedRef(refs, parts)
	} else {
		var bases []tableRef
		for _, r := range refs {
			if r.base && !(r.db == "" && strings.EqualFold(r.name, "DUAL")) {
				bases = append(bases, r)
			}
		}
		switch {
		case len(bases) == 1:
			ref, found = bases[0], true
		case len(bases) > 1 && l.withColumn != nil:
			ts := make([]vecTable, len(bases))
			for k, r := range bases {
				ts[k] = vecTable{DB: r.db, Table: r.name}
				if ts[k].DB == "" {
					ts[k].DB = l.sessionDB
				}
			}
			has := l.withColumn(ts, parts[0])
			if len(has) > 1 {
				return q, false, &VectorError{Code: 1052, SQLState: "23000",
					Message: fmt.Sprintf("Column '%s' in where clause is ambiguous", parts[0])}
			}
			for k, t := range ts {
				if len(has) == 1 && strings.EqualFold(t.DB, has[0].DB) && strings.EqualFold(t.Table, has[0].Table) {
					ref, found = bases[k], true
				}
			}
		}
	}
	if !found || !ref.base || ref.hi <= ref.lo {
		return q, false, &VectorError{Code: 1054, SQLState: "42S22",
			Message: fmt.Sprintf("Unknown column '%s' in 'where clause'", strings.Join(parts, "."))}
	}
	end := match[p.toOpen]
	vecToks := toArgs[0]
	// The vector moves into the FROM clause: placeholders between them
	// would change places.
	if hasParam(vecToks) {
		for j := ref.hi; j < p.at; j++ {
			if toks[j].kind == tokParam {
				return q, false, nearestRefusal("a placeholder in NEAREST..TO's vector after other placeholders in the statement")
			}
		}
	}
	db := ref.db
	if db == "" {
		db = l.sessionDB
	}
	info := nearestDefault
	if l.info != nil && db != "" {
		info = l.info(db, ref.name)
	}
	if neighbors == 0 {
		neighbors = info.Neighbors
	}
	opts := "distance_measure=" + strings.ToLower(info.Measure)
	if partitions > 0 {
		opts += fmt.Sprintf(",num_leaves_to_search=%d", partitions)
	}
	name := ref.alias
	if name == "" {
		name = ref.name
	}
	refStart, refEnd := toks[ref.lo].start, toks[ref.hi-1].end
	vec := q[vecToks[0].start:vecToks[len(vecToks)-1].end]
	colText := q[col[0].start:col[len(col)-1].end]
	var b strings.Builder
	b.WriteString(q[:refStart])
	fmt.Fprintf(&b, "(SELECT * FROM %s ORDER BY approx_distance(%s, %s, %s) LIMIT %d) AS %s",
		q[refStart:refEnd], colText, vec, sqlString(opts), neighbors, quoteIdent(name))
	b.WriteString(q[refEnd:toks[p.at].start])
	b.WriteString("TRUE")
	b.WriteString(q[toks[end].end:])
	return b.String(), true, nil
}

func hasParam(ts []sqlTok) bool {
	for _, t := range ts {
		if t.kind == tokParam {
			return true
		}
	}
	return false
}

// Capabilities the session database's parsing reads
// (dev.mysql.com/doc/dev/mysql-server/latest/group__group__cs__capabilities__flags.html).
const (
	capConnectWithDB      = 0x00000008
	capSecureConnection   = 0x00008000
	capPluginAuthLenencCD = 0x00200000
)

// cString reads a NUL-terminated string at p[i:].
func cString(p []byte, i int) (string, int, bool) {
	for j := i; j < len(p); j++ {
		if p[j] == 0 {
			return string(p[i:j]), j + 1, true
		}
	}
	return "", 0, false
}

// handshakeDB is the database a HandshakeResponse41 connects with, "" for
// none.
func handshakeDB(p []byte) string {
	if len(p) < 32 {
		return ""
	}
	caps := uint32(p[0]) | uint32(p[1])<<8 | uint32(p[2])<<16 | uint32(p[3])<<24
	if caps&capConnectWithDB == 0 {
		return ""
	}
	_, i, ok := cString(p, 32) // the user
	if !ok {
		return ""
	}
	switch {
	case caps&capPluginAuthLenencCD != 0:
		n, k := readLenEnc(p[i:])
		if k == 0 {
			return ""
		}
		i += k + int(n)
	case caps&capSecureConnection != 0:
		if i >= len(p) {
			return ""
		}
		i += 1 + int(p[i])
	default:
		if _, i, ok = cString(p, i); !ok {
			return ""
		}
	}
	if i > len(p) {
		return ""
	}
	db, _, ok := cString(p, i)
	if !ok {
		return ""
	}
	return db
}

// changeUserDB is the database a COM_CHANGE_USER changes to.
func changeUserDB(body []byte, caps uint32) (string, bool) {
	_, i, ok := cString(body, 1)
	if !ok {
		return "", false
	}
	if caps&capSecureConnection != 0 {
		if i >= len(body) {
			return "", false
		}
		i += 1 + int(body[i])
	} else if _, i, ok = cString(body, i); !ok {
		return "", false
	}
	if i > len(body) {
		return "", false
	}
	db, _, ok := cString(body, i)
	return db, ok
}

// useDB is the database of a USE statement.
func useDB(q string) (string, bool) {
	toks := lexSQL(q)
	if len(toks) < 2 || !toks[0].is("USE") || !toks[1].nameLike() {
		return "", false
	}
	if len(toks) > 2 && !(len(toks) == 3 && toks[2].punct(';')) {
		return "", false
	}
	return toks[1].word(), true
}

// NearestIndex is the distance measure and num_neighbors of the vector
// index of table schema.tbl (#2666): the Preview procedures' num_neighbors,
// else 10; found is false when the table has none.
func NearestIndex(ctx context.Context, db *sql.DB, schema, tbl string) (measure string, neighbors int, found bool, err error) {
	var n sql.NullInt64
	err = db.QueryRowContext(ctx, "SELECT v.dist_measure, CAST(JSON_UNQUOTE(JSON_EXTRACT(c.config, '$.NUM_NEIGHBORS.value')) AS UNSIGNED) "+
		"FROM mysql.cloudsql_vector_indexes v LEFT JOIN mysql.cloudsql_vector_index_configs c ON c.db = v.db AND c.tbl = v.tbl "+
		"WHERE v.db = ? AND v.tbl = ?", schema, tbl).Scan(&measure, &n)
	if err == sql.ErrNoRows {
		return "", 0, false, nil
	}
	if err != nil {
		return "", 0, false, err
	}
	neighbors = nearestDefault.Neighbors
	if n.Valid && n.Int64 > 0 {
		neighbors = int(n.Int64)
	}
	return measure, neighbors, true, nil
}

// TablesWithColumn is which of tables have a column named col.
func TablesWithColumn(ctx context.Context, db *sql.DB, tables []vecTable, col string) ([]vecTable, error) {
	var has []vecTable
	for _, t := range tables {
		var n int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? AND COLUMN_NAME = ?",
			t.DB, t.Table, col).Scan(&n); err != nil {
			return nil, err
		}
		if n > 0 {
			has = append(has, t)
		}
	}
	return has, nil
}
