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

// TestCloudSQLMySQLVectorCounters2463 (#2463): Cloud SQL for MySQL's
// vector search counters, as docs.cloud.google.com/sql/docs/mysql/
// search-filter-vector-embeddings, create-manage-vector-indexes and
// information-schema give them (read 2026-12-03). Through the official Go
// connector, on a MySQL 8.0 instance the official sqladmin client creates
// with cloudsql_vector on and cloudsql_vector_max_mem_size 2147483648: an
// approx_distance search with a LIMIT on the indexed table counts in the
// index's QUERIES; searches with no LIMIT, a LIMIT above 10000, another
// distance measure, two approx_distance calls, or no index, each count
// in the status variable that SHOW global status LIKE
// '%cloudsql_vector_knn_fallback%' shows; innodb_vector_indexes_memory
// shows the flag as TOTAL_MEMORY and the loaded index. Each fallback's
// warning, with its reason, reaches the client (#2469), and MUTATIONS
// counts inserts, updates and deletes the index sees (#2470).
// covers: sql.instances.insert, sql.instances.get, sql.instances.delete
func TestCloudSQLMySQLVectorCounters2463(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" || os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql,cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	name := "myveccnt-" + fmt.Sprint(time.Now().UnixNano()%1e6)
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
	db, err := sql.Open(drv, fmt.Sprintf("root:Root-pass1@%s(%s)/", drv, in.ConnectionName))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	for _, q := range []string{"CREATE DATABASE vec", "USE vec",
		"CREATE TABLE books (id INT PRIMARY KEY, embedding VECTOR(3) USING VARBINARY)",
		"CREATE TABLE plain (id INT PRIMARY KEY, embedding VECTOR(3) USING VARBINARY)",
		"INSERT INTO plain VALUES (1, string_to_vector('[1,2,3]'))"} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	var parts []string
	for i := 1; i <= 1000; i++ {
		parts = append(parts, fmt.Sprintf("(%d, string_to_vector('[%d,%d,%d]'))", i, i%7, i%11, i%13))
	}
	if _, err := db.ExecContext(ctx, "INSERT INTO books VALUES "+strings.Join(parts, ",")); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "CREATE VECTOR INDEX books_idx ON books(embedding) USING SCANN DISTANCE_MEASURE = L2_SQUARED NUM_LEAVES = 10"); err != nil {
		t.Fatal(err)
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
	counters := func() (queries, mutations int64) {
		t.Helper()
		if err := db.QueryRowContext(ctx, "SELECT QUERIES, MUTATIONS FROM information_schema.innodb_vector_indexes WHERE INDEX_NAME = 'books_idx'").Scan(&queries, &mutations); err != nil {
			t.Fatalf("innodb_vector_indexes: %v", err)
		}
		return queries, mutations
	}
	// search runs q, reads every row, and returns the statement's warnings.
	search := func(q string) string {
		t.Helper()
		rs, err := db.QueryContext(ctx, q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		n := 0
		for rs.Next() {
			n++
		}
		if err := rs.Close(); err != nil || n == 0 {
			t.Fatalf("%s: %d rows, %v", q, n, err)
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
		return strings.Join(out, "\n")
	}

	f0 := fallback()
	if q, _ := counters(); q != 0 {
		t.Errorf("QUERIES of a new index = %d", q)
	}
	ann := "SELECT id, approx_distance(embedding, string_to_vector('[3,5,7]'), 'distance_measure=l2_squared') AS d FROM books ORDER BY d LIMIT 5"
	for i := 0; i < 2; i++ {
		if w := search(ann); w != "" {
			t.Errorf("an ANN search's warnings = %q", w)
		}
	}
	if q, _ := counters(); q != 2 {
		t.Errorf("QUERIES after two ANN searches = %d, want 2", q)
	}
	if f := fallback(); f != f0 {
		t.Errorf("cloudsql_vector_knn_fallback after ANN searches = %d, want %d", f, f0)
	}
	for i, c := range []struct{ q, why string }{
		{"SELECT id, approx_distance(embedding, string_to_vector('[3,5,7]'), 'distance_measure=l2_squared') AS d FROM books ORDER BY d", "no LIMIT"},
		{"SELECT id, approx_distance(embedding, string_to_vector('[3,5,7]'), 'distance_measure=l2_squared') AS d FROM books ORDER BY d LIMIT 10001", "greater than 10000"},
		{"SELECT id, approx_distance(embedding, string_to_vector('[3,5,7]'), 'distance_measure=cosine') AS d FROM books ORDER BY d LIMIT 5", "different distance measure"},
		{"SELECT id, approx_distance(embedding, string_to_vector('[3,5,7]'), 'distance_measure=l2_squared') AS d, approx_distance(embedding, string_to_vector('[1,1,1]'), 'distance_measure=l2_squared') AS e FROM books ORDER BY d LIMIT 5", "more than one approx_distance"},
		{"SELECT id, approx_distance(embedding, string_to_vector('[3,5,7]'), 'distance_measure=l2_squared') AS d FROM plain ORDER BY d LIMIT 5", "no vector index"},
	} {
		// #2469: the fallback pushes its warning, with the reason, to
		// the client (code and wording CloudBurrow's: Google documents
		// none).
		w := search(c.q)
		if want := "Warning 1105: Exact (KNN) search was performed instead of an ANN search: "; !strings.HasPrefix(w, want) || !strings.Contains(w, c.why) || strings.Count(w, "\n") != 0 {
			t.Errorf("warnings after %q = %q, want one %q with the reason", c.why, w, want)
		}
		if f := fallback(); f != f0+int64(i)+1 {
			t.Errorf("cloudsql_vector_knn_fallback after %q = %d, want %d", c.why, f, f0+int64(i)+1)
		}
	}
	if q, _ := counters(); q != 2 {
		t.Errorf("QUERIES after the KNN searches = %d, want 2", q)
	}

	// #2470: MUTATIONS counts, per row, each change the index sees: rows
	// inserted, updated or deleted with an embedding, not those without.
	if _, m := counters(); m != 0 {
		t.Errorf("MUTATIONS before any DML = %d", m)
	}
	for _, c := range []struct {
		q    string
		want int64
	}{
		{"INSERT INTO books VALUES (1001, string_to_vector('[1,1,1]')), (1002, NULL), (1003, string_to_vector('[2,2,2]'))", 2},
		{"UPDATE books SET embedding = string_to_vector('[9,9,9]') WHERE id = 1001", 3},
		{"UPDATE books SET id = 1004 WHERE id = 1002", 3},
		{"UPDATE books SET embedding = embedding WHERE id = 1003", 3},
		{"DELETE FROM books WHERE id IN (1001, 1003, 1004)", 5},
		{"REPLACE INTO books VALUES (1005, string_to_vector('[3,3,3]'))", 6},
	} {
		if _, err := db.ExecContext(ctx, c.q); err != nil {
			t.Fatalf("%s: %v", c.q, err)
		}
		if _, m := counters(); m != c.want {
			t.Errorf("MUTATIONS after %q = %d, want %d", c.q, m, c.want)
		}
	}
	if _, err := db.ExecContext(ctx, "DELETE FROM books WHERE id = 1005"); err != nil {
		t.Fatal(err)
	}

	// innodb_vector_indexes_memory.
	var state string
	var total, index, training, loaded int64
	if err := db.QueryRowContext(ctx, "SELECT STATE, TOTAL_MEMORY, INDEX_MEMORY, TRAINING_MEMORY, LOADED_INDEX FROM information_schema.innodb_vector_indexes_memory").
		Scan(&state, &total, &index, &training, &loaded); err != nil {
		t.Fatal(err)
	}
	if total != 2147483648 || index != 10*3*4*2 || training != 0 || loaded != 1 || state == "" {
		t.Errorf("innodb_vector_indexes_memory = %s %d %d %d %d", state, total, index, training, loaded)
	}
}
