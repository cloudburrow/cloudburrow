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

// TestCloudSQLMySQLVectorPreviewProcedures2666 (#2666): Cloud SQL for
// MySQL's Preview vector index procedures, as
// docs.cloud.google.com/sql/docs/mysql/work-with-vectors-preview gives
// them (read 2026-12-13), called by the mysql client (MySQL 8.4's, from
// the official mysql image) through Google's Cloud SQL Auth Proxy, in a
// container on an internal Docker network, on a MYSQL_8_0 instance that
// the official sqladmin client makes with cloudsql_vector on:
//   - Google's walkthrough: a one-row table gets a BRUTE_FORCE index from
//     CALL mysql.create_vector_index('vectorIndex', 'dbname.books',
//     'embedding', 'index_type=BRUTE_FORCE, distance_measure=L2_SQUARED'),
//     which mysql.vector_indexes lists with Google's columns, and which
//     counts the table's mutations;
//   - mysql.alter_vector_index rebuilds it with other parameters (TREE_SQ
//     with num_partitions once the table has 1,000 rows), and with an
//     empty string with the parameters it was given; QUERIES counts an
//     ANN search on it;
//   - mysql.drop_vector_index drops it, with its triggers;
//   - the documented rules: a unique index name in the database, one index
//     a table, TREE_SQ and TREE_AH need 1,000 rows, num_partitions needs
//     index_type, is not for BRUTE_FORCE, and needs 100 rows a partition,
//     the values distance_measure and index_type take, and BRUTE_FORCE
//     the default below 10,000 rows;
//   - a GA index (CREATE VECTOR INDEX) is listed in mysql.vector_indexes
//     and mysql.drop_vector_index drops it;
//   - with cloudsql_vector turned off the procedures are gone and
//     mysql.vector_indexes keeps its entries.
//
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete, sql.connect.get, sql.connect.generateEphemeral
func TestCloudSQLMySQLVectorPreviewProcedures2666(t *testing.T) {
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
	name := "ct-vecpreview-" + fmt.Sprint(time.Now().UnixNano()%1e6)
	in := createSQLInstance(t, svc, p, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "MYSQL_8_0", RootPassword: "Root-pass1",
		Region: "us-central1", Settings: &sqladmin.Settings{Tier: "db-custom-2-7680",
			DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql_vector", Value: "on"}}}})
	run := mysqlClientSandbox(ctx, t)
	client := func(t *testing.T, script string) string {
		t.Helper()
		out, err := run(t, script, []string{"-e", "MYSQL_PWD=Root-pass1"}, "proxy", in.ConnectionName, "6543",
			"mysql", "-h", "127.0.0.1", "-P", "6543", "-u", "root", "-N", "--force")
		t.Logf("the mysql client:\n%s", out)
		if err != nil && !strings.Contains(out, "EXIT 1") {
			t.Fatalf("the client did not run: %v", err)
		}
		return out
	}
	errorsOf := func(out string) []string {
		var got []string
		for _, m := range regexp.MustCompile(`ERROR (\d+) \([0-9A-Z]+\) at line \d+: ([^\n]*)`).FindAllStringSubmatch(out, -1) {
			got = append(got, m[1]+" "+m[2])
		}
		return got
	}
	wantLines := func(out string, want ...string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(out, "\n"+w+"\n") && !strings.HasPrefix(out, w+"\n") {
				t.Errorf("the client's output lacks the line %q", w)
			}
		}
	}
	const (
		dict     = "SELECT CONCAT('DICT=', index_name, '|', table_name, '|', column_name, '|', index_options, '|', status, '|', update_time >= create_time) FROM mysql.vector_indexes;"
		triggers = "SELECT CONCAT('TRIGGERS=', COUNT(*)) FROM information_schema.TRIGGERS WHERE EVENT_OBJECT_SCHEMA = 'dbname' AND EVENT_OBJECT_TABLE = 'books';"
		state    = "SELECT CONCAT('INDEX=', INDEX_NAME, '|', INDEX_TYPE, '|', DIST_MEASURE, '|', NUM_LEAVES, '|', QUERIES, '|', MUTATIONS) FROM information_schema.innodb_vector_indexes;"
	)
	script := strings.Join([]string{
		"CREATE DATABASE dbname;",
		"CREATE TABLE dbname.books (id INTEGER PRIMARY KEY AUTO_INCREMENT, title VARCHAR(60), embedding VECTOR(3) USING VARBINARY);",
		"INSERT INTO dbname.books VALUES (1, 'book title', string_to_vector('[1,2,3]'));",
		"commit;",
		// Google's walkthrough, step 5.
		"CALL mysql.create_vector_index('vectorIndex', 'dbname.books', 'embedding', 'index_type=BRUTE_FORCE, distance_measure=L2_SQUARED');",
		dict, triggers, state,
		"SELECT CONCAT('SHOWINDEX=', COUNT(*)) FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = 'dbname' AND TABLE_NAME = 'books' AND INDEX_NAME = 'vectorIndex';",
		"INSERT INTO dbname.books (title, embedding) VALUES ('second', string_to_vector('[4,5,6]'));",
		state,
		// The documented rules (errors 1 to 4).
		"CALL mysql.create_vector_index('vectorIndex', 'dbname.books', 'embedding', '');",
		"CALL mysql.create_vector_index('other', 'dbname.books', 'embedding', '');",
		"CALL mysql.alter_vector_index('dbname.vectorIndex', 'index_type=TREE_SQ');",
		"CALL mysql.alter_vector_index('dbname.missing', '');",
		// 1,000 more rows: TREE_SQ with num_partitions (1,002 rows, so 10 at most).
		"SET SESSION cte_max_recursion_depth = 2000;",
		"INSERT INTO dbname.books (title, embedding) WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1000) SELECT CONCAT('b', i), string_to_vector(CONCAT('[', i % 7, ',', i % 11, ',', i % 13, ']')) FROM n;",
		"CALL mysql.alter_vector_index('dbname.vectorIndex', 'index_type=TREE_SQ, num_partitions=11');",
		"CALL mysql.alter_vector_index('dbname.vectorIndex', 'index_type=TREE_SQ, num_partitions=10, distance_measure=cosine');",
		dict, state,
		// An empty string rebuilds it with the parameters it was given.
		"CALL mysql.alter_vector_index('dbname.vectorIndex', '');",
		dict, triggers,
		"SELECT id FROM dbname.books ORDER BY approx_distance(embedding, string_to_vector('[3,5,7]'), 'distance_measure=cosine') LIMIT 3;",
		state,
		"CALL mysql.drop_vector_index('dbname.vectorIndex');",
		"SELECT CONCAT('AFTERDROP=', (SELECT COUNT(*) FROM mysql.vector_indexes), '|', (SELECT COUNT(*) FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = 'dbname' AND TABLE_NAME = 'books' AND INDEX_NAME = 'vectorIndex'));",
		triggers,
		// Parameters (errors 5 to 12).
		"CALL mysql.create_vector_index('i', 'dbname.books', 'embedding', 'num_partitions=2');",
		"CALL mysql.create_vector_index('i', 'dbname.books', 'embedding', 'index_type=BRUTE_FORCE, num_partitions=2');",
		"CALL mysql.create_vector_index('i', 'dbname.books', 'embedding', 'index_type=FLAT');",
		"CALL mysql.create_vector_index('i', 'dbname.books', 'embedding', 'distance_measure=L1');",
		"CALL mysql.create_vector_index('i', 'dbname.books', 'embedding', 'num_neighbors=0');",
		"CALL mysql.create_vector_index('i', 'dbname.books', 'embedding', 'leaves=4');",
		"CALL mysql.create_vector_index('i', 'books', 'embedding', '');",
		"CALL mysql.create_vector_index('i', 'dbname.books', 'title', '');",
		// Defaults: BRUTE_FORCE below 10,000 rows, L2_SQUARED.
		"CALL mysql.create_vector_index('i', 'dbname.books', 'embedding', NULL);",
		"CALL mysql.alter_vector_index('dbname.i', 'index_type=TREE_AH, num_neighbors=5');",
		dict, state,
		// A GA index (CREATE VECTOR INDEX) is listed, and dropped by the
		// Preview procedure.
		"CREATE TABLE dbname.ga (id INT PRIMARY KEY, embedding VECTOR(3) USING VARBINARY);",
		"INSERT INTO dbname.ga SELECT id, embedding FROM dbname.books;",
		"CREATE VECTOR INDEX ga_idx ON dbname.ga(embedding) USING SCANN DISTANCE_MEASURE = L2_SQUARED;",
		"SELECT CONCAT('GA=', INDEX_TYPE, '|', DIST_MEASURE, '|', NUM_LEAVES) FROM information_schema.innodb_vector_indexes WHERE INDEX_NAME = 'ga_idx';",
		"SELECT CONCAT('GADICT=', index_options, '|', status) FROM mysql.vector_indexes WHERE index_name = 'dbname.ga_idx';",
		"CALL mysql.drop_vector_index('dbname.ga_idx');",
		"SELECT CONCAT('GADROP=', COUNT(*)) FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = 'dbname' AND TABLE_NAME = 'ga' AND INDEX_NAME = 'ga_idx';",
		"",
	}, "\n")
	out := client(t, script)
	wantLines(out,
		"DICT=dbname.vectorIndex|dbname.books|embedding|index_type=BRUTE_FORCE, distance_measure=L2_SQUARED|ACTIVE|1",
		"TRIGGERS=3",
		"INDEX=vectorIndex|BRUTE_FORCE|L2_SQUARED|0|0|0",
		"SHOWINDEX=1",
		"INDEX=vectorIndex|BRUTE_FORCE|L2_SQUARED|0|0|1",
		"DICT=dbname.vectorIndex|dbname.books|embedding|index_type=TREE_SQ, num_partitions=10, distance_measure=COSINE|ACTIVE|1",
		"INDEX=vectorIndex|TREE_SQ|COSINE|10|0|0",
		"INDEX=vectorIndex|TREE_SQ|COSINE|10|1|0",
		"AFTERDROP=0|0",
		"TRIGGERS=0",
		"DICT=dbname.i|dbname.books|embedding|index_type=TREE_AH, num_neighbors=5|ACTIVE|1",
		"INDEX=i|TREE_AH|L2_SQUARED|10|0|0",
		"GA=TREE_SQ|L2_SQUARED|32",
		"GADICT=distance_measure=L2_SQUARED|ACTIVE",
		"GADROP=0",
	)
	if n := strings.Count(out, "\nTRIGGERS=3\n"); n != 2 {
		t.Errorf("%d TRIGGERS=3 lines, want 2 (after the creation and after the rebuild)", n)
	}
	want := []string{
		"1061 Vector index 'dbname.vectorIndex' already exists: an index name must be unique within the database",
		"1235 This version of MySQL doesn't yet support 'more than one vector index per table'",
		"1105 A TREE_SQ index needs at least 1000 rows with non-NULL embeddings; the table has 2",
		"1091 Vector index 'dbname.missing' doesn't exist",
		"1105 num_partitions 11 needs at least 1100 rows with non-NULL embeddings; the table has 1002",
		"1105 num_partitions is only allowed when index_type is specified",
		"1105 num_partitions isn't applicable to a BRUTE_FORCE index",
		"1231 Variable 'index_type' can't be set to the value of 'FLAT'",
		"1231 Variable 'distance_measure' can't be set to the value of 'L1'",
		"1231 Variable 'num_neighbors' can't be set to the value of '0'",
		"1105 Unknown vector index parameter 'leaves': distance_measure, num_neighbors, index_type and num_partitions are supported",
		"1105 Incorrect vector table name 'books': give it as DB_NAME.TABLE_NAME",
		"1105 Column 'title' is not a vector embedding column",
	}
	if got := errorsOf(out); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("the errors were\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// cloudsql_vector off: "prevents you from creating ... vector search
	// indexes" and "Keeps the data dictionary table entries".
	op, err := svc.Instances.Patch(p, name, &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{
		DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql_vector", Value: "off"}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if op = waitSQLOpDone(t, svc, p, op); op.Error != nil {
		t.Fatalf("turn cloudsql_vector off: %+v", op.Error.Errors[0])
	}
	out = client(t, strings.Join([]string{
		"CALL mysql.create_vector_index('j', 'dbname.books', 'embedding', '');",
		"CALL mysql.drop_vector_index('dbname.i');",
		"SELECT CONCAT('KEPT=', index_name, '|', index_options) FROM mysql.vector_indexes;",
		"",
	}, "\n"))
	wantLines(out, "KEPT=dbname.i|index_type=TREE_AH, num_neighbors=5")
	want = []string{
		"1305 PROCEDURE mysql.create_vector_index does not exist",
		"1305 PROCEDURE mysql.drop_vector_index does not exist",
	}
	if got := errorsOf(out); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("with cloudsql_vector off the errors were\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
