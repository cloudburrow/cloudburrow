//go:build compat

package compat

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLMySQLVectorNearestTo2666 (#2666): Cloud SQL for MySQL's
// Preview ANN predicate, NEAREST(column) TO (vector[, 'options']), as
// docs.cloud.google.com/sql/docs/mysql/work-with-vectors-preview gives it
// (read 2026-12-13), run by the mysql client (MySQL 8.4's, from the
// official mysql image) through Google's Cloud SQL Auth Proxy, in a
// container on an internal Docker network, on a MYSQL_8_0 instance the
// official sqladmin client makes with cloudsql_vector on. The table's
// 1,000 embeddings are [i, 1000 - i, 7], so the nearest rows to
// [500.3, 499.7, 7] are i = 500, 501, 499, 502, 498, ... with no ties:
//   - with no index, an exact search of 10 neighbors, with the fallback's
//     warning, counted in Cloudsql_vector_knn_fallback;
//   - with a Preview index (num_neighbors=3), Google's three forms: the
//     index's num_neighbors, the query's num_neighbors, and a scalar
//     predicate evaluated after the vector one; a prepared statement
//     whose vector is a placeholder; the table named by its database from
//     another session database; each an ANN search counted in QUERIES and
//     never a fallback;
//   - rebuilt TREE_SQ with COSINE, a search with num_partitions takes the
//     index's measure (no fallback);
//   - the refused forms: another statement than SELECT, a subquery, an
//     unknown option.
//
// covers: sql.instances.insert, sql.instances.get, sql.instances.delete, sql.connect.get, sql.connect.generateEphemeral
func TestCloudSQLMySQLVectorNearestTo2666(t *testing.T) {
	h := New(t)
	h.Endpoint(EnvSQLAdmin)
	if os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql-mysql")
	}
	if os.Getenv(EnvCLI) == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	if exec.Command("docker", "info").Run() != nil {
		t.Skip("docker is not available")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	svc := sqlAdminService(t, h)
	p := h.Project()
	name := "ct-vecnearest-" + fmt.Sprint(time.Now().UnixNano()%1e6)
	in := createSQLInstance(t, svc, p, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "MYSQL_8_0", RootPassword: "Root-pass1",
		Region: "us-central1", Settings: &sqladmin.Settings{Tier: "db-custom-2-7680",
			DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql_vector", Value: "on"}}}})
	run := mysqlClientSandbox(ctx, t)
	out, err := run(t, strings.Join([]string{
		"CREATE DATABASE nn;",
		"USE nn;",
		"CREATE TABLE books (id INTEGER PRIMARY KEY, title VARCHAR(60), printyear INT, embedding VECTOR(3) USING VARBINARY);",
		"SET SESSION cte_max_recursion_depth = 2000;",
		"INSERT INTO books WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1000) SELECT i, CONCAT('b', i), 1900 + i % 100, string_to_vector(CONCAT('[', i, ',', 1000 - i, ',7]')) FROM n;",
		"ANALYZE TABLE books;",
		// No index: exact, 10 neighbors, the fallback's warning.
		"SELECT CONCAT('N0=', GROUP_CONCAT(id ORDER BY id)) FROM books WHERE NEAREST(embedding) TO (string_to_vector('[500.3,499.7,7]'));",
		"SHOW WARNINGS;",
		"SELECT CONCAT('FB=', VARIABLE_VALUE) FROM performance_schema.global_status WHERE VARIABLE_NAME = 'Cloudsql_vector_knn_fallback';",
		"CALL mysql.create_vector_index('vectorIndex', 'nn.books', 'embedding', 'index_type=BRUTE_FORCE, num_neighbors=3');",
		// Google's three forms.
		"SELECT CONCAT('N1=', GROUP_CONCAT(id ORDER BY id)) FROM books WHERE NEAREST(embedding) TO (string_to_vector('[500.3,499.7,7]'));",
		"SELECT CONCAT('N2=', GROUP_CONCAT(id ORDER BY id)) FROM books WHERE NEAREST(embedding) TO (string_to_vector('[500.3,499.7,7]'), 'num_neighbors=5');",
		"SELECT CONCAT('N3=', GROUP_CONCAT(id ORDER BY id)) FROM books WHERE NEAREST(embedding) TO (string_to_vector('[500.3,499.7,7]'), 'num_neighbors=5') AND id % 2 = 0;",
		"SELECT CONCAT('ROW=', id, '|', title) FROM books b WHERE NEAREST(b.embedding) TO (string_to_vector('[500.3,499.7,7]'), 'num_neighbors=2') ORDER BY id DESC;",
		// A prepared statement, its vector a placeholder.
		"PREPARE s FROM 'SELECT CONCAT(''P='', GROUP_CONCAT(id ORDER BY id)) FROM books WHERE NEAREST(embedding) TO (string_to_vector(?), ''num_neighbors=4'')';",
		"SET @v = '[500.3,499.7,7]';",
		"EXECUTE s USING @v;",
		// The table by its database, from another session database.
		"USE mysql;",
		"SELECT CONCAT('Q=', GROUP_CONCAT(id ORDER BY id)) FROM nn.books WHERE NEAREST(embedding) TO (string_to_vector('[500.3,499.7,7]'));",
		"USE nn;",
		"SELECT CONCAT('INDEX=', INDEX_TYPE, '|', DIST_MEASURE, '|', QUERIES) FROM information_schema.innodb_vector_indexes;",
		"SELECT CONCAT('FB=', VARIABLE_VALUE) FROM performance_schema.global_status WHERE VARIABLE_NAME = 'Cloudsql_vector_knn_fallback';",
		// TREE_SQ with COSINE: the search takes the index's measure.
		"CALL mysql.alter_vector_index('nn.vectorIndex', 'index_type=TREE_SQ, num_partitions=10, distance_measure=COSINE, num_neighbors=4');",
		"SELECT CONCAT('N5=', COUNT(*)) FROM books WHERE NEAREST(embedding) TO (string_to_vector('[500.3,499.7,7]'), 'num_partitions=3');",
		"SELECT CONCAT('INDEX=', INDEX_TYPE, '|', DIST_MEASURE, '|', QUERIES) FROM information_schema.innodb_vector_indexes;",
		"SELECT CONCAT('FB=', VARIABLE_VALUE) FROM performance_schema.global_status WHERE VARIABLE_NAME = 'Cloudsql_vector_knn_fallback';",
		// The refused forms.
		"DELETE FROM books WHERE NEAREST(embedding) TO (string_to_vector('[500.3,499.7,7]'));",
		"SELECT title FROM books WHERE NEAREST(embedding) TO (string_to_vector('[500.3,499.7,7]')) AND id IN (SELECT id FROM books WHERE printyear > 1950);",
		"SELECT title FROM books WHERE NEAREST(embedding) TO (string_to_vector('[500.3,499.7,7]'), 'num_leaves=3');",
		"SELECT CONCAT('ROWS=', COUNT(*)) FROM books;",
		"",
	}, "\n"), []string{"-e", "MYSQL_PWD=Root-pass1"}, "proxy", in.ConnectionName, "6544",
		"mysql", "-h", "127.0.0.1", "-P", "6544", "-u", "root", "-N", "--force")
	t.Logf("the mysql client:\n%s", out)
	if err != nil && !strings.Contains(out, "EXIT 1") {
		t.Fatalf("the client did not run: %v", err)
	}
	for _, w := range []string{
		"N0=496,497,498,499,500,501,502,503,504,505",
		"FB=1",
		"N1=499,500,501",
		"N2=498,499,500,501,502",
		"N3=498,500,502",
		"ROW=501|b501",
		"ROW=500|b500",
		"P=499,500,501,502",
		"Q=499,500,501",
		"INDEX=BRUTE_FORCE|L2_SQUARED|6",
		"N5=4",
		"INDEX=TREE_SQ|COSINE|1",
		"ROWS=1000",
	} {
		if !strings.Contains(out, "\n"+w+"\n") && !strings.HasPrefix(out, w+"\n") {
			t.Errorf("the client's output lacks the line %q", w)
		}
	}
	if !strings.Contains(out, "Exact (KNN) search was performed instead of an ANN search: there is no vector index on the base table") {
		t.Errorf("no fallback warning for the search without an index")
	}
	if n := strings.Count(out, "\nFB=1\n"); n != 3 {
		t.Errorf("Cloudsql_vector_knn_fallback was 1 %d times, want 3 (only the search without an index falls back)", n)
	}
	var got []string
	for _, m := range regexp.MustCompile(`ERROR (\d+) \([0-9A-Z]+\) at line \d+: ([^\n]*)`).FindAllStringSubmatch(out, -1) {
		got = append(got, m[1]+" "+m[2])
	}
	want := []string{
		"1235 This version of MySQL doesn't yet support 'NEAREST..TO in a statement other than SELECT'",
		"1235 This version of MySQL doesn't yet support 'subqueries with NEAREST..TO'",
		"1231 Unknown NEAREST..TO parameter 'num_leaves': num_neighbors and num_partitions are supported",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("the errors were\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
