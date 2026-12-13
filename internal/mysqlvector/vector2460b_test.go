package mysqlvector

import "testing"

// TestVectorColumnComment2460 checks the COMMENT a vector column carries
// (Google: "adds a special COMMENT annotation and CONSTRAINT rule to the
// column"; "the vector embedding column annotation is visible as a
// comment"), last in the column's definition so that a COMMENT of the
// user's cannot replace it ("You can't modify or delete the comment or
// constraint").
func TestVectorColumnComment2460(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"CREATE TABLE t (id INT PRIMARY KEY, e VECTOR(3) USING VARBINARY NOT NULL COMMENT 'mine', title VARCHAR(10))",
			"CREATE TABLE t (id INT PRIMARY KEY, e VARBINARY(12) CONSTRAINT `t_cloudsql_vector` CHECK (octet_length(e) = 12) NOT NULL COMMENT 'mine' COMMENT 'cloudsql_vector VECTOR(3) USING VARBINARY', title VARCHAR(10))"},
		{"ALTER TABLE t ADD COLUMN e VECTOR(2) USING VARBINARY DEFAULT (string_to_vector('[1,2]')) ;",
			"ALTER TABLE t ADD COLUMN e VARBINARY(8) CONSTRAINT `t_cloudsql_vector` CHECK (octet_length(e) = 8) DEFAULT (string_to_vector('[1,2]')) COMMENT 'cloudsql_vector VECTOR(2) USING VARBINARY' ;"},
		{"CREATE TABLE t (e VECTOR(1) USING VARBINARY /* a, comment ) */ NULL, PRIMARY KEY (e))",
			"CREATE TABLE t (e VARBINARY(4) CONSTRAINT `t_cloudsql_vector` CHECK (octet_length(e) = 4) /* a, comment ) */ NULL COMMENT 'cloudsql_vector VECTOR(1) USING VARBINARY', PRIMARY KEY (e))"},
	} {
		got, changed, err := RewriteVectorSQL(c.in)
		if err != nil || !changed || got != c.want {
			t.Errorf("RewriteVectorSQL(%q) = %q, %v, %v; want %q", c.in, got, changed, err, c.want)
		}
	}
}

// TestVectorConstraintChange2460 refuses dropping or altering a vector
// column's CONSTRAINT, and leaves every other constraint alone.
func TestVectorConstraintChange2460(t *testing.T) {
	for _, q := range []string{
		"ALTER TABLE books DROP CHECK books_cloudsql_vector",
		"alter table books drop constraint `books_cloudsql_vector`",
		"ALTER TABLE books ALTER CHECK books_cloudsql_vector NOT ENFORCED",
		"ALTER TABLE db.books ADD COLUMN x INT, DROP CONSTRAINT Books_CloudSQL_Vector",
	} {
		_, _, err := RewriteVectorSQL(q)
		if err == nil || err.Code != 1235 || err.SQLState != "42000" {
			t.Errorf("RewriteVectorSQL(%q) error = %v, want 1235 (42000)", q, err)
		}
	}
	for _, q := range []string{
		"ALTER TABLE books DROP CHECK books_chk_1",
		"SELECT 'DROP CHECK books_cloudsql_vector' FROM vector_notes",
		"ALTER TABLE books COMMENT 'DROP CONSTRAINT t_cloudsql_vector'",
	} {
		if _, _, err := RewriteVectorSQL(q); err != nil {
			t.Errorf("RewriteVectorSQL(%q) = %v, want no refusal", q, err)
		}
	}
}
