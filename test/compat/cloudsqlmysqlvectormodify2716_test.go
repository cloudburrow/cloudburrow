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

// TestCloudSQLMySQLVectorModifyAndSnapshot2716 (#2716): Cloud SQL for
// MySQL's vector search, as docs.cloud.google.com/sql/docs/mysql/
// vector-search and search-filter-vector-embeddings give it (read
// 2026-12-12), through the official sqladmin client and the official Go
// connector, on MYSQL_8_4:
//   - "You can't modify or delete the comment or constraint" of a vector
//     embedding column: an ALTER TABLE ... MODIFY or CHANGE of the column
//     that drops its COMMENT or changes its type is refused, with or
//     without a vector index on the table, and leaves the table as it was;
//     one that restates the column as it is runs, as does a MODIFY of
//     another column and a MODIFY of a same-named table in another schema
//     that has no vector column;
//   - "The vector index is ... invisible to the current transaction": a
//     transaction whose snapshot was taken before the index was built
//     falls back to KNN, with a warning and a count in
//     cloudsql_vector_knn_fallback, and returns the exact rows; once it
//     ends, the next search uses the index.
//
// covers: sql.instances.insert, sql.instances.get, sql.instances.delete
func TestCloudSQLMySQLVectorModifyAndSnapshot2716(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" || os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql,cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	name := "myvecmod-" + fmt.Sprint(time.Now().UnixNano()%1e6)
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
		db.SetMaxOpenConns(3)
		return db
	}
	root := open("")
	for _, q := range []string{"CREATE DATABASE vec", "CREATE DATABASE other",
		"CREATE TABLE other.books (id INT PRIMARY KEY, embedding VARBINARY(12))"} {
		if _, err := root.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	root.Close()
	db := open("vec")
	defer db.Close()
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	showCreate := func(tbl string) string {
		t.Helper()
		var n, ddl string
		if err := db.QueryRowContext(ctx, "SHOW CREATE TABLE "+tbl).Scan(&n, &ddl); err != nil {
			t.Fatal(err)
		}
		return ddl
	}
	exec("CREATE TABLE books (id INT PRIMARY KEY, title VARCHAR(20), embedding VECTOR(3) USING VARBINARY)")
	comment := "`embedding` varbinary(12) DEFAULT NULL COMMENT 'cloudsql_vector VECTOR(3) USING VARBINARY'"
	if ddl := showCreate("books"); !strings.Contains(ddl, comment) {
		t.Fatalf("SHOW CREATE TABLE = %s, want it to contain %s", ddl, comment)
	}

	// refused checks that each statement is refused with 1235 and leaves
	// the table as it was.
	refused := func(when string, qs ...string) {
		t.Helper()
		before := showCreate("books")
		for _, q := range qs {
			if _, err := db.ExecContext(ctx, q); err == nil || !strings.Contains(err.Error(), "1235") || !strings.Contains(err.Error(), "comment or constraint") {
				t.Errorf("%s: %s: %v, want error 1235 for the comment or constraint", when, q, err)
			}
		}
		if after := showCreate("books"); after != before {
			t.Errorf("%s: the refused statements changed the table:\n%s\nwas\n%s", when, after, before)
		}
	}
	modifies := []string{
		"ALTER TABLE books MODIFY embedding VARBINARY(12)",
		"ALTER TABLE books MODIFY COLUMN embedding VARBINARY(12) COMMENT 'mine'",
		"ALTER TABLE vec.books MODIFY embedding VARBINARY(16) COMMENT 'cloudsql_vector VECTOR(3) USING VARBINARY'",
		"ALTER TABLE `books` CHANGE embedding embedding BLOB",
		"alter table books add column n int, change column embedding embedding varbinary(12) not null",
	}
	refused("without a vector index", modifies...)

	// What does not touch the column's COMMENT or type runs.
	exec("ALTER TABLE books MODIFY title VARCHAR(40)")
	exec("ALTER TABLE books MODIFY embedding VARBINARY(12) COMMENT 'cloudsql_vector VECTOR(3) USING VARBINARY'")
	ddl := showCreate("books")
	if !strings.Contains(ddl, "`title` varchar(40)") || !strings.Contains(ddl, comment) || !strings.Contains(ddl, "CONSTRAINT `books_cloudsql_vector` CHECK") {
		t.Errorf("SHOW CREATE TABLE after the allowed MODIFYs = %s", ddl)
	}
	// A same-named table in another schema, with no vector column.
	other := open("other")
	if _, err := other.ExecContext(ctx, "ALTER TABLE books MODIFY embedding VARBINARY(16)"); err != nil {
		t.Errorf("MODIFY of other.books, which has no vector column: %v", err)
	}
	var otherType string
	if err := other.QueryRowContext(ctx, "SELECT COLUMN_TYPE FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = 'other' AND TABLE_NAME = 'books' AND COLUMN_NAME = 'embedding'").Scan(&otherType); err != nil || otherType != "varbinary(16)" {
		t.Errorf("other.books.embedding = %q, %v; want varbinary(16)", otherType, err)
	}
	other.Close()

	type row struct {
		id int
		d  float64
	}
	var want []row
	var parts []string
	for i := 1; i <= 1000; i++ {
		a, b, c := i%7, i%11, i%13
		parts = append(parts, fmt.Sprintf("(%d, 't', string_to_vector('[%d,%d,%d]'))", i, a, b, c))
		want = append(want, row{i, float64((a-3)*(a-3) + (b-5)*(b-5) + (c-7)*(c-7))})
	}
	exec("INSERT INTO books VALUES " + strings.Join(parts, ","))
	sort.SliceStable(want, func(i, j int) bool { return want[i].d < want[j].d })

	fallback := func() int64 {
		t.Helper()
		var n string
		var v int64
		if err := db.QueryRowContext(ctx, "SHOW global status LIKE '%cloudsql_vector_knn_fallback%'").Scan(&n, &v); err != nil {
			t.Fatalf("SHOW global status: %v", err)
		}
		return v
	}
	ann := "SELECT id, approx_distance(embedding, string_to_vector('[3,5,7]'), 'distance_measure=l2_squared') AS d FROM books ORDER BY d, id LIMIT 5"
	// search runs the ANN query on c and returns its ids and warnings.
	search := func(c *sql.Conn) ([]int, string) {
		t.Helper()
		rs, err := c.QueryContext(ctx, ann)
		if err != nil {
			t.Fatalf("%s: %v", ann, err)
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
		ws, err := c.QueryContext(ctx, "SHOW WARNINGS")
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
	exact := func(what string, ids []int) {
		t.Helper()
		if len(ids) != 5 {
			t.Errorf("%s: %d rows, want 5", what, len(ids))
			return
		}
		for i := range ids {
			if ids[i] != want[i].id {
				t.Errorf("%s: ids %v, want the first five of %v", what, ids, want[:5])
				return
			}
		}
	}

	// Transactions whose snapshots predate the index: a read-write one
	// and a read-only one.
	tx, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Close()
	ro, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if _, err := tx.ExecContext(ctx, "START TRANSACTION WITH CONSISTENT SNAPSHOT"); err != nil {
		t.Fatal(err)
	}
	if _, err := ro.ExecContext(ctx, "START TRANSACTION WITH CONSISTENT SNAPSHOT, READ ONLY"); err != nil {
		t.Fatal(err)
	}
	exec("CREATE VECTOR INDEX books_idx ON books(embedding) USING SCANN DISTANCE_MEASURE = L2_SQUARED NUM_LEAVES = 10")
	f0 := fallback()
	for _, c := range []struct {
		what string
		conn *sql.Conn
	}{{"a transaction older than the index", tx}, {"a read-only transaction older than the index", ro}} {
		ids, w := search(c.conn)
		exact("a search in "+c.what, ids)
		if !strings.HasPrefix(w, "Warning 1105: Exact (KNN) search was performed instead of an ANN search: ") || !strings.Contains(w, "invisible to the current transaction") {
			t.Errorf("warnings of a search in %s = %q", c.what, w)
		}
		if _, err := c.conn.ExecContext(ctx, "COMMIT"); err != nil {
			t.Fatal(err)
		}
	}
	ro.Close()
	f0 += 2
	if f := fallback(); f != f0 {
		t.Errorf("cloudsql_vector_knn_fallback after them = %d, want %d", f, f0)
	}
	// Once that transaction ends, the index is visible: an ANN search.
	ids, w := search(tx)
	exact("a search after the transaction", ids)
	if w != "" {
		t.Errorf("warnings of a search after the transaction = %q", w)
	}
	// A transaction that starts after the index sees it.
	if _, err := tx.ExecContext(ctx, "START TRANSACTION WITH CONSISTENT SNAPSHOT"); err != nil {
		t.Fatal(err)
	}
	if _, w := search(tx); w != "" {
		t.Errorf("warnings of a search in a transaction newer than the index = %q", w)
	}
	if _, err := tx.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	if f := fallback(); f != f0 {
		t.Errorf("cloudsql_vector_knn_fallback after the ANN searches = %d, want %d", f, f0)
	}

	// With the index, the column is still refused its changes, before the
	// index's own DDL rules.
	refused("with a vector index", modifies...)
	var queries int64
	if err := db.QueryRowContext(ctx, "SELECT QUERIES FROM information_schema.innodb_vector_indexes WHERE INDEX_NAME = 'books_idx'").Scan(&queries); err != nil || queries != 2 {
		t.Errorf("QUERIES after two ANN searches = %d, %v; want 2", queries, err)
	}
}
