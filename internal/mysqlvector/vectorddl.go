package mysqlvector

import (
	"context"
	"database/sql"
	"regexp"
	"strings"
)

// The DDL a table with a vector index refuses (#2464), as
// docs.cloud.google.com/sql/docs/mysql/vector-search gives it ("When a
// vector index is present on a table, there are DDL operations that you
// can't perform", read 2026-12-05):
//
//	Alter table operations that require the copy algorithm
//	Alter table operations that require the table to be rebuilt
//	Drop or change the primary key
//	Move the table to a general tablespace
//
// and "If there's a vector index, then you can't add a constraint to the
// primary key of the base table." CloudBurrow's index is a real secondary
// index (vectorindex.go), so mysqld itself allows all of these. mysqld
// decides which algorithm a statement needs, so CloudBurrow asks it: when
// a statement through the connector alters a table (ALTER TABLE, CREATE
// INDEX ... ON, DROP INDEX ... ON) whose name a vector index's table has,
// the connector sends it as a call of the server's
// mysql.cloudsql_vector_alter (components/cloudsqlmysqlml/vector-on.sql).
// That procedure, when the table, in the session's database, has a vector
// index, first runs the statement on an empty copy of the table (CREATE
// TABLE ... LIKE, which has its indexes and CHECK constraints; an ALTER
// TABLE naming no algorithm is tried there with ALGORITHM=INSTANT first,
// since InnoDB rebuilds an empty table rather than change it instantly)
// and refuses it, MySQL's error 1846 (ER_ALTER_OPERATION_NOT_SUPPORTED_REASON), when
// the copy's primary key changed, it moved to a general tablespace, it
// gained a CHECK or FOREIGN KEY constraint on a primary key column, or
// InnoDB gave it a new TABLE_ID, which a copy or a rebuild does and an
// instant or in-place change without a rebuild does not. Otherwise it
// runs the statement itself, as the caller (SQL SECURITY INVOKER).
// UNVERIFIED (re-read 2026-12-07, Google documents none of it): Cloud
// SQL's error number and wording, and which constraints count as "a
// constraint to the primary key" (CloudBurrow counts CHECK and FOREIGN
// KEY constraints naming a primary key column). A statement that also
// renames the table is checked without its rename clause, which the copy
// would otherwise take (#2545). Since #2545 every session is checked: the
// vector front in the server's pod (front.go) checks COM_QUERY and
// COM_STMT_PREPARE statements, with query attributes and the compressed
// protocol, on every path to the server.
// "If there's a vector index, then you must first delete it"
// (work-with-vectors, "Delete a vector embedding") is not enforced:
// information_schema.innodb_vector_indexes.MUTATIONS counts the DML that
// updates the index (#2470), which a refused DELETE would never do
// (UNVERIFIED, re-read 2026-12-05).

var (
	vectorDDLAlter = regexp.MustCompile(`(?is)^(\s*ALTER\s+TABLE\s+)` + vectorIdent + `(?:\s*\.\s*` + vectorIdent + `)?(.*?)[\s;]*$`)
	vectorDDLIndex = regexp.MustCompile(`(?is)^(\s*(?:CREATE\s+(?:UNIQUE\s+|FULLTEXT\s+|SPATIAL\s+)?|DROP\s+)INDEX\s+` + vectorIdent +
		`\s+(?:USING\s+\w+\s+)?ON\s+)` + vectorIdent + `(?:\s*\.\s*` + vectorIdent + `)?(.*?)[\s;]*$`)
	vectorDDLAlgorithm = regexp.MustCompile(`(?i)\bALGORITHM\b`)
)

