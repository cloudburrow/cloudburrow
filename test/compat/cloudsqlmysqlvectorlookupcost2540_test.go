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

// TestCloudSQLMySQLVectorLookupCost2540 (#2540): the ANN-or-KNN decision
// is made once per statement execution, not for every row a block reads,
// so a correlated subquery over 1000 rows inside a query over 1000 rows
// (a million inner row reads) finishes in seconds, as on Cloud SQL, with
// the same rows as the exact distance gives and the same counts: one ANN
// query or one fallback per statement. Before #2540 the issue's query did
// not finish in 8 minutes.
// covers: sql.instances.insert, sql.instances.get, sql.instances.delete
func TestCloudSQLMySQLVectorLookupCost2540(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" || os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql,cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	name := "myveccost-" + fmt.Sprint(time.Now().UnixNano()%1e6)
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
	var books, likes []string
	for i := 1; i <= 1000; i++ {
		books = append(books, fmt.Sprintf("(%d, 'book %d', string_to_vector('[%d,%d,%d]'))", i, i, 1+i%7, 1+i%11, 1+i%13))
		likes = append(likes, fmt.Sprintf("(%d, %d, %d)", i, 1+i%997, i%31))
	}
	exec("INSERT INTO books VALUES " + strings.Join(books, ","))
	exec("INSERT INTO likes VALUES " + strings.Join(likes, ","))
	exec("CREATE VECTOR INDEX books_idx ON books(embedding) USING SCANN DISTANCE_MEASURE = L2_SQUARED")
	exec("SET @query_vector = string_to_vector('[1,2,3]')")

	queries := func() int64 {
		t.Helper()
		var n int64
		if err := db.QueryRowContext(ctx, "SELECT QUERIES FROM information_schema.innodb_vector_indexes WHERE INDEX_NAME = 'books_idx'").Scan(&n); err != nil {
			t.Fatalf("QUERIES of books_idx: %v", err)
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
	// rows runs q and returns its rows, one string each, how long it took
	// and the statement's warnings.
	rows := func(q string) ([]string, time.Duration, string) {
		t.Helper()
		start := time.Now()
		rs, err := db.QueryContext(ctx, q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		cols, _ := rs.Columns()
		var out []string
		for rs.Next() {
			vals := make([]sql.NullString, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := rs.Scan(ptrs...); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
			var row []string
			for _, v := range vals {
				row = append(row, fmt.Sprintf("%v/%s", v.Valid, v.String))
			}
			out = append(out, strings.Join(row, "|"))
		}
		if err := rs.Close(); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		took := time.Since(start)
		ws, err := db.QueryContext(ctx, "SHOW WARNINGS")
		if err != nil {
			t.Fatal(err)
		}
		defer ws.Close()
		var warns []string
		for ws.Next() {
			var level, msg string
			var code int
			if err := ws.Scan(&level, &code, &msg); err != nil {
				t.Fatal(err)
			}
			warns = append(warns, fmt.Sprintf("%s %d: %s", level, code, msg))
		}
		return out, took, strings.Join(warns, "\n")
	}

	// Each query is compared with the same query on the exact distance,
	// l2_squared_distance, which the connector does not rewrite. A
	// statement over 1000 x 1000 rows takes about a second locally; 30 s
	// leaves room for a loaded machine while catching a per-row lookup
	// (minutes).
	const ad = "approx_distance(embedding, @query_vector, 'distance_measure=l2_squared')"
	const exact = "l2_squared_distance(embedding, @query_vector)"
	const limit = 30 * time.Second
	for _, c := range []struct {
		name, q string
		n       int
		why     string // a fallback's reason; "" for an ANN search
	}{
		// The issue's query: books' index has two calls (the outer one and
		// the correlated inner one), so it falls back.
		{"the issue: an outer call and a correlated inner one", "SELECT " + ad + " d, (SELECT user_id FROM likes ORDER BY " + ad + ", id LIMIT 1) u FROM books ORDER BY d, id LIMIT 3", 3, "more than one approx_distance call"},
		{"a correlated scalar subquery for every book", "SELECT id, (SELECT l.user_id FROM likes l ORDER BY " + ad + ", l.id LIMIT 1) u FROM books ORDER BY id", 1000, ""},
		{"a correlated subquery in WHERE", "SELECT id FROM books b WHERE b.id <> (SELECT l.book_id FROM likes l ORDER BY " + ad + ", l.id LIMIT 1) ORDER BY id LIMIT 10", 10, ""},
		{"a join the server resolves", "SELECT b.id FROM books b JOIN likes l ON l.book_id = b.id ORDER BY " + ad + ", b.id, l.id LIMIT 5", 5, ""},
		{"one table, decided by name", "SELECT id FROM books ORDER BY " + ad + ", id LIMIT 5", 5, ""},
	} {
		want, _, _ := rows(strings.ReplaceAll(c.q, ad, exact))
		before, f0 := queries(), fallback()
		got, took, w := rows(c.q)
		t.Logf("%s: %d rows in %v", c.name, len(got), took)
		if took > limit {
			t.Errorf("%s: took %v, want under %v", c.name, took, limit)
		}
		if len(got) != c.n || strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("%s: %d rows %q, want %d rows %q (the exact distance's)", c.name, len(got), firstRows2540(got, 5), c.n, firstRows2540(want, 5))
		}
		q, f := queries(), fallback()
		if c.why == "" {
			if w != "" || q != before+1 || f != f0 {
				t.Errorf("%s: warnings %q, QUERIES +%d, fallbacks +%d; want an ANN search (no warning, +1, +0)", c.name, w, q-before, f-f0)
			}
			continue
		}
		if wantW := "Warning 1105: Exact (KNN) search was performed instead of an ANN search: "; strings.Count(w, wantW) != 1 || !strings.Contains(w, c.why) ||
			q != before || f != f0+1 {
			t.Errorf("%s: warnings %q, QUERIES +%d, fallbacks +%d; want one fallback for %q (+0, +1)", c.name, w, q-before, f-f0, c.why)
		}
	}
}

// firstRows2540 returns at most n of s.
func firstRows2540(s []string, n int) []string {
	if len(s) > n {
		return s[:n]
	}
	return s
}
