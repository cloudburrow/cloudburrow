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

// TestCloudSQLMySQLVectorDataChangesAndTriggers2474 (#2474, #2475): Cloud
// SQL for MySQL's vector search in data changes, and the MUTATIONS
// triggers following the indexes, through the official Go connector on a
// MySQL 8.0 instance the official sqladmin client creates with
// cloudsql_vector on. docs.cloud.google.com/sql/docs/mysql/
// search-filter-vector-embeddings (read 2026-12-03): every KNN fallback
// "push[es] a warning to the client indicating that exact search was
// performed and the reason why", so an INSERT ... SELECT, an UPDATE and a
// CREATE TABLE ... AS SELECT that fall back succeed under a strict
// sql_mode with that warning, as a query does (#2474). The MUTATIONS
// triggers (#2470) come back when the server restarts, for an index that
// lacks them, and go with the index (#2475).
// covers: sql.instances.insert, sql.instances.get, sql.instances.restart, sql.instances.delete
func TestCloudSQLMySQLVectorDataChangesAndTriggers2474(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" || os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql,cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	name := "myvecdml-" + fmt.Sprint(time.Now().UnixNano()%1e6)
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "MYSQL_8_0",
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
	exec := func(q string) int64 {
		t.Helper()
		r, err := db.ExecContext(ctx, q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		n, _ := r.RowsAffected()
		return n
	}
	warnings := func() string {
		t.Helper()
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
		return strings.Join(out, "\n")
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
	triggers := func() []string {
		t.Helper()
		rs, err := db.QueryContext(ctx, "SELECT TRIGGER_NAME, ACTION_STATEMENT FROM information_schema.TRIGGERS WHERE EVENT_OBJECT_SCHEMA = 'vec' AND EVENT_OBJECT_TABLE = 'books'")
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		var out []string
		for rs.Next() {
			var n, body string
			if err := rs.Scan(&n, &body); err != nil {
				t.Fatal(err)
			}
			out = append(out, n+" "+body)
		}
		sort.Strings(out)
		return out
	}
	mutations := func() int64 {
		t.Helper()
		var m int64
		if err := db.QueryRowContext(ctx, "SELECT MUTATIONS FROM information_schema.innodb_vector_indexes WHERE INDEX_NAME = 'books_idx'").Scan(&m); err != nil {
			t.Fatalf("innodb_vector_indexes: %v", err)
		}
		return m
	}

	if _, err := db.ExecContext(ctx, "CREATE DATABASE vec"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db = open("vec")
	exec("CREATE TABLE books (id INT PRIMARY KEY, embedding VECTOR(3) USING VARBINARY)")
	exec("CREATE TABLE plain (id INT PRIMARY KEY, embedding VECTOR(3) USING VARBINARY)")
	exec("INSERT INTO plain VALUES (1, string_to_vector('[1,2,3]')), (2, string_to_vector('[2,3,4]'))")
	var parts []string
	for i := 1; i <= 1000; i++ {
		parts = append(parts, fmt.Sprintf("(%d, string_to_vector('[%d,%d,%d]'))", i, i%7, i%11, i%13))
	}
	exec("INSERT INTO books VALUES " + strings.Join(parts, ","))
	exec("CREATE VECTOR INDEX books_idx ON books(embedding) USING SCANN DISTANCE_MEASURE = L2_SQUARED NUM_LEAVES = 10")

	// #2474: data changes that fall back to KNN, under a strict sql_mode,
	// succeed with the fallback's warning.
	exec("SET SESSION sql_mode = 'STRICT_ALL_TABLES,STRICT_TRANS_TABLES,NO_ZERO_IN_DATE,NO_ZERO_DATE,ERROR_FOR_DIVISION_BY_ZERO,NO_ENGINE_SUBSTITUTION'")
	exec("CREATE TABLE res (id INT PRIMARY KEY, d DOUBLE)")
	f0 := fallback()
	for i, c := range []struct {
		q, why string
		rows   int64
	}{
		{"INSERT INTO res SELECT id, approx_distance(embedding, string_to_vector('[3,5,7]'), 'distance_measure=l2_squared') AS d FROM books ORDER BY d", "no LIMIT", 1000},
		{"UPDATE plain SET id = id + 10 ORDER BY approx_distance(embedding, string_to_vector('[3,5,7]'), 'distance_measure=l2_squared') DESC LIMIT 1", "no vector index", 1},
		{"CREATE TABLE res2 AS SELECT id, approx_distance(embedding, string_to_vector('[3,5,7]'), 'distance_measure=cosine') AS d FROM books ORDER BY d LIMIT 5", "different distance measure", 5},
	} {
		if n := exec(c.q); n != c.rows {
			t.Errorf("%q: %d rows affected, want %d", c.why, n, c.rows)
		}
		w := warnings()
		if want := "Warning 1105: Exact (KNN) search was performed instead of an ANN search: "; !strings.HasPrefix(w, want) || !strings.Contains(w, c.why) || strings.Count(w, "\n") != 0 {
			t.Errorf("warnings after the data change with %q = %q, want one %q with the reason", c.why, w, want)
		}
		if f := fallback(); f != f0+int64(i)+1 {
			t.Errorf("cloudsql_vector_knn_fallback after %q = %d, want %d", c.why, f, f0+int64(i)+1)
		}
	}
	// The strict sql_mode still refuses what it refuses.
	if _, err := db.ExecContext(ctx, "INSERT INTO res VALUES (5000, 'x')"); err == nil {
		t.Error("a strict sql_mode took a string for a DOUBLE")
	}

	// #2475: an index whose triggers are gone (one made before the
	// triggers existed, or by a session that bypassed the connector) has
	// them again once the server restarts.
	made := triggers()
	if len(made) != 3 {
		t.Fatalf("the index's triggers = %q", made)
	}
	for _, tr := range made {
		exec("DROP TRIGGER vec.`" + strings.Fields(tr)[0] + "`")
	}
	if got := triggers(); len(got) != 0 {
		t.Fatalf("triggers after DROP TRIGGER = %q", got)
	}
	rop, err := svc.Instances.Restart(project, name).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOp(t, svc, project, rop)
	db.Close()
	db = open("vec")
	if got := triggers(); strings.Join(got, "\n") != strings.Join(made, "\n") {
		t.Errorf("triggers after the restart = %q, want %q", got, made)
	}
	// #2463: a restart closes the index, so innodb_vector_indexes ("opened
	// in the memory after restart") lists it again only once a change
	// opens it, with MUTATIONS counted from the restart.
	var listed int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.innodb_vector_indexes WHERE INDEX_NAME = 'books_idx'").Scan(&listed); err != nil || listed != 0 {
		t.Errorf("innodb_vector_indexes after the restart: %d rows, %v; want none", listed, err)
	}
	exec("INSERT INTO books VALUES (2001, string_to_vector('[1,1,1]'))")
	if m := mutations(); m != 1 {
		t.Errorf("MUTATIONS after the restart and an insert = %d, want 1", m)
	}

	// ALTER TABLE ... DROP INDEX: the triggers go with the index, and the
	// table's changes count for none.
	exec("ALTER TABLE books DROP INDEX books_idx")
	if got := triggers(); len(got) != 0 {
		t.Errorf("triggers after DROP INDEX = %q", got)
	}
	exec("INSERT INTO books VALUES (2003, string_to_vector('[4,4,4]'))")
	var n int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.innodb_vector_indexes WHERE INDEX_NAME = 'books_idx'").Scan(&n); err != nil || n != 0 {
		t.Errorf("innodb_vector_indexes after DROP INDEX: %d rows, %v", n, err)
	}
}