// vectorDDLTarget is the table q, an ALTER TABLE, CREATE INDEX ... ON or
// DROP INDEX ... ON statement, alters (db "" when unqualified), and the
// statement's text before and after the table's name, comments blanked;
// ok is false for any other statement, and for one that only renames a
// table. An ALTER TABLE that renames the table and changes it too (#2545)
// has its rename clause in rename: the tail with the clause cut out
// (check, what the server tries on the table's copy) and the clause's
// target, which the server runs the whole statement with.
func vectorDDLTarget(q string) (head, db, tbl, tail string, rename *renameClause, ok bool) {
	q = blankComments(q)
	if m := vectorDDLAlter.FindStringSubmatch(q); m != nil {
		if vectorIndex.MatchString(q) {
			return "", "", "", "", nil, false
		}
		head, tail = m[1], m[4]
		if m[3] != "" {
			db, tbl = unquoteIdent(m[2]), unquoteIdent(m[3])
		} else {
			tbl = unquoteIdent(m[2])
		}
		if isVectorRename(q) {
			rename = cutRename(tail)
			if rename == nil || strings.Trim(rename.check, " \t\r\n,") == "" {
				// RENAME TABLE, or an ALTER TABLE that only renames: a
				// rename is no copy or rebuild, so nothing to check.
				return "", "", "", "", nil, false
			}
		}
		return head, db, tbl, tail, rename, true
	}
	if m := vectorDDLIndex.FindStringSubmatch(q); m != nil {
		head, tail = m[1], m[5]
		if m[4] != "" {
			db, tbl = unquoteIdent(m[3]), unquoteIdent(m[4])
		} else {
			tbl = unquoteIdent(m[3])
		}
		return head, db, tbl, tail, nil, true
	}
	return "", "", "", "", nil, false
}

// renameClause is an ALTER TABLE's RENAME [TO | AS | =] name clause: the
// tail without it (check), and the tail split around its target name
// (before, after), whose schema (db, "" when unqualified) and name are
// targetDB and target.
type renameClause struct {
	check, before, after string
	targetDB, target     string
}

// cutRename finds the table rename clause of tail, an ALTER TABLE's text
// after the table's name: a RENAME at the top level that is not RENAME
// COLUMN, INDEX or KEY. nil when tail has none.
func cutRename(tail string) *renameClause {
	toks := lexSQL(tail)
	depth := 0
	for i, t := range toks {
		switch {
		case t.punct('('):
			depth++
			continue
		case t.punct(')'):
			depth--
			continue
		}
		if depth != 0 || !t.is("RENAME") {
			continue
		}
		j := i + 1
		if j < len(toks) && (toks[j].is("COLUMN") || toks[j].is("INDEX") || toks[j].is("KEY")) {
			continue
		}
		if j < len(toks) && (toks[j].is("TO") || toks[j].is("AS") || toks[j].punct('=')) {
			j++
		}
		if j >= len(toks) || !toks[j].nameLike() {
			return nil
		}
		nameStart, nameEnd := toks[j].start, toks[j].end
		rc := &renameClause{target: toks[j].word()}
		if j+2 < len(toks) && toks[j+1].punct('.') && toks[j+2].nameLike() {
			rc.targetDB, rc.target = toks[j].word(), toks[j+2].word()
			nameEnd = toks[j+2].end
		}
		if rc.target == "" {
			return nil
		}
		// The clause, with the comma that joins it to the list.
		from, to := t.start, nameEnd
		if i > 0 && toks[i-1].punct(',') {
			from = toks[i-1].start
		} else if j+1 < len(toks) && toks[j+1].punct(',') && nameEnd == toks[j].end {
			to = toks[j+1].end
		} else if j+3 < len(toks) && toks[j+3].punct(',') && nameEnd != toks[j].end {
			to = toks[j+3].end
		}
		rc.check = tail[:from] + tail[to:]
		rc.before, rc.after = tail[:nameStart], tail[nameEnd:]
		return rc
	}
	return nil
}

