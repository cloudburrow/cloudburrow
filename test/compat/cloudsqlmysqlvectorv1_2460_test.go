//go:build compat

package compat

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	cloudsqlmysql "cloud.google.com/go/cloudsqlconn/mysql/mysql"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLMySQLVectorOn84_2460 (#2460, #2463): Cloud SQL for MySQL's
// vector search on MYSQL_8_4, as docs.cloud.google.com/sql/docs/mysql/
// vector-search, create-manage-vector-indexes and
// search-filter-vector-embeddings give it (read 2026-12-12), through the
// official sqladmin client and the official Go connector:
//   - a vector column carries Cloud SQL's COMMENT and CONSTRAINT, which
//     SHOW CREATE TABLE shows and which can't be modified or dropped;
//   - innodb_vector_indexes "lists all the vector indexes that are opened
//     in the memory after restart", innodb_all_vector_indexes every one
//     "even if they aren't opened in the memory yet": an index is open
//     once built, closed by a restart, and open again once searched;
//     innodb_vector_indexes_memory follows the open ones;
//   - "The vector index is ... invisible" and "The optimizer calculates
//     that it's more efficient to use KNN" fall back to KNN with a
//     warning and count in cloudsql_vector_knn_fallback;
//   - the ANN search returns the exact nearest rows.
//
// covers: sql.instances.insert, sql.instances.get, sql.instances.restart, sql.instances.delete
func TestCloudSQLMySQLVectorOn84_2460(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" || os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql,cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	name := "myvec84-" + fmt.Sprint(time.Now().UnixNano()%1e6)
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "MYSQL_8_4",
		Region: "us-central1", RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-custom-2-7680",
			DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql_vector", Value: "on"}}}}).Do()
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
	open := func(database string) *sql.DB {
		t.Helper()
		db, err := sql.Open(drv, fmt.Sprintf("root:Root-pass1@%s(%s)/%s", drv, in.ConnectionName, database))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		return db
	}
	db := open("")
	defer func() { db.Close() }()
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var version string
	if err := db.QueryRowContext(ctx, "SELECT VERSION()").Scan(&version); err != nil || !strings.HasPrefix(version, "8.4.") {
		t.Fatalf("VERSION() = %q, %v; want 8.4.x", version, err)
	}
	exec("CREATE DATABASE vec")
	db.Close()
	db = open("vec")

	// The column's COMMENT and CONSTRAINT: a COMMENT of the user's does
	// not replace Cloud SQL's, and its CONSTRAINT can't be dropped.
	exec("CREATE TABLE books (id INT PRIMARY KEY, embedding VECTOR(3) USING VARBINARY COMMENT 'mine')")
	showCreate := func() string {
		t.Helper()
		var tbl, ddl string
		if err := db.QueryRowContext(ctx, "SHOW CREATE TABLE books").Scan(&tbl, &ddl); err != nil {
			t.Fatal(err)
		}
		return ddl
	}
	ddl := showCreate()
	for _, want := range []string{"`embedding` varbinary(12) DEFAULT NULL COMMENT 'cloudsql_vector VECTOR(3) USING VARBINARY'",
		"CONSTRAINT `books_cloudsql_vector` CHECK ((length(`embedding`) = 12))"} {
		if !strings.Contains(ddl, want) {
			t.Errorf("SHOW CREATE TABLE = %s\nwant it to contain %s", ddl, want)
		}
	}
	if strings.Contains(ddl, "'mine'") {
		t.Errorf("SHOW CREATE TABLE kept the user's COMMENT: %s", ddl)
	}
	for _, q := range []string{"ALTER TABLE books DROP CHECK books_cloudsql_vector", "ALTER TABLE books DROP CONSTRAINT books_cloudsql_vector",
		"ALTER TABLE books ALTER CHECK books_cloudsql_vector NOT ENFORCED"} {
		if _, err := db.ExecContext(ctx, q); err == nil || !strings.Contains(err.Error(), "1235") {
			t.Errorf("%s: %v, want error 1235", q, err)
		}
	}
	if got := showCreate(); got != ddl {
		t.Errorf("SHOW CREATE TABLE after the refused changes = %s, want %s", got, ddl)
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO books VALUES (0, string_to_vector('[1,2]'))"); err == nil {
		t.Error("a 2-dimension vector in a VECTOR(3) column was accepted")
	}

	type row struct {
		id int
		d  float64
	}
	var want []row
	var parts []string
	for i := 1; i <= 1000; i++ {
		a, b, c := i%7, i%11, i%13
		parts = append(parts, fmt.Sprintf("(%d, string_to_vector('[%d,%d,%d]'))", i, a, b, c))
		want = append(want, row{i, float64((a-3)*(a-3) + (b-5)*(b-5) + (c-7)*(c-7))})
	}
	exec("INSERT INTO books VALUES " + strings.Join(parts, ","))
	sort.SliceStable(want, func(i, j int) bool { return want[i].d < want[j].d })
	exec("CREATE VECTOR INDEX books_idx ON books(embedding) USING SCANN DISTANCE_MEASURE = L2_SQUARED NUM_LEAVES = 10")

	opened := func() []string {
		t.Helper()
		rs, err := db.QueryContext(ctx, "SELECT TABLE_NAME FROM information_schema.innodb_vector_indexes")
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		var out []string
		for rs.Next() {
			var s string
			if err := rs.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		return out
	}
	all := func() int {
		t.Helper()
		var n int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.innodb_all_vector_indexes").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	memory := func() (index, loaded int64) {
		t.Helper()
		if err := db.QueryRowContext(ctx, "SELECT INDEX_MEMORY, LOADED_INDEX FROM information_schema.innodb_vector_indexes_memory").Scan(&index, &loaded); err != nil {
			t.Fatal(err)
		}
		return index, loaded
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
	// search runs q and returns its ids and the statement's warnings.
	search := func(q string) ([]int, string) {
		t.Helper()
		rs, err := db.QueryContext(ctx, q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		var ids []int
		for rs.Next() {
			var id int
			var d float64
			if err := rs.Scan(&id, &d); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := rs.Close(); err != nil {
			t.Fatal(err)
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
		return ids, strings.Join(out, "\n")
	}
	ann := func(limit int) string {
		return fmt.Sprintf("SELECT id, approx_distance(embedding, string_to_vector('[3,5,7]'), 'distance_measure=l2_squared') AS d FROM books ORDER BY d, id LIMIT %d", limit)
	}

	// Built: open.
	if got := opened(); strings.Join(got, ",") != "vec.books" {
		t.Errorf("innodb_vector_indexes after CREATE VECTOR INDEX = %q, want [vec.books]", got)
	}
	if idx, n := memory(); idx != 10*3*4*2 || n != 1 {
		t.Errorf("innodb_vector_indexes_memory after CREATE VECTOR INDEX = %d, %d; want %d, 1", idx, n, 10*3*4*2)
	}

	// A restart closes it; innodb_all_vector_indexes still lists it.
	rop, err := svc.Instances.Restart(project, name).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, project, rop)
	db.Close()
	db = open("vec")
	if got := opened(); len(got) != 0 {
		t.Errorf("innodb_vector_indexes after a restart = %q, want none", got)
	}
	if n := all(); n != 1 {
		t.Errorf("innodb_all_vector_indexes after a restart = %d rows, want 1", n)
	}
	if idx, n := memory(); idx != 0 || n != 0 {
		t.Errorf("innodb_vector_indexes_memory after a restart = %d, %d; want 0, 0", idx, n)
	}
	f0 := fallback()

	// An ANN search opens it, with the exact nearest rows.
	ids, w := search(ann(5))
	if w != "" {
		t.Errorf("an ANN search's warnings = %q", w)
	}
	for i := range ids {
		if i >= len(want) || ids[i] != want[i].id {
			t.Errorf("ANN search ids = %v, want the first five of %v", ids, want[:5])
			break
		}
	}
	if len(ids) != 5 {
		t.Errorf("ANN search returned %d rows, want 5", len(ids))
	}
	if got := opened(); strings.Join(got, ",") != "vec.books" {
		t.Errorf("innodb_vector_indexes after an ANN search = %q, want [vec.books]", got)
	}
	if idx, n := memory(); idx != 10*3*4*2 || n != 1 {
		t.Errorf("innodb_vector_indexes_memory after an ANN search = %d, %d; want %d, 1", idx, n, 10*3*4*2)
	}
	var queries int64
	if err := db.QueryRowContext(ctx, "SELECT QUERIES FROM information_schema.innodb_vector_indexes WHERE INDEX_NAME = 'books_idx'").Scan(&queries); err != nil || queries != 1 {
		t.Errorf("QUERIES after a restart and one ANN search = %d, %v; want 1", queries, err)
	}
	if f := fallback(); f != f0 {
		t.Errorf("cloudsql_vector_knn_fallback after an ANN search = %d, want %d", f, f0)
	}

	// The two further documented fallbacks, each with its warning.
	knn := "Warning 1105: Exact (KNN) search was performed instead of an ANN search: "
	n := f0
	exec("ALTER TABLE books ALTER INDEX books_idx INVISIBLE")
	if _, w := search(ann(5)); !strings.HasPrefix(w, knn) || !strings.Contains(w, "invisible") {
		t.Errorf("warnings of a search with the index invisible = %q", w)
	}
	n++
	exec("ALTER TABLE books ALTER INDEX books_idx VISIBLE")
	if _, w := search(ann(5)); w != "" {
		t.Errorf("warnings of a search with the index visible again = %q", w)
	}
	// A LIMIT of at least the table's rows: every row is read either way.
	if ids, w := search(ann(5000)); !strings.HasPrefix(w, knn) || !strings.Contains(w, "optimizer") || len(ids) != 1000 {
		t.Errorf("a search with LIMIT 5000 on 1000 rows: %d rows, warnings %q", len(ids), w)
	}
	n++
	// A table emptied down to a few rows, once the optimizer's statistics
	// know it.
	exec("DELETE FROM books WHERE id > 3")
	exec("ANALYZE TABLE books")
	if ids, w := search(ann(5)); !strings.HasPrefix(w, knn) || !strings.Contains(w, "optimizer") || len(ids) != 3 {
		t.Errorf("a search with LIMIT 5 on 3 rows: %v, warnings %q", ids, w)
	}
	n++
	if f := fallback(); f != n {
		t.Errorf("cloudsql_vector_knn_fallback after the fallbacks = %d, want %d", f, n)
	}
}
