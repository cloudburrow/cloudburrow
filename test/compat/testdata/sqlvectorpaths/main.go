// Command sqlvectorpaths runs inside a Compute Engine VM (#2545) and
// connects to a Cloud SQL for MySQL instance's private IP with the
// standard MySQL driver alone (github.com/go-sql-driver/mysql), no
// connector, as an application on the VPC network does. For each mode
// (plain, compress, tls, tls+compress: the driver's compress=true is the
// MySQL compressed protocol, zlib) it runs Cloud SQL's vector statements as
// text and as prepared statements (COM_STMT_PREPARE and COM_STMT_EXECUTE,
// interpolateParams off), and prints one line per step:
//
//	MODE/STEP=OK
//	MODE/STEP=ERR <MySQL error number>
//	MODE/STEP=ROW <the first column of each row, joined by ,>
//
// then DONE. The test on the host compares the lines with what Cloud SQL
// answers. The table books (id, embedding VECTOR(3)) with its vector
// index books_idx is the test's, made through the connector first.
//
// It talks only to the address it is given: never to Google.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/go-sql-driver/mysql"
)

func main() {
	addr := flag.String("addr", "", "the instance's private IP and port")
	user := flag.String("user", "", "the database user")
	password := flag.String("password", "", "the user's password")
	db := flag.String("db", "", "the database")
	flag.Parse()
	if *addr == "" {
		fmt.Println("FAIL no -addr")
		os.Exit(2)
	}
	for i, m := range []struct{ name, params string }{
		{"plain", ""}, {"compress", "compress=true"}, {"tls", "tls=skip-verify"}, {"tlscompress", "tls=skip-verify&compress=true"},
	} {
		if err := run(i, m.name, fmt.Sprintf("%s:%s@tcp(%s)/%s?interpolateParams=false&timeout=10s&%s", *user, *password, *addr, *db, m.params)); err != nil {
			fmt.Printf("FAIL %s: %v\n", m.name, err)
			os.Exit(1)
		}
	}
	fmt.Println("DONE")
}

