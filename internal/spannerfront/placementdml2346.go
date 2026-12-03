package spannerfront

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"cloud.google.com/go/spanner/apiv1/spannerpb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Statements on placement tables (#2346, round 2). Google's
// Geo-partitioning overview lists, under "Limitations"
// (<https://docs.cloud.google.com/spanner/docs/geo-partitioning>, re-read
// 2026-12-02):
//   - "If you use an INSERT or DELETE DML statement for a placement table,
//     that statement must be the only statement in the transaction."
//   - "The read-write transaction mode lets you reference only the primary
//     keys of a placement table in the WHERE clause." The alternatives it
//     names are a read-only transaction, partitioned DML, or reading the
//     keys first.
//
// A placement table is one with a PLACEMENT KEY column. The emulator checks
// neither, so the front checks the statements it is sent over gRPC
// (ExecuteSql, ExecuteStreamingSql and ExecuteBatchDml, which it always
// claims): it parses each statement with the planner's parser (plansql.go),
// and keeps, for each read-write transaction it sees begin (BeginTransaction,
// which it now claims too, or a statement's inline begin), how many
// statements ran in it and whether one was an INSERT or DELETE on a
// placement table. Partitioned DML and read-only transactions are not
// checked. A statement the parser doesn't understand is let through.
// UNVERIFIED (re-read 2026-12-02): Google documents the rules, not the
// refusals' code or message; both are refused INVALID_ARGUMENT here, as a
// statement Spanner can't run in a transaction's mode is. REST executeSql,
// executeStreamingSql and executeBatchDml are checked too
// (claimsRESTPlacement). A transaction begun by a Read or StreamingRead
// call's inline begin is known too (round 3: the front claims both calls);
// an unknown transaction's DML is taken as read-write, as DML can only be.

// placementTable is a table with a PLACEMENT KEY column: its columns and
// primary key columns, in lower case.
type placementTable struct {
	name    string
	cols    map[string]bool
	pk      map[string]bool
	keyName string // the PLACEMENT KEY column
}

var (
	pkClauseRe = regexp.MustCompile(`(?is)^\s*PRIMARY\s+KEY\s*\(([^)]*)\)`)
	inlinePKRe = regexp.MustCompile(`(?i)\bPRIMARY\s+KEY\b`)
)

// placementTablesFromDDL reads the placement tables of a database's DDL,
// as GetDatabaseDdl prints it, by lower-case name.
func placementTablesFromDDL(ddl []string) map[string]*placementTable {
	out := map[string]*placementTable{}
	for _, st := range ddl {
		m := createTableRe.FindStringSubmatchIndex(st)
		if m == nil || !placementKeyRe.MatchString(st) {
			continue
		}
		end := closingParen(st, m[1]-1)
		if end < 0 {
			continue
		}
		t := &placementTable{name: unquoteIdent(st[m[2]:m[3]]), cols: map[string]bool{}, pk: map[string]bool{}}
		for _, el := range splitTopLevel(st[m[1]:end]) {
			el = strings.TrimSpace(el)
			up := strings.ToUpper(el)
			switch {
			case el == "":
			case strings.HasPrefix(up, "PRIMARY KEY") || strings.HasPrefix(up, "PRIMARY "):
				if pm := pkClauseRe.FindStringSubmatch(el); pm != nil {
					addKeyCols(t.pk, pm[1])
				}
			case strings.HasPrefix(up, "CONSTRAINT") || strings.HasPrefix(up, "FOREIGN ") || strings.HasPrefix(up, "CHECK") || strings.HasPrefix(up, "UNIQUE"):
			default:
				name := strings.ToLower(unquoteIdent(strings.Fields(el)[0]))
				t.cols[name] = true
				if placementKeyRe.MatchString(el) {
					t.keyName = name
				}
				if inlinePKRe.MatchString(el) {
					t.pk[name] = true
				}
			}
		}
		if pm := pkClauseRe.FindStringSubmatch(st[end+1:]); pm != nil {
			addKeyCols(t.pk, pm[1])
		}
		if t.keyName != "" {
			out[strings.ToLower(t.name)] = t
		}
	}
	return out
}

