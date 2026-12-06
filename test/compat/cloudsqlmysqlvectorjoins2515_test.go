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

// TestCloudSQLMySQLVectorJoins2515 (#2515): in a join, approx_distance on
// an unqualified embedding column searches the index of the table that has
// the column, as MySQL resolves the column, whichever place that table has
// in the join; a column two tables have is MySQL's error 1052 and one no
// table has its 1054. Google's search-filter-vector-embeddings (read
// 2026-12-03) shows no join, so the fallbacks follow its rules for the
// base table the column resolves to: "There's no vector index on the base
// table" (no index on that table, or a derived table's column) and "more
// than one approx_distance call on the same base table", which counts a
// qualified call and an unqualified one on the same table together.
// covers: sql.instances.insert, sql.instances.get, sql.instances.delete
func TestCloudSQLMySQLVectorJoins2515(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" || os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql,cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	name := "myvecjoin-" + fmt.Sprint(time.Now().UnixNano()%1e6)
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
	exec("CREATE TABLE authors (id INT PRIMARY KEY, name VARCHAR(60))")
	exec("CREATE TABLE books (id INT PRIMARY KEY, author_id INT, title VARCHAR(60), embedding VECTOR(3) USING VARBINARY)")
	exec("CREATE TABLE shelves (id INT PRIMARY KEY, label VARCHAR(60))")
	exec("CREATE TABLE notes (id INT PRIMARY KEY, embedding VECTOR(3) USING VARBINARY)")
	exec("CREATE TABLE drafts (id INT PRIMARY KEY, body_embedding VECTOR(3) USING VARBINARY)")
	var authors, books, shelves, notes []string
	for i := 1; i <= 1000; i++ {
		v := fmt.Sprintf("string_to_vector('[%d,%d,%d]')", 1+i%7, 1+i%11, 1+i%13)
		authors = append(authors, fmt.Sprintf("(%d, 'author %d')", i, i))
		books = append(books, fmt.Sprintf("(%d, %d, 'book %d', %s)", i, 1+i%50, i, v))
		shelves = append(shelves, fmt.Sprintf("(%d, 'shelf %d')", i, i))
		notes = append(notes, fmt.Sprintf("(%d, %s)", i, v))
	}
	exec("INSERT INTO authors VALUES " + strings.Join(authors, ","))
	exec("INSERT INTO books VALUES " + strings.Join(books, ","))
	exec("INSERT INTO shelves VALUES " + strings.Join(shelves, ","))
	exec("INSERT INTO notes VALUES " + strings.Join(notes, ","))
	exec("INSERT INTO drafts SELECT id, embedding FROM notes")
	exec("CREATE VECTOR INDEX books_idx ON books(embedding) USING SCANN DISTANCE_MEASURE = L2_SQUARED")
	exec("CREATE VECTOR INDEX drafts_idx ON drafts(body_embedding) USING SCANN DISTANCE_MEASURE = L2_SQUARED")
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

	// The unqualified column is books': it searches books' index, first,
	// second or third in the join, in a subquery's join, through a comma
	// join, an outer join and with a database name.
	const ad = "approx_distance(embedding, @query_vector, 'distance_measure=l2_squared')"
	for _, c := range []struct{ name, q, index string }{
		{"second table (the issue)", "SELECT b.title FROM authors a JOIN books b ON a.id = b.author_id ORDER BY " + ad + " LIMIT 4", "books_idx"},
		{"first table", "SELECT b.title FROM books b JOIN authors a ON a.id = b.author_id ORDER BY " + ad + " LIMIT 4", "books_idx"},
		{"third table, comma join", "SELECT books.title FROM authors, shelves, dbname.books WHERE authors.id = books.author_id AND shelves.id = books.id ORDER BY " + ad + " LIMIT 4", "books_idx"},
		{"left join, select list", "SELECT " + ad + " dist FROM authors a LEFT JOIN books b ON a.id = b.author_id WHERE b.id IS NOT NULL ORDER BY dist LIMIT 4", "books_idx"},
		{"subquery's join", "SELECT label FROM shelves WHERE id IN (SELECT b.id FROM (SELECT b.id FROM authors a JOIN books b ON a.id = b.author_id ORDER BY " + ad + " LIMIT 5) b)", "books_idx"},
		{"other column name", "SELECT d.id FROM authors a JOIN drafts d ON a.id = d.id ORDER BY approx_distance(body_embedding, @query_vector, 'distance_measure=l2_squared') LIMIT 4", "drafts_idx"},
	} {
		before, f0 := queries(c.index), fallback()
		if n, w := run(c.q); w != "" || n == 0 {
			t.Errorf("%s: %d rows, warnings %q; want rows and no warning (an ANN search)", c.name, n, w)
		}
		if got := queries(c.index); got != before+1 {
			t.Errorf("%s: QUERIES of %s = %d, want %d", c.name, c.index, got, before+1)
		}
		if f := fallback(); f != f0 {
			t.Errorf("%s: cloudsql_vector_knn_fallback = %d, want %d", c.name, f, f0)
		}
	}

	// Fallbacks, by the rules for the table the column resolves to.
	for _, c := range []struct{ name, q, why string }{
		{"the column's table has no index", "SELECT n.id FROM authors a JOIN notes n ON a.id = n.id ORDER BY " + ad + " LIMIT 4", "no vector index"},
		{"a derived table's column", "SELECT a.id FROM authors a JOIN (SELECT id, embedding FROM books) s ON a.id = s.id ORDER BY " + ad + " LIMIT 4", "no vector index"},
		{"two calls on books, one qualified", "SELECT " + ad + " d FROM authors a JOIN books b ON a.id = b.author_id ORDER BY approx_distance(b.embedding, @query_vector, 'distance_measure=l2_squared') LIMIT 4", "more than one approx_distance call"},
		{"two unqualified calls on books", "SELECT " + ad + " d FROM authors a JOIN books b ON a.id = b.author_id ORDER BY " + ad + " LIMIT 4", "more than one approx_distance call"},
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

	// MySQL's own errors: a column two tables have, and one none has.
	for _, c := range []struct{ name, q, want string }{
		{"ambiguous", "SELECT b.id FROM books b JOIN notes n ON b.id = n.id ORDER BY " + ad + " LIMIT 4", "Error 1052 (23000): Column 'embedding' in order clause is ambiguous"},
		{"ambiguous, select list", "SELECT " + ad + " d FROM books b JOIN notes n ON b.id = n.id ORDER BY d LIMIT 4", "Error 1052 (23000): Column 'embedding' in field list is ambiguous"},
		{"unknown", "SELECT a.id FROM authors a JOIN shelves s ON a.id = s.id ORDER BY " + ad + " LIMIT 4", "Error 1054 (42S22): Unknown column 'embedding' in 'order clause'"},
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
