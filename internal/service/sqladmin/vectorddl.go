package sqladmin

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
// UNVERIFIED (re-read 2026-12-05, Google documents none of it): Cloud
// SQL's error number and wording, and which constraints count as "a
// constraint to the primary key" (CloudBurrow counts CHECK and FOREIGN
// KEY constraints naming a primary key column). A statement that also
// renames the table is not checked (the copy would take the new name);
// nor is a prepared statement (COM_STMT_PREPARE), nor a session that does
// not come through the connector (the Cloud SQL Studio, the console,
// direct IP and the compressed protocol, as for the vector syntax).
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
// ok is false for any other statement, and for one that renames a table.
func vectorDDLTarget(q string) (head, db, tbl, tail string, ok bool) {
	q = blankComments(q)
	if m := vectorDDLAlter.FindStringSubmatch(q); m != nil {
		if isVectorRename(q) || vectorIndex.MatchString(q) {
			return "", "", "", "", false
		}
		head, tail = m[1], m[4]
		if m[3] != "" {
			db, tbl = unquoteIdent(m[2]), unquoteIdent(m[3])
		} else {
			tbl = unquoteIdent(m[2])
		}
		return head, db, tbl, tail, true
	}
	if m := vectorDDLIndex.FindStringSubmatch(q); m != nil {
		head, tail = m[1], m[5]
		if m[4] != "" {
			db, tbl = unquoteIdent(m[3]), unquoteIdent(m[4])
		} else {
			tbl = unquoteIdent(m[3])
		}
		return head, db, tbl, tail, true
	}
	return "", "", "", "", false
}

// guardVectorDDL turns q, when it alters a table whose name has a vector
// index (has, asked with db "" for an unqualified name), into the
// server's mysql.cloudsql_vector_alter call; ok is false otherwise.
func guardVectorDDL(q string, has func(db, tbl string) bool) (string, bool) {
	head, db, tbl, tail, ok := vectorDDLTarget(q)
	if !ok || has == nil || !has(db, tbl) {
		return q, false
	}
	dbArg := "NULL"
	if db != "" {
		dbArg = sqlString(db)
	}
	// An ALTER TABLE that names no algorithm is tried first with
	// ALGORITHM=INSTANT: InnoDB rebuilds an empty table, such as the
	// server's copy, where it would change a table with rows instantly
	// (measured on 8.0.46, 2026-12-05).
	instant := ""
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(head)), "ALTER") && strings.TrimSpace(tail) != "" && !vectorDDLAlgorithm.MatchString(tail) {
		instant = ", ALGORITHM=INSTANT"
	}
	return "CALL mysql.cloudsql_vector_alter(DATABASE(), " + dbArg + ", " + sqlString(tbl) + ", " + sqlString(head) + ", " + sqlString(tail) + ", " + sqlString(instant) + ")", true
}

// vectorDDLGuarder is an engine that says whether a table of a name has a
// vector index.
type vectorDDLGuarder interface {
	HasVectorIndexNamed(ctx context.Context, db, tbl string) (bool, error)
}

// HasVectorIndexNamed reports whether a table named tbl, in schema db or,
// when db is "", in any schema, has a vector index, as
// mysql.cloudsql_vector_indexes records them.
func (m *MySQL) HasVectorIndexNamed(ctx context.Context, db, tbl string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, engineTimeout)
	defer cancel()
	conn, err := m.db()
	if err != nil {
		return false, err
	}
	defer conn.Close()
	var n int
	q := "SELECT COUNT(*) FROM mysql.cloudsql_vector_indexes WHERE tbl = ?"
	args := []any{tbl}
	if db != "" {
		q += " AND db = ?"
		args = append(args, db)
	}
	if err := conn.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, myError(err)
	}
	return n > 0, nil
}
