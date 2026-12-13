package mysqlvector

import (
	"bytes"
	"strings"
	"sync/atomic"
	"testing"
)

// TestGuardVectorDDL (#2464): a statement altering a table whose name has
// a vector index becomes the server's mysql.cloudsql_vector_alter call,
// with the text around the table's name; any other statement, a table
// without one, and a statement that only renames are sent as they are.
func TestGuardVectorDDL(t *testing.T) {
	has := func(db, tbl string) bool { return tbl == "books" && (db == "" || db == "lib") }
	for _, c := range []struct{ q, want string }{
		{"ALTER TABLE books FORCE", "CALL mysql.cloudsql_vector_alter(DATABASE(), NULL, 'books', 'ALTER TABLE ', ' FORCE', ', ALGORITHM=INSTANT')"},
		{"  alter table `lib`.`books` MODIFY n BIGINT;", "CALL mysql.cloudsql_vector_alter(DATABASE(), 'lib', 'books', '  alter table ', ' MODIFY n BIGINT', ', ALGORITHM=INSTANT')"},
		{"ALTER TABLE books /* why */ DROP PRIMARY KEY", "CALL mysql.cloudsql_vector_alter(DATABASE(), NULL, 'books', 'ALTER TABLE ', '           DROP PRIMARY KEY', ', ALGORITHM=INSTANT')"},
		{"ALTER TABLE books ADD CONSTRAINT c CHECK (title <> 'it''s')", "CALL mysql.cloudsql_vector_alter(DATABASE(), NULL, 'books', 'ALTER TABLE ', ' ADD CONSTRAINT c CHECK (title <> ''it''''s'')', ', ALGORITHM=INSTANT')"},
		{"DROP INDEX `PRIMARY` ON books", "CALL mysql.cloudsql_vector_alter(DATABASE(), NULL, 'books', 'DROP INDEX `PRIMARY` ON ', '', '')"},
		{"CREATE UNIQUE INDEX i USING BTREE ON lib.books (n) ALGORITHM=INPLACE", "CALL mysql.cloudsql_vector_alter(DATABASE(), 'lib', 'books', 'CREATE UNIQUE INDEX i USING BTREE ON ', ' (n) ALGORITHM=INPLACE', '')"},
		{"ALTER TABLE books ADD COLUMN c INT, ALGORITHM=COPY", "CALL mysql.cloudsql_vector_alter(DATABASE(), NULL, 'books', 'ALTER TABLE ', ' ADD COLUMN c INT, ALGORITHM=COPY', '')"},
		{"ALTER TABLE other.books FORCE", ""},
		{"ALTER TABLE other FORCE", ""},
		{"ALTER TABLE books RENAME TO b2", ""},
		// #2545: an ALTER TABLE that also renames is checked without its
		// rename clause, and run whole, the target in the caller's database.
		{"ALTER TABLE books FORCE, RENAME AS b2", "CALL mysql.cloudsql_vector_alter_renaming(DATABASE(), NULL, 'books', 'ALTER TABLE ', ' FORCE', " +
			"CONCAT(' FORCE, RENAME AS ', CONCAT('`', REPLACE(DATABASE(), '`', '``'), '`'), '.', '`b2`', ''), ', ALGORITHM=INSTANT')"},
		{"RENAME TABLE books TO b2", ""},
		{"SELECT * FROM books", ""},
		{"DROP TABLE books", ""},
	} {
		got, ok := guardVectorDDL(c.q, has)
		if c.want == "" {
			if ok {
				t.Errorf("%q: guarded as %q, want it sent as it is", c.q, got)
			}
			continue
		}
		if !ok || got != c.want {
			t.Errorf("%q: %q (%v), want %q", c.q, got, ok, c.want)
		}
	}
	// ALTER TABLE ... RENAME COLUMN is not a rename of the table.
	if _, ok := guardVectorDDL("ALTER TABLE books RENAME COLUMN id TO book_id", has); !ok {
		t.Error("ALTER TABLE books RENAME COLUMN: not guarded")
	}
}

// TestCopyVectorCommandsGuarded (#2464): the connector sends a guarded
// statement as the call, and arms the MUTATIONS triggers' sync as the
// original statement would (#2475).
func TestCopyVectorCommandsGuarded(t *testing.T) {
	has := func(db, tbl string) bool { return tbl == "books" }
	var in bytes.Buffer
	in.Write(myPacket(0, append([]byte{myComQuery}, "ALTER TABLE books DROP INDEX books_idx"...)))
	var up, toClient bytes.Buffer
	a := new(atomic.Bool)
	_ = copyVectorCommandsGuarded(&up, &in, &toClient, 0, a, nil, nil, has)
	got := up.String()
	if !strings.Contains(got, "CALL mysql.cloudsql_vector_alter(DATABASE(), NULL, 'books', 'ALTER TABLE ', ' DROP INDEX books_idx', ', ALGORITHM=INSTANT')") {
		t.Errorf("sent %q, want the guarded call", got)
	}
	if !a.Load() {
		t.Error("a guarded ALTER TABLE did not arm the triggers' sync")
	}
	if toClient.Len() != 0 {
		t.Errorf("answered the client %q itself", toClient.String())
	}
}
