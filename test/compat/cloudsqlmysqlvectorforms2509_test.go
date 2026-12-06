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

// TestCloudSQLMySQLVectorQueryForms2509 (#2509): every approx_distance
// query of Google's Cloud SQL for MySQL vector search docs, copied
// verbatim, searches the vector index through the official Go connector:
// QUERIES goes up by one and no KNN fallback warning comes back. The
// examples are those of
// docs.cloud.google.com/sql/docs/mysql/search-filter-vector-embeddings
// (read 2026-12-03): "Ordering by distance" (approx_distance in ORDER BY,
// after FROM: Google's main example) and "Selecting the distance value"
// in both tabs, the WHERE filter, iterative filtering's EXPLAIN, and the
// walkthrough's two searches; and understand-example-embedding-workflow's
// search with @query_vector. The walkthrough's second search asks for
// cosine on its l2_squared index, which Google's own rule ("The vector
// index uses a different distance measure") makes a KNN fallback, so it
// is checked to fall back with that reason. Where an example has a
// placeholder (FROM table, embedding_name, limit_value) the placeholder
// is replaced by a real name and nothing else changes; the walkthrough's
// CREATE VECTOR INDEX names a column "embeddings" its table does not have,
// so the index is made on "embedding", and its INSERT's doubled
// parentheses are one pair.
// covers: sql.instances.insert, sql.instances.get, sql.instances.delete
func TestCloudSQLMySQLVectorQueryForms2509(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" || os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql,cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	name := "myvecform-" + fmt.Sprint(time.Now().UnixNano()%1e6)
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
	// The walkthrough's table, verbatim, and three more for the other
	// examples; an index needs 1,000 embeddings.
	exec("CREATE TABLE books(id INTEGER PRIMARY KEY AUTO_INCREMENT, title VARCHAR(60), embedding VECTOR(3) USING VARBINARY);")
	// The walkthrough's "VALUES ((1, ...))" is a row constructor MySQL
	// refuses (1136), so its row is inserted with one pair of parentheses.
	exec("INSERT INTO books VALUES (1, 'book title', string_to_vector('[1,2,3]'));")
	exec("CREATE TABLE products (id INT PRIMARY KEY, price INT, embedding VECTOR(3) USING VARBINARY)")
	exec("CREATE TABLE t1 (id INT PRIMARY KEY, next_id INT, embedding VECTOR(3) USING VARBINARY)")
	exec("CREATE TABLE items (id INT PRIMARY KEY, name VARCHAR(60), complaint_embedding VECTOR(3) USING VARBINARY)")
	var books, products, t1, items []string
	for i := 2; i <= 1001; i++ {
		v := fmt.Sprintf("string_to_vector('[%d,%d,%d]')", 1+i%7, 1+i%11, 1+i%13)
		books = append(books, fmt.Sprintf("(%d, 'book %d', %s)", i, i, v))
		products = append(products, fmt.Sprintf("(%d, %d, %s)", i, i%200, v))
		t1 = append(t1, fmt.Sprintf("(%d, %d, %s)", i, i%120, v))
		items = append(items, fmt.Sprintf("(%d, 'item %d', %s)", i, i, v))
	}
	exec("INSERT INTO books VALUES " + strings.Join(books, ","))
	exec("INSERT INTO products VALUES " + strings.Join(products, ","))
	exec("INSERT INTO t1 VALUES " + strings.Join(t1, ","))
	exec("INSERT INTO items VALUES " + strings.Join(items, ","))
	exec("commit;")
	exec("CREATE VECTOR INDEX vectorIndex ON dbname.books(embedding) USING SCANN QUANTIZER = SQ8 DISTANCE_MEASURE = l2_squared;")
	exec("CREATE VECTOR INDEX products_idx ON products(embedding) USING SCANN DISTANCE_MEASURE = COSINE")
	exec("CREATE VECTOR INDEX t1_idx ON t1(embedding) USING SCANN DISTANCE_MEASURE = L2_SQUARED")
	exec("CREATE VECTOR INDEX items_idx ON items(complaint_embedding) USING SCANN DISTANCE_MEASURE = COSINE")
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

	for _, c := range []struct {
		name, q, index string
		rows           int  // the rows Google's query returns; -1: any (post-filtering)
		explain        bool // EXPLAIN: no search runs, so QUERIES stays
	}{
		{"ordering by distance", `# Ordering by distance
SELECT title
FROM books
ORDER BY approx_distance(embedding, string_to_vector('[1,2,3]'), 'distance_measure=l2_squared')
LIMIT 4;`, "vectorIndex", 4, false},
		{"selecting the distance value (FROM table: products, embedding_name: embedding, limit_value: 4)", `# Selecting the distance value
SELECT
  approx_distance(
    embedding,
    string_to_vector('[1,2,3]'),
    'distance_measure=cosine,num_leaves_to_search=3')
    dist
FROM products
ORDER BY dist
LIMIT 4;`, "products_idx", 4, false},
		{"tab 2, ordering by distance", `# Ordering by distance
SELECT title
FROM books
ORDER BY approx_distance(embedding, string_to_vector('[1,2,3]'),
                         'distance_measure=l2_squared')
LIMIT 4;`, "vectorIndex", 4, false},
		{"tab 2, selecting the distance value (FROM table: books)", `# Selecting the distance value
SELECT
    approx_distance
        (embedding, string_to_vector('[1,2,3]'),
         'distance_measure=l2_squared') dist
FROM books
ORDER BY dist
LIMIT 4;`, "vectorIndex", 4, false},
		{"filter", `SELECT id FROM products WHERE price < 100
ORDER BY approx_distance(embedding, @query_vector,'distance_measure=cosine')
LIMIT 11;`, "products_idx", -1, false},
		{"iterative filtering's EXPLAIN", `EXPLAIN FORMAT=TREE
SELECT * FROM t1 WHERE next_id BETWEEN 15 AND 100
ORDER BY approx_distance(embedding, string_to_vector('[1,2,3]'), 'distance_measure=l2_squared')
LIMIT 10;`, "t1_idx", 1, true},
		{"iterative filtering's query", `SELECT * FROM t1 WHERE next_id BETWEEN 15 AND 100
ORDER BY approx_distance(embedding, string_to_vector('[1,2,3]'), 'distance_measure=l2_squared')
LIMIT 10;`, "t1_idx", -1, false},
		{"walkthrough", `SELECT title
FROM books
ORDER BY approx_distance(embedding, string_to_vector('[1,2,3]'), 'distance_measure=l2_squared')
LIMIT 4;`, "vectorIndex", 4, false},
		{"embedding workflow", `select id, name from items order by approx_distance(complaint_embedding , @query_vector,'distance_measure=cosine') limit 10;`, "items_idx", 10, false},
	} {
		before, f0 := queries(c.index), fallback()
		n, w := run(c.q)
		if w != "" {
			t.Errorf("%s: warnings %q, want none (an ANN search)", c.name, w)
		}
		if c.rows >= 0 && n != c.rows {
			t.Errorf("%s: %d rows, want %d", c.name, n, c.rows)
		}
		want := before + 1
		if c.explain {
			want = before
		}
		if got := queries(c.index); got != want {
			t.Errorf("%s: QUERIES of %s = %d, want %d", c.name, c.index, got, want)
		}
		if f := fallback(); f != f0 {
			t.Errorf("%s: cloudsql_vector_knn_fallback = %d, want %d", c.name, f, f0)
		}
	}

	// The walkthrough's second search asks for cosine on the l2_squared
	// index: Google's "different distance measure" fallback.
	before, f0 := queries("vectorIndex"), fallback()
	n, w := run(`SELECT approx_distance(embedding, string_to_vector('[1,2,3]'), 'distance_measure=cosine') dist
FROM books
ORDER BY dist
LIMIT 4;`)
	if want := "Warning 1105: Exact (KNN) search was performed instead of an ANN search: "; n != 4 || !strings.HasPrefix(w, want) || !strings.Contains(w, "different distance measure") {
		t.Errorf("cosine on the l2_squared index: %d rows, warnings %q; want 4 and one %q with the reason", n, w, want)
	}
	if got := queries("vectorIndex"); got != before {
		t.Errorf("QUERIES after a fallback = %d, want %d", got, before)
	}
	if f := fallback(); f != f0+1 {
		t.Errorf("cloudsql_vector_knn_fallback after a fallback = %d, want %d", f, f0+1)
	}

	// Forms the docs describe without an example: a subquery's search, a
	// join with a qualified column, comments and quoted names.
	for _, c := range []struct{ name, q, index string }{
		{"subquery", "SELECT p.id FROM products p WHERE p.id IN (SELECT id FROM (SELECT id FROM books ORDER BY approx_distance(embedding, @query_vector, 'distance_measure=l2_squared') LIMIT 5) s)", "vectorIndex"},
		{"join", "SELECT b.title FROM products AS p JOIN books b ON b.id = p.id WHERE p.price < 150 ORDER BY approx_distance(b.embedding, @query_vector, 'distance_measure=l2_squared') LIMIT 5", "vectorIndex"},
		{"comments and quotes", "SELECT /* FROM products */ `title`, 'LIMIT 20000' FROM -- FROM items\n `dbname`.`books` ORDER BY APPROX_DISTANCE(embedding, @query_vector, 'distance_measure=l2_squared') LIMIT 3", "vectorIndex"},
	} {
		before, f0 := queries(c.index), fallback()
		if _, w := run(c.q); w != "" {
			t.Errorf("%s: warnings %q, want none", c.name, w)
		}
		if got := queries(c.index); got != before+1 {
			t.Errorf("%s: QUERIES of %s = %d, want %d", c.name, c.index, got, before+1)
		}
		if f := fallback(); f != f0 {
			t.Errorf("%s: cloudsql_vector_knn_fallback = %d, want %d", c.name, f, f0)
		}
	}
}