func addKeyCols(pk map[string]bool, list string) {
	for _, c := range strings.Split(list, ",") {
		if f := strings.Fields(c); len(f) > 0 {
			pk[strings.ToLower(unquoteIdent(f[0]))] = true
		}
	}
}

func unquoteIdent(s string) string { return strings.Trim(s, "`\"") }

// closingParen is the index of the parenthesis closing the one at open,
// -1 if none; quoted text is skipped.
func closingParen(s string, open int) int {
	depth := 0
	var quote byte
	for i := open; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == '\\' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"' || c == '`':
			quote = c
		case c == '(':
			depth++
		case c == ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// splitTopLevel splits s at its commas outside parentheses and quotes.
func splitTopLevel(s string) []string {
	var out []string
	depth, start := 0, 0
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quote != 0:
			if c == '\\' {
				i++
			} else if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"' || c == '`':
			quote = c
		case c == '(':
			depth++
		case c == ')':
			depth--
		case c == ',' && depth == 0:
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

// --- the cache of placement tables ------------------------------------------

const placementTablesTTL = 5 * time.Second

type placementTableCache struct {
	mu sync.Mutex
	m  map[string]cachedPlacementTables
}

type cachedPlacementTables struct {
	at     time.Time
	pg     bool
	tables map[string]*placementTable
}

func (c *placementTableCache) forget(database string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, database)
}

// placementTablesOf is database's placement tables and whether it is a
// PostgreSQL database, read again at most every placementTablesTTL and after
// each of its schema changes.
func (s *Instances) placementTablesOf(ctx context.Context, database string) (map[string]*placementTable, bool) {
	c := &s.placementTables
	c.mu.Lock()
	e, ok := c.m[database]
	c.mu.Unlock()
	if ok && time.Since(e.at) < placementTablesTTL {
		return e.tables, e.pg
	}
	if s.emuDB == nil {
		return nil, false
	}
	ddl, err := s.emuDB.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: database})
	if err != nil {
		return nil, false
	}
	e = cachedPlacementTables{at: time.Now(), tables: placementTablesFromDDL(ddl.GetStatements())}
	if len(e.tables) > 0 {
		e.pg = s.isPGDatabase(ctx, database)
	}
	c.mu.Lock()
	if c.m == nil {
		c.m = map[string]cachedPlacementTables{}
	}
	c.m[database] = e
	c.mu.Unlock()
	return e.tables, e.pg
}

// --- statements -------------------------------------------------------------

// placementUse is what a statement does with placement tables: insDel the
// placement table an INSERT or DELETE writes, nonKey a non-key column of a
// placement table a WHERE clause references, as table.column.
type placementUse struct {
	insDel string
	nonKey string
	dml    bool
}

// analyzePlacementSQL reads sql's use of tables; ok is false when the
// parser doesn't understand sql.
func analyzePlacementSQL(sql string, pg bool, tables map[string]*placementTable) (use placementUse, ok bool) {
	_, st, err := parseStatementSQL(sql, pg)
	if err != nil {
		return placementUse{dml: looksLikeDML(sql)}, false
	}
	a := &placementScan{tables: tables, use: &use}
	if d := st.dml; d != nil {
		use.dml = true
		b := a.bind(nil, d.table)
		if d.kind == "INSERT" || d.kind == "DELETE" {
			if t := a.table(d.table); t != nil {
				use.insDel = t.name
			}
		}
		a.where(d.where, b)
		for _, e := range d.set {
			a.subqueries(e)
		}
		if d.query != nil {
			a.query(d.query)
		}
	} else if st.query != nil {
		a.query(st.query)
	}
	return use, true
}

var dmlStartRe = regexp.MustCompile(`(?is)^\s*(?:@\{[^}]*\}\s*)?(?:/\*.*?\*/\s*)?(INSERT|UPDATE|DELETE)\b`)