// guardVectorDDL turns q, when it alters a table whose name has a vector
// index (has, asked with db "" for an unqualified name), into the
// server's mysql.cloudsql_vector_alter call; ok is false otherwise. An
// ALTER TABLE that also renames the table becomes the server's
// mysql.cloudsql_vector_alter_renaming call (#2545), which checks the
// statement without its rename clause and then runs it whole, its
// target's schema the caller's database when the statement names none,
// as mysqld takes it.
func guardVectorDDL(q string, has func(db, tbl string) bool) (string, bool) {
	head, db, tbl, tail, rename, ok := vectorDDLTarget(q)
	if !ok || has == nil || !has(db, tbl) {
		return q, false
	}
	dbArg := "NULL"
	if db != "" {
		dbArg = sqlString(db)
	}
	check := tail
	if rename != nil {
		check = rename.check
	}
	// An ALTER TABLE that names no algorithm is tried first with
	// ALGORITHM=INSTANT: InnoDB rebuilds an empty table, such as the
	// server's copy, where it would change a table with rows instantly
	// (measured on 8.0.46, 2026-12-05).
	instant := ""
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(head)), "ALTER") && strings.TrimSpace(check) != "" && !vectorDDLAlgorithm.MatchString(check) {
		instant = ", ALGORITHM=INSTANT"
	}
	if rename == nil {
		return "CALL mysql.cloudsql_vector_alter(DATABASE(), " + dbArg + ", " + sqlString(tbl) + ", " + sqlString(head) + ", " + sqlString(tail) + ", " + sqlString(instant) + ")", true
	}
	// The target, qualified: mysqld puts an unqualified one in the
	// session's database (none: error 1046), and the procedure runs in
	// its own. CONCAT is NULL without one, which the procedure refuses.
	target := sqlString("`" + strings.ReplaceAll(rename.target, "`", "``") + "`")
	schema := "CONCAT('`', REPLACE(DATABASE(), '`', '``'), '`')"
	if rename.targetDB != "" {
		schema = sqlString("`" + strings.ReplaceAll(rename.targetDB, "`", "``") + "`")
	}
	full := "CONCAT(" + sqlString(rename.before) + ", " + schema + ", '.', " + target + ", " + sqlString(rename.after) + ")"
	return "CALL mysql.cloudsql_vector_alter_renaming(DATABASE(), " + dbArg + ", " + sqlString(tbl) + ", " + sqlString(head) + ", " + sqlString(check) + ", " + full + ", " + sqlString(instant) + ")", true
}

// HasIndexNamed reports whether a table named tbl, in schema schema or,
// when schema is "", in any schema, has a vector index, as
// mysql.cloudsql_vector_indexes records them; db is a connection to the
// server as its management account.
func HasIndexNamed(ctx context.Context, db *sql.DB, schema, tbl string) (bool, error) {
	var n int
	q := "SELECT COUNT(*) FROM mysql.cloudsql_vector_indexes WHERE tbl = ?"
	args := []any{tbl}
	if schema != "" {
		q += " AND db = ?"
		args = append(args, schema)
	}
	if err := db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	return n > 0, nil
}

// A vector embedding column's COMMENT and CONSTRAINT (#2716): "You can't
// modify or delete the comment or constraint" (vector-search, read
// 2026-12-12). DROP CHECK, DROP CONSTRAINT and ALTER CHECK of the
// constraint are refused by name (vectorConstraintChange). An ALTER TABLE
// ... MODIFY or CHANGE restates a column's whole definition, so one of the
// vector column can drop its COMMENT or change the type its CONSTRAINT
// checks; the front cannot see which column of a table is its vector
// column, so such a statement on a table whose name has one goes through
// mysql.cloudsql_vector_alter too. The server's
// mysql.cloudsql_vector_ddl_check runs it on the table's empty copy and
// refuses it (1235, as the constraint's refusal) when a vector column the
// copy still has changed its COMMENT or its type; a statement that keeps
// both runs. Dropping the column is not modifying its annotation (Google
// documents no rule for it; mysqld decides).
// UNVERIFIED (re-read 2026-12-12, vector-search): the refusal's code and
// wording, which Google does not give.

// vectorColumnComment is the LIKE pattern of a vector column's COMMENT
// (vectorComment).
const vectorColumnComment = `cloudsql\_vector VECTOR(%`

// changesColumn reports whether q, an ALTER TABLE, has a MODIFY or CHANGE
// clause at its top level.
func changesColumn(q string) bool {
	toks := lexSQL(q)
	if len(toks) < 2 || !toks[0].is("ALTER") || !toks[1].is("TABLE") {
		return false
	}
	depth := 0
	for _, t := range toks {
		switch {
		case t.punct('('):
			depth++
		case t.punct(')'):
			depth--
		case depth == 0 && (t.is("MODIFY") || t.is("CHANGE")):
			return true
		}
	}
	return false
}

// HasVectorColumnNamed reports whether a table named tbl, in schema
// schema or, when schema is "", in any schema, has a vector embedding
// column (its COMMENT is vectorComment's); db is a connection to the
// server as its management account.
func HasVectorColumnNamed(ctx context.Context, db *sql.DB, schema, tbl string) (bool, error) {
	var n int
	q := "SELECT COUNT(*) FROM information_schema.COLUMNS WHERE TABLE_NAME = ? AND COLUMN_COMMENT LIKE ?"
	args := []any{tbl, vectorColumnComment}
	if schema != "" {
		q += " AND TABLE_SCHEMA = ?"
		args = append(args, schema)
	}
	if err := db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	return n > 0, nil
}