func run(i int, mode, dsn string) error {
	d, err := sql.Open("mysql", dsn)
	if err != nil {
		return err
	}
	defer d.Close()
	// One session: a refusal must leave it usable.
	d.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	// The private IP answers once the instance's network is set up.
	for i := 0; ; i++ {
		if err = d.PingContext(ctx); err == nil {
			break
		}
		if i == 40 {
			return err
		}
		fmt.Println("RETRY", err)
		time.Sleep(3 * time.Second)
	}
	say := func(step, v string) { fmt.Printf("%s/%s=%s\n", mode, step, v) }
	result := func(step string, err error) {
		var me *mysql.MySQLError
		switch {
		case err == nil:
			say(step, "OK")
		case errors.As(err, &me):
			say(step, fmt.Sprintf("ERR %d", me.Number))
		default:
			say(step, "ERR "+err.Error())
		}
	}
	rows := func(step string, r *sql.Rows, err error) {
		if err != nil {
			result(step, err)
			return
		}
		defer r.Close()
		var vals []string
		for r.Next() {
			var v sql.NullString
			if err := r.Scan(&v); err != nil {
				result(step, err)
				return
			}
			vals = append(vals, v.String)
		}
		if err := r.Err(); err != nil {
			result(step, err)
			return
		}
		say(step, "ROW "+strings.Join(vals, ","))
	}
	exec := func(step, q string, args ...any) {
		_, err := d.ExecContext(ctx, q, args...)
		result(step, err)
	}
	query := func(step, q string, args ...any) {
		r, err := d.QueryContext(ctx, q, args...)
		rows(step, r, err)
	}
	// prepared prepares q (COM_STMT_PREPARE), then executes it
	// (COM_STMT_EXECUTE) with args.
	prepared := func(step, q string, args ...any) {
		st, err := d.PrepareContext(ctx, q)
		if err != nil {
			result(step, err)
			return
		}
		defer st.Close()
		_, err = st.ExecContext(ctx, args...)
		result(step, err)
	}
	preparedQuery := func(step, q string, args ...any) {
		st, err := d.PrepareContext(ctx, q)
		if err != nil {
			result(step, err)
			return
		}
		defer st.Close()
		r, err := st.QueryContext(ctx, args...)
		rows(step, r, err)
	}

	// The vector column, in a statement long enough to be compressed.
	exec("create", "CREATE TABLE v_"+mode+" (id INT PRIMARY KEY, e VECTOR(3) USING VARBINARY)")
	var values []string
	for i := 1; i <= 100; i++ {
		values = append(values, fmt.Sprintf("(%d, string_to_vector('[%d,%d,%d]'))", i, i, i+1, i+2))
	}
	exec("insert", "INSERT INTO v_"+mode+" VALUES "+strings.Join(values, ", "))
	query("read", "SELECT vector_to_string(e) FROM v_"+mode+" WHERE id = 1")
	query("count", "SELECT COUNT(*) FROM v_"+mode)
	query("check", "SELECT COUNT(*) FROM information_schema.CHECK_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = DATABASE() AND CONSTRAINT_NAME = 'v_"+mode+"_cloudsql_vector'")
	exec("too-many-dimensions", "CREATE TABLE big_"+mode+" (e VECTOR(16001) USING VARBINARY)")
	exec("wrong-length", "INSERT INTO v_"+mode+" VALUES (1000, string_to_vector('[1,2]'))")
	// The DDL a vector index refuses, and what it lets run.
	exec("rebuild", "ALTER TABLE books FORCE")
	exec("rebuild-and-rename", "ALTER TABLE books FORCE, RENAME TO books_"+mode)
	query("not-renamed", "SELECT COUNT(*) FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'books_"+mode+"'")
	exec("instant-and-rename", "ALTER TABLE books ADD COLUMN c_"+mode+" INT, RENAME TO books_"+mode)
	query("renamed", "SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME LIKE 'books%' ORDER BY TABLE_NAME")
	query("index-kept", "SELECT INDEX_NAME FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'books_"+mode+"' AND INDEX_NAME = 'books_idx'")
	exec("rename-back", "RENAME TABLE books_"+mode+" TO books")
	// The index's counters: an ANN search and a change it sees.
	query("ann", "SELECT id FROM books ORDER BY approx_distance(embedding, string_to_vector('[1,1,1]'), 'distance_measure=l2_squared') LIMIT 2")
	// Each update changes the embedding (one that does not is not
	// counted), and moves the row far from the searches' vector.
	far := 2000 + 2*i
	exec("update", fmt.Sprintf("UPDATE books SET embedding = string_to_vector('[%d,%d,%d]') WHERE id = 1", far, far, far))
	query("counters", "SELECT CONCAT(QUERIES, ' ', MUTATIONS) FROM information_schema.innodb_vector_indexes WHERE INDEX_NAME = 'books_idx'")

	// Prepared statements.
	prepared("prepared-create", "CREATE TABLE p_"+mode+" (id INT PRIMARY KEY, e VECTOR(2) USING VARBINARY)")
	prepared("prepared-insert", "INSERT INTO p_"+mode+" VALUES (?, string_to_vector(?))", 1, "[1,2]")
	preparedQuery("prepared-read", "SELECT vector_to_string(e) FROM p_"+mode+" WHERE id = ?", 1)
	prepared("prepared-too-many-dimensions", "CREATE TABLE pbig_"+mode+" (e VECTOR(16001) USING VARBINARY)")
	prepared("prepared-rebuild", "ALTER TABLE books FORCE")
	prepared("prepared-instant", "ALTER TABLE books ADD COLUMN pc_"+mode+" INT")
	preparedQuery("prepared-ann", "SELECT id FROM books ORDER BY approx_distance(embedding, string_to_vector('[1,1,1]'), 'distance_measure=l2_squared') LIMIT 2")
	prepared("prepared-update", "UPDATE books SET embedding = string_to_vector(?) WHERE id = ?", fmt.Sprintf("[%d,%d,%d]", far+1, far+1, far+1), 2)
	query("prepared-counters", "SELECT CONCAT(QUERIES, ' ', MUTATIONS) FROM information_schema.innodb_vector_indexes WHERE INDEX_NAME = 'books_idx'")
	// The session goes on after the refusals.
	query("after", "SELECT 1")
	return nil
}
