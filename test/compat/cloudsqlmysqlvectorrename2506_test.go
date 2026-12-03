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

// TestCloudSQLMySQLVectorRename2506 (#2506): a vector index follows its
// table's rename, through the official Go connector on a MySQL 8.0
// instance the official sqladmin client creates with cloudsql_vector on.
// docs.cloud.google.com/sql/docs/mysql/vector-search (read 2026-12-03)
// lists the DDL a table with a vector index refuses (ALTER TABLE needing
// the copy algorithm or a rebuild, a primary key's drop or change, a move
// to a general tablespace); a rename is none of these, so RENAME TABLE
// and ALTER TABLE ... RENAME succeed and the index stays with the table:
// innodb_vector_indexes and innodb_all_vector_indexes list it under the
// new name, approx_distance on the new name searches it, and its QUERIES
// and MUTATIONS go on from where they were (UNVERIFIED, re-read
// 2026-12-03: Google documents no counter across a rename). A rename into
// another schema, and a swap of two indexed tables, keep each index with
// its table; a rename mysqld refuses leaves the index's triggers as they
// were.
// covers: sql.instances.insert, sql.instances.get, sql.instances.delete
func TestCloudSQLMySQLVectorRename2506(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" || os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql,cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	name := "myvecren-" + fmt.Sprint(time.Now().UnixNano()%1e6)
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
	db, err := sql.Open(drv, fmt.Sprintf("root:Root-pass1@%s(%s)/", drv, in.ConnectionName))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	exec := func(q string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	type row struct {
		table, measure     string
		queries, mutations int64
	}
	indexes := func() []row {
		t.Helper()
		rs, err := db.QueryContext(ctx, "SELECT TABLE_NAME, DIST_MEASURE, QUERIES, MUTATIONS FROM information_schema.innodb_vector_indexes ORDER BY TABLE_NAME")
		if err != nil {
			t.Fatal(err)
		}
		defer rs.Close()
		var out []row
		for rs.Next() {
			var r row
			if err := rs.Scan(&r.table, &r.measure, &r.queries, &r.mutations); err != nil {
				t.Fatal(err)
			}
			out = append(out, r)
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
	triggers := func() []string {
		t.Helper()
		rs, err := db.QueryContext(ctx, "SELECT CONCAT(EVENT_OBJECT_SCHEMA, '.', EVENT_OBJECT_TABLE, ' ', ACTION_STATEMENT) FROM information_schema.TRIGGERS WHERE TRIGGER_NAME LIKE 'cloudsql%'")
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
		sort.Strings(out)
		return out
	}
	// ann runs an ANN search on table with measure, and fails on a
	// fallback's warning.
	ann := func(table, measure string) {
		t.Helper()
		rs, err := db.QueryContext(ctx, "SELECT id, approx_distance(embedding, string_to_vector('[3,5,7]'), 'distance_measure="+measure+"') AS d FROM "+table+" ORDER BY d LIMIT 3")
		if err != nil {
			t.Fatalf("approx_distance on %s: %v", table, err)
		}
		n := 0
		for rs.Next() {
			n++
		}
		rs.Close()
		if n != 3 {
			t.Errorf("approx_distance on %s: %d rows", table, n)
		}
		var w int
		if err := db.QueryRowContext(ctx, "SELECT @@warning_count").Scan(&w); err != nil || w != 0 {
			t.Errorf("approx_distance on %s fell back: %d warnings, %v", table, w, err)
		}
	}
	// wantTriggers checks that the MUTATIONS triggers are on tables (each
	// with three, counting under its own name).
	wantTriggers := func(when string, tables ...string) {
		t.Helper()
		got := triggers()
		ok := len(got) == 3*len(tables)
		for _, tb := range tables {
			n := 0
			for _, g := range got {
				if strings.HasPrefix(g, tb+" ") && strings.Contains(g, "cloudsql_vector_counter('m', '"+tb+"', 1)") {
					n++
				}
			}
			ok = ok && n == 3
		}
		if !ok {
			t.Errorf("MUTATIONS triggers %s = %q, want three on each of %q", when, got, tables)
		}
	}

	exec("CREATE DATABASE vec")
	exec("CREATE DATABASE other")
	exec("CREATE TABLE vec.books (id INT PRIMARY KEY, embedding VECTOR(3) USING VARBINARY)")
	var parts []string
	for i := 1; i <= 1000; i++ {
		parts = append(parts, fmt.Sprintf("(%d, string_to_vector('[%d,%d,%d]'))", i, i%7, i%11, i%13))
	}
	exec("INSERT INTO vec.books VALUES " + strings.Join(parts, ","))
	exec("CREATE VECTOR INDEX books_idx ON vec.books(embedding) USING SCANN DISTANCE_MEASURE = L2_SQUARED NUM_LEAVES = 10")
	ann("vec.books", "l2_squared")
	exec("INSERT INTO vec.books VALUES (2001, string_to_vector('[1,1,1]'))")
	if got := indexes(); fmt.Sprint(got) != fmt.Sprint([]row{{"vec.books", "L2_SQUARED", 1, 1}}) {
		t.Fatalf("innodb_vector_indexes before the rename = %+v", got)
	}

	// RENAME TABLE: the index, its counters and its triggers follow.
	exec("RENAME TABLE vec.books TO vec.b2")
	if got := indexes(); fmt.Sprint(got) != fmt.Sprint([]row{{"vec.b2", "L2_SQUARED", 1, 1}}) {
		t.Errorf("innodb_vector_indexes after RENAME TABLE = %+v", got)
	}
	if n := all(); n != 1 {
		t.Errorf("innodb_all_vector_indexes after RENAME TABLE: %d rows", n)
	}
	wantTriggers("after RENAME TABLE", "vec.b2")
	ann("vec.b2", "l2_squared")
	exec("INSERT INTO vec.b2 VALUES (2002, string_to_vector('[2,2,2]'))")
	if got := indexes(); fmt.Sprint(got) != fmt.Sprint([]row{{"vec.b2", "L2_SQUARED", 2, 2}}) {
		t.Errorf("innodb_vector_indexes after a search and an insert on the new name = %+v", got)
	}

	// ALTER TABLE ... RENAME, into another schema: mysqld moves a table
	// with triggers into another schema only without them (MySQL 1435),
	// which the connector sees to.
	exec("ALTER TABLE vec.b2 RENAME TO other.b3")
	if got := indexes(); fmt.Sprint(got) != fmt.Sprint([]row{{"other.b3", "L2_SQUARED", 2, 2}}) {
		t.Errorf("innodb_vector_indexes after ALTER TABLE ... RENAME into another schema = %+v", got)
	}
	wantTriggers("after ALTER TABLE ... RENAME", "other.b3")
	exec("DELETE FROM other.b3 WHERE id = 2002")
	ann("other.b3", "l2_squared")
	if got := indexes(); fmt.Sprint(got) != fmt.Sprint([]row{{"other.b3", "L2_SQUARED", 3, 3}}) {
		t.Errorf("innodb_vector_indexes after a delete and a search = %+v", got)
	}

	// A swap of two indexed tables: each index stays with its table.
	exec("CREATE TABLE other.films (id INT PRIMARY KEY, embedding VECTOR(3) USING VARBINARY)")
	exec("INSERT INTO other.films SELECT id, embedding FROM other.b3")
	exec("CREATE VECTOR INDEX films_idx ON other.films(embedding) USING SCANN DISTANCE_MEASURE = COSINE NUM_LEAVES = 10")
	ann("other.films", "cosine")
	exec("RENAME TABLE other.b3 TO other.t, other.films TO other.b3, other.t TO other.films")
	if got := indexes(); fmt.Sprint(got) != fmt.Sprint([]row{{"other.b3", "COSINE", 1, 0}, {"other.films", "L2_SQUARED", 3, 3}}) {
		t.Errorf("innodb_vector_indexes after the swap = %+v", got)
	}
	if n := all(); n != 2 {
		t.Errorf("innodb_all_vector_indexes after the swap: %d rows", n)
	}
	wantTriggers("after the swap", "other.b3", "other.films")
	ann("other.b3", "cosine")
	ann("other.films", "l2_squared")

	// A rename mysqld refuses (the new name is taken) changes nothing.
	if _, err := db.ExecContext(ctx, "RENAME TABLE other.films TO other.b3"); err == nil || !strings.Contains(err.Error(), "1050") {
		t.Errorf("RENAME TABLE onto an existing table: %v, want error 1050", err)
	}
	wantTriggers("after a refused rename", "other.b3", "other.films")
	exec("INSERT INTO other.films VALUES (3001, string_to_vector('[3,3,3]'))")
	if got := indexes(); fmt.Sprint(got) != fmt.Sprint([]row{{"other.b3", "COSINE", 2, 0}, {"other.films", "L2_SQUARED", 4, 4}}) {
		t.Errorf("innodb_vector_indexes after a refused rename and an insert = %+v", got)
	}
}