func looksLikeDML(sql string) bool { return dmlStartRe.MatchString(sql) }

type placementScan struct {
	tables map[string]*placementTable
	use    *placementUse
}

// table is the placement table a FROM item names, nil if none.
func (a *placementScan) table(f *sqlFrom) *placementTable {
	if f == nil || f.kind != fromTable || len(f.name) == 0 {
		return nil
	}
	name := strings.ToLower(strings.Join(f.name, "."))
	name = strings.TrimPrefix(name, "public.")
	return a.tables[name]
}

// bind adds f's placement tables to b, by the name a query refers to them
// with, and scans its subqueries.
func (a *placementScan) bind(b map[string]*placementTable, f *sqlFrom) map[string]*placementTable {
	if b == nil {
		b = map[string]*placementTable{}
	}
	if f == nil {
		return b
	}
	switch f.kind {
	case fromTable:
		if t := a.table(f); t != nil {
			alias := f.alias
			if alias == "" {
				alias = f.name[len(f.name)-1]
			}
			b[strings.ToLower(alias)] = t
		}
	case fromSub:
		if f.sub != nil {
			a.query(f.sub)
		}
	case fromJoin:
		a.bind(b, f.left)
		a.bind(b, f.right)
		a.subqueries(f.on)
	}
	return b
}

func (a *placementScan) query(q *sqlQuery) {
	if q == nil {
		return
	}
	for _, c := range q.with {
		a.query(c.q)
	}
	a.set(q.body)
}

func (a *placementScan) set(s *sqlSet) {
	if s == nil {
		return
	}
	switch {
	case s.sel != nil:
		sel := s.sel
		b := a.bind(nil, sel.from)
		for _, it := range sel.list {
			a.subqueries(it.e)
		}
		a.where(sel.where, b)
		a.subqueries(sel.having)
	case s.paren != nil:
		a.query(s.paren)
	default:
		a.set(s.left)
		a.set(s.right)
	}
}

// subqueries scans the subqueries in e.
func (a *placementScan) subqueries(e *sqlExpr) {
	walkExpr(e, func(x *sqlExpr) {
		if x.kind == exSubq && x.sub != nil {
			a.query(x.sub)
		}
	})
}

// where records the first non-key column of a placement table of b that
// where references.
func (a *placementScan) where(where *sqlExpr, b map[string]*placementTable) {
	walkExpr(where, func(x *sqlExpr) {
		switch {
		case x.kind == exSubq && x.sub != nil:
			a.query(x.sub)
		case x.kind == exCol && len(x.path) > 0 && a.use.nonKey == "":
			check := func(t *placementTable, col string) {
				col = strings.ToLower(col)
				if t.cols[col] && !t.pk[col] {
					a.use.nonKey = t.name + "." + col
				}
			}
			if len(x.path) >= 2 {
				if t := b[strings.ToLower(x.path[0])]; t != nil {
					check(t, x.path[1])
				}
				return
			}
			for _, t := range b {
				check(t, x.path[0])
			}
		}
	})
}

// --- transactions -------------------------------------------------------------

const placementTxnTTL = time.Hour

type placementTxns struct {
	mu sync.Mutex
	m  map[string]*placementTxn
}

type placementTxn struct {
	readWrite bool
	stmts     int
	sole      string // the placement table of an INSERT or DELETE run in it
	at        time.Time
}

func (t *placementTxns) get(id []byte) (placementTxn, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if x, ok := t.m[string(id)]; ok {
		return *x, true
	}
	return placementTxn{}, false
}

// note records stmts more statements run in transaction id, sole the
// placement table of an INSERT or DELETE among them.
func (t *placementTxns) note(id []byte, readWrite bool, stmts int, sole string) {
	if len(id) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	if t.m == nil {
		t.m = map[string]*placementTxn{}
	}
	if len(t.m) > 4096 {
		for k, x := range t.m {
			if now.Sub(x.at) > placementTxnTTL {
				delete(t.m, k)
			}
		}
	}
	x, ok := t.m[string(id)]
	if !ok {
		x = &placementTxn{readWrite: readWrite}
		t.m[string(id)] = x
	}
	x.stmts += stmts
	if sole != "" {
		x.sole = sole
	}
	x.at = now
}

