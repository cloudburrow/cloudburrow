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

// TestCloudSQLMySQLVectorIndexDDL2464 (#2464): while a table has a vector
// index, the DDL Cloud SQL refuses ("Alter table operations that require
// the copy algorithm" or "the table to be rebuilt", "Drop or change the
// primary key", "Move the table to a general tablespace", "add a
// constraint to the primary key") is refused and leaves the table as it
// was, while instant and in-place changes run; after DROP INDEX the same
// statements run. The iterative-filtering session variables take SET
// SESSION, their documented bounds, and the instance flag as the global
// value.
// covers: sql.instances.insert, sql.instances.get, sql.instances.delete
func TestCloudSQLMySQLVectorIndexDDL2464(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvCloudSQL) == "" || os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql,cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	name := "myvecddl-" + fmt.Sprint(time.Now().UnixNano()%1e6)
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "MYSQL_8_0",
		Region: "us-central1", RootPassword: "Root-pass1", Settings: &sqladmin.Settings{Tier: "db-custom-2-7680",
			DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql_vector", Value: "on"},
				{Name: "cloudsql_vector_iterative_filtering_max_neighbors", Value: "700"}}}}).Do()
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
	exec("CREATE TABLE books (id INT PRIMARY KEY, title VARCHAR(60), n INT, embedding VECTOR(3) USING VARBINARY)")
	var books []string
	for i := 1; i <= 1000; i++ {
		books = append(books, fmt.Sprintf("(%d, 'book %d', %d, string_to_vector('[%d,%d,%d]'))", i, i, i%10, 1+i%7, 1+i%11, 1+i%13))
	}
	exec("INSERT INTO books VALUES " + strings.Join(books, ","))
	exec("CREATE TABLE other (id INT PRIMARY KEY, n INT)")
	exec("CREATE VECTOR INDEX books_idx ON books(embedding) USING SCANN DISTANCE_MEASURE = L2_SQUARED")
	exec("CREATE TABLESPACE ts2464 ADD DATAFILE 'ts2464.ibd' ENGINE=InnoDB")

	tableID := func() int64 {
		t.Helper()
		var id int64
		if err := db.QueryRowContext(ctx, "SELECT TABLE_ID FROM information_schema.INNODB_TABLES WHERE NAME = 'dbname/books'").Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	create := func() string {
		t.Helper()
		var n, c string
		if err := db.QueryRowContext(ctx, "SHOW CREATE TABLE books").Scan(&n, &c); err != nil {
			t.Fatal(err)
		}
		return c
	}
	const refusedPrefix = "Error 1846 (0A000): "
	refused := []struct{ q, why string }{
		{"ALTER TABLE books MODIFY n BIGINT", "copy algorithm or a table rebuild"},
		{"ALTER TABLE books FORCE", "copy algorithm or a table rebuild"},
		{"ALTER TABLE books ENGINE=InnoDB", "copy algorithm or a table rebuild"},
		{"ALTER TABLE books ADD COLUMN c INT, ALGORITHM=COPY", "copy algorithm or a table rebuild"},
		{"ALTER TABLE books ROW_FORMAT=COMPACT", "copy algorithm or a table rebuild"},
		// mysqld adds a CHECK constraint with the copy algorithm.
		{"ALTER TABLE books ADD CONSTRAINT books_n_small CHECK (n < 100)", "copy algorithm or a table rebuild"},
		{"ALTER TABLE dbname.books CONVERT TO CHARACTER SET latin1", "copy algorithm or a table rebuild"},
		{"ALTER TABLE books DROP PRIMARY KEY", "primary key"},
		{"ALTER TABLE books DROP PRIMARY KEY, ADD PRIMARY KEY (id, n)", "primary key"},
		{"ALTER TABLE books RENAME COLUMN id TO book_id", "primary key"},
		{"DROP INDEX `PRIMARY` ON books", "primary key"},
		{"ALTER TABLE books TABLESPACE ts2464", "general tablespace"},
		{"ALTER TABLE books ADD CONSTRAINT books_id_positive CHECK (id > 0)", "constraint to the primary key"},
		{"ALTER TABLE books ADD CONSTRAINT books_other FOREIGN KEY (id) REFERENCES other (id)", "constraint to the primary key"},
	}
	id0, c0 := tableID(), create()
	for _, c := range refused {
		_, err := db.ExecContext(ctx, c.q)
		if err == nil || !strings.HasPrefix(err.Error(), refusedPrefix) || !strings.Contains(err.Error(), c.why) {
			t.Errorf("%s: %v, want error 1846 naming %q", c.q, err, c.why)
		}
	}
	if id, c := tableID(), create(); id != id0 || c != c0 {
		t.Errorf("after the refused DDL, books is TABLE_ID %d\n%s\nwant %d\n%s", id, c, id0, c0)
	}
	// Instant and in-place changes that keep the table run.
	for _, q := range []string{
		"ALTER TABLE books ADD COLUMN extra INT",
		"ALTER TABLE books RENAME COLUMN extra TO extra2",
		"ALTER TABLE books ALTER COLUMN extra2 SET DEFAULT 7",
		"ALTER TABLE books DROP COLUMN extra2",
		"CREATE INDEX books_n ON books(n)",
		"ALTER TABLE books RENAME INDEX books_n TO books_n2",
		"DROP INDEX books_n2 ON books",
		"ALTER TABLE other FORCE",
	} {
		exec(q)
	}
	if id := tableID(); id != id0 {
		t.Errorf("an instant or in-place change rebuilt books: TABLE_ID %d, want %d", id, id0)
	}
	var tables int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_NAME LIKE 'cloudsql\\_vector\\_ddl%'").Scan(&tables); err != nil || tables != 0 {
		t.Errorf("leftover copies of books: %d (%v)", tables, err)
	}
	var idxs int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.innodb_vector_indexes WHERE INDEX_NAME = 'books_idx'").Scan(&idxs); err != nil || idxs != 1 {
		t.Fatalf("books_idx after the DDL: %d (%v)", idxs, err)
	}
	// Without the index, the same DDL runs.
	exec("DROP INDEX books_idx ON books")
	exec("ALTER TABLE books MODIFY n BIGINT")
	exec("ALTER TABLE books FORCE")
	exec("ALTER TABLE books ADD CONSTRAINT books_id_positive CHECK (id > 0)")
	exec("ALTER TABLE books DROP PRIMARY KEY, ADD PRIMARY KEY (id, n)")
	exec("ALTER TABLE books TABLESPACE ts2464")
	exec("ALTER TABLE books TABLESPACE innodb_file_per_table")
	exec("DROP TABLESPACE ts2464")

	// Iterative filtering's session variables
	// (search-filter-vector-embeddings): off by default; the instance's
	// flag (700) is the global maximum, which a session takes.
	sysvar := func(q string) string {
		t.Helper()
		var v string
		if err := db.QueryRowContext(ctx, q).Scan(&v); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return v
	}
	if v := sysvar("SELECT @@SESSION.cloudsql_vector_iterative_filtering"); v != "0" {
		t.Errorf("cloudsql_vector_iterative_filtering = %s, want 0 (off)", v)
	}
	if v := sysvar("SELECT @@GLOBAL.cloudsql_vector_iterative_filtering_max_neighbors"); v != "700" {
		t.Errorf("global cloudsql_vector_iterative_filtering_max_neighbors = %s, want the flag's 700", v)
	}
	exec("SET SESSION cloudsql_vector_iterative_filtering=on")
	exec("SET cloudsql_vector_iterative_filtering_max_neighbors=600")
	if v := sysvar("SELECT @@SESSION.cloudsql_vector_iterative_filtering"); v != "1" {
		t.Errorf("after SET SESSION ... =on: %s, want 1", v)
	}
	if v := sysvar("SELECT @@SESSION.cloudsql_vector_iterative_filtering_max_neighbors"); v != "600" {
		t.Errorf("after SET ... =600: %s, want 600", v)
	}
	for _, q := range []string{"SET cloudsql_vector_iterative_filtering_max_neighbors=1001", "SET cloudsql_vector_iterative_filtering_max_neighbors=9"} {
		exec(q)
	}
	if v := sysvar("SELECT @@SESSION.cloudsql_vector_iterative_filtering_max_neighbors"); v != "10" {
		t.Errorf("after SET ... =9: %s, want 10 (MySQL truncates to the minimum)", v)
	}
	if _, err := db.ExecContext(ctx, "SET cloudsql_vector_iterative_filtering=maybe"); err == nil || !strings.Contains(err.Error(), "1231") {
		t.Errorf("SET cloudsql_vector_iterative_filtering=maybe: %v, want error 1231", err)
	}
}
