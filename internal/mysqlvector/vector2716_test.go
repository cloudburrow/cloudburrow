package mysqlvector

import (
	"strings"
	"testing"
)

// TestChangesColumn2716 (#2716): an ALTER TABLE with a MODIFY or CHANGE
// clause at its top level, in any case and after comments, is one that can
// restate a column's definition; a name, a string or a parenthesised
// expression that says MODIFY is not, nor is any other statement.
func TestChangesColumn2716(t *testing.T) {
	for _, c := range []struct {
		q    string
		want bool
	}{
		{"ALTER TABLE books MODIFY embedding VARBINARY(12)", true},
		{"alter table vec.books change column embedding embedding blob", true},
		{"/* a */ ALTER TABLE `books` ADD COLUMN n INT, MODIFY COLUMN title VARCHAR(40)", true},
		{"ALTER TABLE books ADD COLUMN `modify` INT", false},
		{"ALTER TABLE books ADD COLUMN c VARCHAR(9) DEFAULT 'MODIFY'", false},
		{"ALTER TABLE books ADD CONSTRAINT k CHECK (change > 0)", false},
		{"ALTER TABLE books DROP COLUMN embedding", false},
		{"ALTER TABLE books RENAME COLUMN a TO b", false},
		{"SELECT modify FROM books", false},
		{"CREATE INDEX i ON books (title)", false},
	} {
		if got := changesColumn(c.q); got != c.want {
			t.Errorf("changesColumn(%q) = %v, want %v", c.q, got, c.want)
		}
	}
}

// TestGuardVectorColumn2716 (#2716): a statement that modifies or changes
// a column of a table whose name has a vector embedding column goes
// through the server's mysql.cloudsql_vector_alter, which refuses a change
// of the column's COMMENT or type; any other statement on that table, and
// one on a table with neither a vector column nor a vector index, is sent
// as it is, without asking for the table's columns.
func TestGuardVectorColumn2716(t *testing.T) {
	var asked []string
	h := &hooks{
		has: func(db, tbl string) bool { return tbl == "indexed" },
		vecCol: func(db, tbl string) bool {
			asked = append(asked, db+"."+tbl)
			return tbl == "books"
		},
	}
	for _, c := range []struct{ q, want string }{
		{"ALTER TABLE books MODIFY embedding VARBINARY(12)",
			"CALL mysql.cloudsql_vector_alter(DATABASE(), NULL, 'books', 'ALTER TABLE ', ' MODIFY embedding VARBINARY(12)', ', ALGORITHM=INSTANT')"},
		{"ALTER TABLE vec.books CHANGE embedding embedding BLOB",
			"CALL mysql.cloudsql_vector_alter(DATABASE(), 'vec', 'books', 'ALTER TABLE ', ' CHANGE embedding embedding BLOB', ', ALGORITHM=INSTANT')"},
		{"ALTER TABLE books ADD COLUMN n INT", ""},
		{"ALTER TABLE books DROP COLUMN embedding", ""},
		{"ALTER TABLE other MODIFY embedding VARBINARY(12)", ""},
		{"ALTER TABLE indexed ADD COLUMN n INT",
			"CALL mysql.cloudsql_vector_alter(DATABASE(), NULL, 'indexed', 'ALTER TABLE ', ' ADD COLUMN n INT', ', ALGORITHM=INSTANT')"},
	} {
		got, changed, err := h.rewriteStatement(c.q)
		if err != nil {
			t.Errorf("%q: refused: %v", c.q, err)
			continue
		}
		if c.want == "" {
			if changed {
				t.Errorf("%q: sent as %q, want it as it is", c.q, got)
			}
			continue
		}
		if !changed || got != c.want {
			t.Errorf("%q: %q (%v), want %q", c.q, got, changed, c.want)
		}
	}
	if strings.Join(asked, " ") != ".books vec.books .other" {
		t.Errorf("asked for the vector columns of %q, want only the MODIFY and CHANGE statements' tables", asked)
	}
	// A statement the rewrite itself refuses is refused as before.
	if _, _, err := h.rewriteStatement("ALTER TABLE books DROP CHECK books_cloudsql_vector"); err == nil || err.Code != 1235 {
		t.Errorf("DROP CHECK of the vector constraint: %v, want 1235", err)
	}
}
