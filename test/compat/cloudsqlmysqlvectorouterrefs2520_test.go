//go:build compat

package compat

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	cloudsqlmysql "cloud.google.com/go/cloudsqlconn/mysql/mysql"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLMySQLVectorOuterRefs2520 (#2520): in a subquery, an
// unqualified embedding column that the subquery's table does not have is
// the outer table's (a correlated reference), as MySQL resolves a column,
// so approx_distance searches the outer table's index: in a scalar
// subquery, a comparison in WHERE, a derived table inside IN (MySQL 8.0.14 and later let
// it refer to the blocks around its own) and a LATERAL derived table. The
// subquery's own table still wins when it has the column; a derived table
// that is not LATERAL does not see the FROM clause it is in (MySQL's 1054).
// Google's search-filter-vector-embeddings (read 2026-12-05) shows no
// subquery or outer reference: UNVERIFIED (re-read 2026-12-05) that Cloud SQL resolves the base
// table the same way; the fallbacks follow its rules for the table the
// column resolves to.
// covers: sql.instances.insert, sql.instances.get, sql.instances.delete
func TestCloudSQLMySQLVectorOuterRefs2520(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" || os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql,cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	name := "myvecouter-" + fmt.Sprint(time.Now().UnixNano()%1e6)
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "MYSQL_8_0",
		Region: "us-central1", RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-custom-2-7680",
			DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql_vector", Value: "on"},
				{Name: "cloudsql_vector_max_mem_size", Value: "2147483648"}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if d, err := svc.Instances.Delete(project, name).Do(); err == nil {
			waitSQLOp(t, svc, project, d)
		}
	})
	waitSQLOp(t, svc, project, op)
	in, err := svc.Instances.Get(project, name).Do()
	if err != nil {
		t.Fatal(err)
	}
	drv := "cloudsql-" + name
	cleanup, err := cloudsqlmysql.RegisterDriver(drv, connectorOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	admin, err := sql.Open(drv, fmt.Sprintf("root:Root-pass1@%s(%s)/", drv, in.ConnectionName))
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE dbname"); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open(drv, fmt.Sprintf("root:Root-pass1@%s(%s)/dbname", drv, in.ConnectionName))
	if err != nil {
		t.Fatal(err)
	}
	// One connection: @query_vector is a session variable.
	db.SetMaxOpenConns(1)
	defer db.Close()
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec("CREATE TABLE books (id INT PRIMARY KEY, title VARCHAR(60), embedding VECTOR(3) USING VARBINARY)")
	exec("CREATE TABLE likes (id INT PRIMARY KEY, book_id INT, user_id INT)")
	exec("CREATE TABLE notes (id INT PRIMARY KEY, embedding VECTOR(3) USING VARBINARY)")
	exec("CREATE TABLE shelves (id INT PRIMARY KEY, label VARCHAR(60))")
	var books, likes, notes, shelves []string
	for i := 1; i <= 1000; i++ {
		v := fmt.Sprintf("string_to_vector('[%d,%d,%d]')", 1+i%7, 1+i%11, 1+i%13)
		books = append(books, fmt.Sprintf("(%d, 'book %d', %s)", i, i, v))
		if i > 40 {
			// Small: a correlated subquery runs once per outer row.
			continue
		}
		likes = append(likes, fmt.Sprintf("(%d, %d, %d)", i, 1+i%97, i%31))
		notes = append(notes, fmt.Sprintf("(%d, %s)", i, v))
		shelves = append(shelves, fmt.Sprintf("(%d, 'shelf %d')", i, i))
	}
	exec("INSERT INTO books VALUES " + strings.Join(books, ","))
	exec("INSERT INTO likes VALUES " + strings.Join(likes, ","))
	exec("INSERT INTO notes VALUES " + strings.Join(notes, ","))
	exec("INSERT INTO shelves VALUES " + strings.Join(shelves, ","))
	exec("CREATE VECTOR INDEX books_idx ON books(embedding) USING SCANN DISTANCE_MEASURE = L2_SQUARED")
	exec("SET @query_vector = string_to_vector('[1,2,3]')")

	queries := func(index string) int64 {
		t.Helper()
		var n int64
		if err := db.QueryRowContext(ctx, "SELECT QUERIES FROM information_schema.innodb_vector_indexes WHERE INDEX_NAME = ?", index).Scan(&n); err != nil {
			t.Fatalf("QUERIES of %s: %v", index, err)
		}
		return n
	}
	fallback := func() int64 {
		t.Helper()
		var n string
		var v int64
		if err := db.QueryRowContext(ctx, "SHOW global status LIKE '%cloudsql_vector_knn_fallback%'").Scan(&n, &v); err != nil {
			t.Fatalf("SHOW global status: %v", err)
		}
		return v
	}
	// run runs q, reads every row, and returns the rows and the
	// statement's warnings.
	run := func(q string) (int, string) {
		t.Helper()
		rs, err := db.QueryContext(ctx, q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		n := 0
		for rs.Next() {
			n++
		}
		if err := rs.Close(); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		ws, err := db.QueryContext(ctx, "SHOW WARNINGS")
		if err != nil {
			t.Fatal(err)
		}
		defer ws.Close()
		var out []string
		for ws.Next() {
			var level, msg string
			var code int
			if err := ws.Scan(&level, &code, &msg); err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprintf("%s %d: %s", level, code, msg))
		}
		return n, strings.Join(out, "\n")
	}

	// embedding is books', not likes': the search is books' index.
	const ad = "approx_distance(embedding, @query_vector, 'distance_measure=l2_squared')"
	for _, c := range []struct{ name, q string }{
		{"the issue, in a derived table inside IN", "SELECT title FROM books WHERE id IN (SELECT book_id FROM (SELECT book_id FROM likes ORDER BY " + ad + " LIMIT 5) l)"},
		{"scalar subquery", "SELECT title, (SELECT l.user_id FROM likes l ORDER BY " + ad + " LIMIT 1) u FROM books WHERE id <= 3"},
		{"comparison in WHERE", "SELECT title FROM books WHERE id <= 3 AND id <> (SELECT book_id FROM likes ORDER BY " + ad + " LIMIT 1)"},
		{"LATERAL", "SELECT b.title, x.user_id FROM books b, LATERAL (SELECT user_id FROM likes ORDER BY " + ad + " LIMIT 1) x WHERE b.id <= 3"},
		{"qualified by the outer table", "SELECT title, (SELECT user_id FROM likes ORDER BY approx_distance(books.embedding, @query_vector, 'distance_measure=l2_squared') LIMIT 1) u FROM books WHERE id <= 3"},
	} {
		before, f0 := queries("books_idx"), fallback()
		if n, w := run(c.q); w != "" || n == 0 {
			t.Errorf("%s: %d rows, warnings %q; want rows and no warning (an ANN search)", c.name, n, w)
		}
		if got := queries("books_idx"); got != before+1 {
			t.Errorf("%s: QUERIES of books_idx = %d, want %d", c.name, got, before+1)
		}
		if f := fallback(); f != f0 {
			t.Errorf("%s: cloudsql_vector_knn_fallback = %d, want %d", c.name, f, f0)
		}
	}

	// Fallbacks, by the rules for the table the column resolves to.
	for _, c := range []struct{ name, q, why string }{
		{"the outer table has no index", "SELECT id, (SELECT user_id FROM likes ORDER BY " + ad + " LIMIT 1) u FROM notes WHERE id <= 3", "no vector index"},
		{"the subquery's own table has the column", "SELECT title, (SELECT n.id FROM notes n ORDER BY " + ad + " LIMIT 1) n FROM books WHERE id <= 3", "no vector index"},
		{"an outer call and an inner one on books", "SELECT " + ad + " d, (SELECT user_id FROM likes ORDER BY " + ad + " LIMIT 1) u FROM books WHERE id <= 3 ORDER BY d LIMIT 3", "more than one approx_distance call"},
	} {
		before, f0 := queries("books_idx"), fallback()
		n, w := run(c.q)
		if want := "Warning 1105: Exact (KNN) search was performed instead of an ANN search: "; n == 0 || strings.Count(w, want) != 1 || !strings.Contains(w, c.why) {
			t.Errorf("%s: %d rows, warnings %q; want rows and one %q with %q", c.name, n, w, want, c.why)
		}
		if got := queries("books_idx"); got != before {
			t.Errorf("%s: QUERIES of books_idx = %d, want %d", c.name, got, before)
		}
		if f := fallback(); f != f0+1 {
			t.Errorf("%s: cloudsql_vector_knn_fallback = %d, want %d", c.name, f, f0+1)
		}
	}

	// MySQL's own 1054: no table the subquery sees has the column, and a
	// derived table that is not LATERAL does not see its FROM clause.
	for _, c := range []struct{ name, q, want string }{
		{"no table has it", "SELECT (SELECT user_id FROM likes ORDER BY " + ad + " LIMIT 1) u FROM shelves", "Error 1054 (42S22): Unknown column 'embedding' in 'order clause'"},
		{"a derived table beside books", "SELECT b.title FROM books b, (SELECT user_id FROM likes ORDER BY " + ad + " LIMIT 1) x", "Error 1054 (42S22): Unknown column 'embedding' in 'order clause'"},
	} {
		before, f0 := queries("books_idx"), fallback()
		rs, err := db.QueryContext(ctx, c.q)
		if err == nil {
			rs.Close()
		}
		if err == nil || err.Error() != c.want {
			t.Errorf("%s: %v; want %q", c.name, err, c.want)
		}
		if got := queries("books_idx"); got != before {
			t.Errorf("%s: QUERIES of books_idx = %d, want %d", c.name, got, before)
		}
		if f := fallback(); f != f0 {
			t.Errorf("%s: cloudsql_vector_knn_fallback = %d, want %d", c.name, f, f0)
		}
	}
}