// noteReadBegin records a read-write transaction a Read or StreamingRead
// call's inline begin (sel) began, tx as its answer names it: no statement
// has run in it.
func (s *Instances) noteReadBegin(sel *spannerpb.TransactionSelector, tx *spannerpb.Transaction) {
	if sel.GetBegin().GetReadWrite() == nil || len(tx.GetId()) == 0 {
		return
	}
	s.placeTxns.note(tx.GetId(), true, 0, "")
}

// noteBegin records a transaction BeginTransaction began.
func (s *Instances) noteBegin(opts *spannerpb.TransactionOptions, tx *spannerpb.Transaction) {
	s.placeTxns.note(tx.GetId(), opts.GetReadWrite() != nil, 0, "")
}

// checkPlacementStatements refuses sqls, run in the transaction sel
// selects in session's database, that break the placement table rules.
// The returned note records them in the transaction once they ran, given
// the transaction's ID from the answer (for an inline begin); it is never
// nil.
func (s *Instances) checkPlacementStatements(ctx context.Context, session string, sel *spannerpb.TransactionSelector, sqls []string) (func(began []byte), error) {
	none := func([]byte) {}
	tables, pg := s.placementTablesOf(ctx, databaseOfSession(session))
	if len(tables) == 0 {
		return none, nil
	}
	var uses []placementUse
	dml := false
	for _, q := range sqls {
		u, _ := analyzePlacementSQL(q, pg, tables)
		uses = append(uses, u)
		dml = dml || u.dml
	}
	var tx placementTxn
	known := false
	switch m := sel.GetSelector().(type) {
	case *spannerpb.TransactionSelector_Begin:
		if m.Begin.GetReadWrite() == nil {
			return none, nil
		}
	case *spannerpb.TransactionSelector_Id:
		tx, known = s.placeTxns.get(m.Id)
		if known && !tx.readWrite || !known && !dml {
			return none, nil
		}
	default:
		return none, nil
	}
	sole := ""
	for _, u := range uses {
		if u.nonKey != "" {
			i := strings.LastIndex(u.nonKey, ".")
			return nil, status.Errorf(codes.InvalidArgument,
				"In a read-write transaction, a WHERE clause can reference only the primary key columns of placement table %s; %s is not one. Use a read-only transaction or partitioned DML, or read the primary keys in a read-only transaction first.",
				u.nonKey[:i], u.nonKey[i+1:])
		}
		if u.insDel != "" && sole == "" {
			sole = u.insDel
		}
	}
	if tx.sole != "" {
		return nil, status.Errorf(codes.InvalidArgument,
			"An INSERT or DELETE statement on placement table %s must be the only statement in its transaction; this transaction already ran one.", tx.sole)
	}
	if sole != "" && (len(sqls) > 1 || tx.stmts > 0) {
		return nil, status.Errorf(codes.InvalidArgument,
			"An INSERT or DELETE statement on placement table %s must be the only statement in its transaction.", sole)
	}
	return func(began []byte) {
		id := sel.GetId()
		if len(id) == 0 {
			id = began
		}
		s.placeTxns.note(id, true, len(sqls), sole)
	}, nil
}

// claimsRESTPlacement says whether the front answers a REST executeSql,
// executeStreamingSql or executeBatchDml call for the placement table
// rules: one in a database with a placement table.
func (s *Instances) claimsRESTPlacement(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	m := restExecuteSQL.FindStringSubmatch(r.URL.Path)
	if m == nil {
		if m = restHintedData.FindStringSubmatch(r.URL.Path); m == nil || m[2] != "executeBatchDml" {
			return false
		}
	}
	tables, _ := s.placementTablesOf(r.Context(), databaseOfSession(m[1]))
	return len(tables) > 0
}
