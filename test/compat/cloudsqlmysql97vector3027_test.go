//go:build compat

package compat

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	cloudsqlmysql "cloud.google.com/go/cloudsqlconn/mysql/mysql"
	sqladmin "google.golang.org/api/sqladmin/v1"
)

// mysqlClientErrors are the mysql client's --force error lines in out, as
// "<code> <message>".
func mysqlClientErrors(out string) []string {
	var got []string
	for _, m := range regexp.MustCompile(`ERROR (\d+) \([0-9A-Z]+\) at line \d+: ([^\n]*)`).FindAllStringSubmatch(out, -1) {
		got = append(got, m[1]+" "+m[2])
	}
	return got
}

// wantLines checks that out has each of want as a line of its own.
func wantLines(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains("\n"+out, "\n"+w+"\n") {
			t.Errorf("the client's output lacks the line %q", w)
		}
	}
}

// TestCloudSQLMySQL97Vector3027 (#3027): Cloud SQL for MySQL 9.7's vector
// search, Agent Platform integration and skip_character_set_client_handshake
// as Google documents them (vector-search's "Version differences",
// generate-manage-vector-embeddings, enable-vector-search,
// create-manage-vector-indexes, work-with-vectors-preview,
// integrate-cloud-sql-with-vertex-ai, the flags page and
// upgrade-major-db-version-inplace, re-read 2026-12-16), through the mysql
// client behind Google's Cloud SQL Auth Proxy (on an internal Docker
// network; --get-server-public-key, as Google says caching_sha2_password
// accounts may need) and the official Go connector:
//   - with cloudsql_vector off, a table takes several VECTOR columns, with
//     or without dimensions (2,048 by default) and USING VARBINARY; no
//     COMMENT or CONSTRAINT is added; vector_to_string is in scientific
//     notation; vector_distance works; more than 16,383 dimensions and
//     CREATE VECTOR INDEX are mysqld's own errors;
//   - with it on, a table with two vector columns takes no vector index, a
//     table with one does, approx_distance searches it (QUERIES), a
//     second vector column is refused, and mysql.create_vector_index and
//     NEAREST..TO work;
//   - mysql.ml_embedding is there (enableGoogleMlIntegration) and reaches
//     the model gateway;
//   - skip_character_set_client_handshake on: the server starts, and a
//     session that asks for latin1 gets the server's utf8mb4, through the
//     Auth Proxy and the connector; off, it keeps latin1.
//
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete, sql.operations.get, sql.connect.get, sql.connect.generateEphemeral
func TestCloudSQLMySQL97Vector3027(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql-mysql")
	}
	if os.Getenv(EnvCLI) == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	if exec.Command("docker", "info").Run() != nil {
		t.Skip("docker is not available")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	svc := sqlAdminService(t, h)
	p := h.Project()
	name := "ct-vec97-" + fmt.Sprint(time.Now().UnixNano()%1e6)
	in := createSQLInstance(t, svc, p, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "MYSQL_9_7", RootPassword: "Root-pass1",
		Region: "us-central1", Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2", EnableGoogleMlIntegration: true,
			DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql.enable_google_ml_integration", Value: "on"}}}})
	run := mysqlClientSandbox(ctx, t)
	client := func(stdin string) string {
		t.Helper()
		out, err := run(t, stdin, []string{"-e", "MYSQL_PWD=Root-pass1"}, "proxy", in.ConnectionName, "6545",
			"mysql", "-h", "127.0.0.1", "-P", "6545", "-u", "root", "-N", "--force", "--default-character-set=latin1", "--get-server-public-key")
		t.Logf("the mysql client:\n%s", out)
		if err != nil && !strings.Contains(out, "EXIT 1") {
			t.Fatalf("the client did not run: %v", err)
		}
		return out
	}

	// cloudsql_vector off.
	out := client(strings.Join([]string{
		"SELECT CONCAT('CS=', @@character_set_client, '|', @@character_set_results);",
		"CREATE DATABASE v;",
		"USE v;",
		"CREATE TABLE t (id INT PRIMARY KEY, a VECTOR USING VARBINARY, b VECTOR(3) USING VARBINARY, c VECTOR(3));",
		"SELECT CONCAT('DIMS=', GROUP_CONCAT(CONCAT(COLUMN_NAME, ':', DATA_TYPE, ':', CHARACTER_OCTET_LENGTH DIV 4, ':', COLUMN_COMMENT) ORDER BY COLUMN_NAME)) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = 'v' AND TABLE_NAME = 't' AND COLUMN_NAME <> 'id';",
		"SELECT CONCAT('CHECKS=', COUNT(*)) FROM information_schema.CHECK_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = 'v';",
		"INSERT INTO t VALUES (1, NULL, string_to_vector('[1,2,3]'), string_to_vector('[1,0,0]'));",
		"SELECT CONCAT('S=', vector_to_string(b)) FROM t;",
		"SELECT CONCAT('D=', vector_distance(b, c), '|', cosine_distance(c, c), '|', dot_product(b, c)) FROM t;",
		"SELECT CONCAT('DIM=', vector_dim(b)) FROM t;",
		"CREATE TABLE big (e VECTOR(16384));",
		"CREATE VECTOR INDEX i ON t(b) USING SCANN DISTANCE_MEASURE=L2_SQUARED;",
		"",
	}, "\n"))
	wantLines(t, out, "CS=latin1|latin1", "DIMS=a:vector:2048:,b:vector:3:,c:vector:3:", "CHECKS=0",
		"S=[1.00000e+00,2.00000e+00,3.00000e+00]", "D=13|0|1", "DIM=3")
	errs := mysqlClientErrors(out)
	if len(errs) != 2 || !strings.HasPrefix(errs[0], "6137 ") || !strings.HasPrefix(errs[1], "1064 ") {
		t.Errorf("the errors with cloudsql_vector off: %q, want 6137 (16,384 dimensions) and 1064 (CREATE VECTOR INDEX)", errs)
	}

	// The Agent Platform integration: the function is there, and reaches
	// the gateway.
	drv := "cloudsql-vec97-" + fmt.Sprint(time.Now().UnixNano()%1e6)
	cleanup, err := cloudsqlmysql.RegisterDriver(drv, connectorOptions(h)...)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cleanup() }()
	open := func() *sql.DB {
		db, err := sql.Open(drv, fmt.Sprintf("root:Root-pass1@%s(%s)/v?collation=latin1_swedish_ci", drv, in.ConnectionName))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	db := open()
	var vec []byte
	err = db.QueryRowContext(ctx, "SELECT mysql.ml_embedding(?, 'A burrow keeps the colony dry.')", embeddingModel).Scan(&vec)
	if os.Getenv(EnvLocalAI) == "" {
		if err == nil || !strings.Contains(err.Error(), "local Agent Platform endpoint, which is not running") {
			t.Errorf("ml_embedding without the local endpoint: %d bytes, %v", len(vec), err)
		}
	} else if err != nil || len(vec) == 0 || len(vec)%4 != 0 {
		t.Errorf("ml_embedding: %d bytes, %v", len(vec), err)
	} else if _, err := db.ExecContext(ctx, fmt.Sprintf("CREATE TABLE emb (id INT PRIMARY KEY, e VECTOR(%d))", len(vec)/4)); err != nil {
		t.Errorf("a VECTOR(%d) table: %v", len(vec)/4, err)
	} else if _, err := db.ExecContext(ctx, "INSERT INTO emb VALUES (1, mysql.ml_embedding(?, 'x'))", embeddingModel); err != nil {
		t.Errorf("ml_embedding into a VECTOR column: %v", err)
	}
	var cs string
	if err := db.QueryRowContext(ctx, "SELECT @@character_set_client").Scan(&cs); err != nil || cs != "latin1" {
		t.Errorf("the connector's session with the flag off: %q %v", cs, err)
	}

	// cloudsql_vector and skip_character_set_client_handshake on.
	op, err := svc.Instances.Patch(p, name, &sqladmin.DatabaseInstance{Settings: &sqladmin.Settings{DatabaseFlags: []*sqladmin.DatabaseFlags{
		{Name: "cloudsql.enable_google_ml_integration", Value: "on"}, {Name: "cloudsql_vector", Value: "on"},
		{Name: "skip_character_set_client_handshake", Value: "on"}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	if op = waitSQLOpDone(t, svc, p, op); op.Error != nil {
		t.Fatalf("patch: %+v", op.Error.Errors[0])
	}
	out = client(strings.Join([]string{
		"SELECT CONCAT('CS=', @@character_set_client, '|', @@character_set_results);",
		"USE v;",
		"CREATE VECTOR INDEX i ON t(b) USING SCANN DISTANCE_MEASURE=L2_SQUARED;",
		"CREATE TABLE books (id INT PRIMARY KEY, title VARCHAR(20), embedding VECTOR(3) USING VARBINARY);",
		"SET SESSION cte_max_recursion_depth = 2000;",
		"INSERT INTO books WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1000) SELECT i, CONCAT('b', i), string_to_vector(CONCAT('[', i, ',', 1000 - i, ',7]')) FROM n;",
		"ANALYZE TABLE books;",
		"CREATE VECTOR INDEX vi ON books(embedding) USING SCANN DISTANCE_MEASURE=L2_SQUARED;",
		"SELECT CONCAT('A=', GROUP_CONCAT(id ORDER BY id)) FROM (SELECT id FROM books ORDER BY approx_distance(embedding, string_to_vector('[500.3,499.7,7]'), 'distance_measure=l2_squared') LIMIT 3) x;",
		"SELECT CONCAT('INDEX=', INDEX_NAME, '|', DIST_MEASURE, '|', QUERIES) FROM information_schema.innodb_vector_indexes;",
		"ALTER TABLE books ADD COLUMN e2 VECTOR(3);",
		"SELECT CONCAT('DIM=', vector_dim(embedding)) FROM books WHERE id = 1;",
		"DROP INDEX vi ON books;",
		"CALL mysql.create_vector_index('vi2', 'v.books', 'embedding', 'index_type=BRUTE_FORCE, num_neighbors=3');",
		"SELECT CONCAT('N=', GROUP_CONCAT(id ORDER BY id)) FROM books WHERE NEAREST(embedding) TO (string_to_vector('[500.3,499.7,7]'));",
		"SELECT CONCAT('VI=', index_name, '|', column_name) FROM mysql.vector_indexes;",
		"SELECT CONCAT('KNN=', vector_distance(b, c)) FROM t;",
		"SELECT CONCAT('ROWS=', COUNT(*)) FROM books;",
		"",
	}, "\n"))
	wantLines(t, out, "CS=utf8mb4|utf8mb4", "A=499,500,501", "INDEX=vi|L2_SQUARED|1", "DIM=3", "N=499,500,501",
		"VI=v.vi2|embedding", "KNN=13", "ROWS=1000")
	want := []string{
		"1235 This version of MySQL doesn't yet support 'a vector index on a table with more than one vector embedding column'",
		"1235 This version of MySQL doesn't yet support 'more than one vector embedding column in a table with a vector index'",
	}
	if got := mysqlClientErrors(out); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("the errors with cloudsql_vector on were\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	db = open()
	eventually(t, "the connector's session", func() error { return db.QueryRowContext(ctx, "SELECT @@character_set_client").Scan(&cs) })
	if cs != "utf8mb4" {
		t.Errorf("the connector's session with skip_character_set_client_handshake: %q, want the server's utf8mb4", cs)
	}
}

// TestCloudSQLMySQL97VectorUpgrade3027 (#3027): an 8.4 instance with
// cloudsql_vector on and vector data upgrades to MySQL 9.7 as
// upgrade-major-db-version-inplace and vector-search give it (re-read
// 2026-12-16): a non-vector secondary index on a vector column is the
// precheck's ERROR and fails the upgrade's operation, the instance staying
// on 8.4 ("Non-vector secondary indexes
// are disallowed on vector columns when cloudsql_vector is enabled"); once
// it is dropped, the upgrade carries the embeddings into MySQL 9.7's VECTOR
// type ("migrates ... to the community-based storage format") with no
// COMMENT or CONSTRAINT, and the table takes a vector index again.
//
// covers: sql.instances.insert, sql.instances.get, sql.instances.patch, sql.instances.delete, sql.instances.preCheckMajorVersionUpgrade, sql.operations.get
func TestCloudSQLMySQL97VectorUpgrade3027(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvMySQL) == "" {
		t.Skip("needs --services cloudsql-mysql")
	}
	if os.Getenv(EnvCLI) == "" {
		t.Skipf("%s is not set", EnvCLI)
	}
	if exec.Command("docker", "info").Run() != nil {
		t.Skip("docker is not available")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	svc := sqlAdminService(t, h)
	p := h.Project()
	name := "ct-vecup97-" + fmt.Sprint(time.Now().UnixNano()%1e6)
	in := createSQLInstance(t, svc, p, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "MYSQL_8_4", RootPassword: "Root-pass1",
		Region: "us-central1", Settings: &sqladmin.Settings{Tier: "db-perf-optimized-N-2",
			DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql_vector", Value: "on"}}}})
	run := mysqlClientSandbox(ctx, t)
	client := func(stdin string) string {
		t.Helper()
		out, err := run(t, stdin, []string{"-e", "MYSQL_PWD=Root-pass1"}, "proxy", in.ConnectionName, "6546",
			"mysql", "-h", "127.0.0.1", "-P", "6546", "-u", "root", "-N", "--force", "--get-server-public-key")
		t.Logf("the mysql client:\n%s", out)
		if err != nil && !strings.Contains(out, "EXIT 1") {
			t.Fatalf("the client did not run: %v", err)
		}
		return out
	}
	out := client(strings.Join([]string{
		"CREATE DATABASE v;",
		"USE v;",
		"CREATE TABLE books (id INT PRIMARY KEY, title VARCHAR(20), embedding VECTOR(3) USING VARBINARY);",
		"SET SESSION cte_max_recursion_depth = 2000;",
		"INSERT INTO books WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1000) SELECT i, CONCAT('b', i), string_to_vector(CONCAT('[', i, ',', 1000 - i, ',7]')) FROM n;",
		"CREATE VECTOR INDEX vi ON books(embedding) USING SCANN DISTANCE_MEASURE=L2_SQUARED;",
		"CREATE INDEX plain ON books(embedding);",
		"SELECT CONCAT('KEYS=', COUNT(DISTINCT INDEX_NAME)) FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = 'v' AND TABLE_NAME = 'books';",
		"",
	}, "\n"))
	wantLines(t, out, "KEYS=3")
	if errs := mysqlClientErrors(out); len(errs) != 0 {
		t.Fatalf("the 8.4 setup's errors: %q", errs)
	}
	upgrade := func() (*sqladmin.Operation, error) {
		return svc.Instances.Patch(p, name, &sqladmin.DatabaseInstance{DatabaseVersion: "MYSQL_9_7"}).Do()
	}
	op, err := svc.Instances.PreCheckMajorVersionUpgrade(p, name, &sqladmin.InstancesPreCheckMajorVersionUpgradeRequest{
		PreCheckMajorVersionUpgradeContext: &sqladmin.PreCheckMajorVersionUpgradeContext{TargetDatabaseVersion: "MYSQL_9_7"}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQLOpDone(t, svc, p, op)
	got, err := svc.Operations.Get(p, op.Name).Do()
	found := false
	if err == nil && got.PreCheckMajorVersionUpgradeContext != nil {
		for _, r := range got.PreCheckMajorVersionUpgradeContext.PreCheckResponse {
			if r.MessageType == "ERROR" && strings.Contains(r.Message, "Non-vector secondary indexes are disallowed on vector columns when cloudsql_vector is enabled") &&
				strings.Contains(r.Message, "plain") {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("the precheck to MYSQL_9_7 has no ERROR for the index plain: %v %+v", err, got.PreCheckMajorVersionUpgradeContext)
	}
	// The upgrade's operation fails with the precheck's error, and the
	// instance stays on 8.4.
	if op, err = upgrade(); err != nil {
		t.Fatal(err)
	}
	if op = waitSQLOpDone(t, svc, p, op); op.Error == nil || len(op.Error.Errors) == 0 ||
		!strings.Contains(op.Error.Errors[0].Message, "Non-vector secondary indexes are disallowed on vector columns when cloudsql_vector is enabled") {
		t.Fatalf("the upgrade with a non-vector index on a vector column: %+v", op.Error)
	}
	if after, err := svc.Instances.Get(p, name).Do(); err != nil || after.DatabaseVersion != "MYSQL_8_4" || after.State != "RUNNABLE" {
		t.Fatalf("after the failed upgrade: %v %v", after, err)
	}

	client("DROP INDEX plain ON v.books;\n")
	if op, err = upgrade(); err != nil {
		t.Fatal(err)
	}
	if op = waitSQLOpDone(t, svc, p, op); op.Error != nil {
		t.Fatalf("upgrade: %+v", op.Error.Errors[0])
	}
	out = client(strings.Join([]string{
		"USE v;",
		"SELECT CONCAT('V=', LEFT(VERSION(), 5));",
		"SELECT CONCAT('COL=', DATA_TYPE, '|', CHARACTER_OCTET_LENGTH, '|', COLUMN_COMMENT, '|', IS_NULLABLE) FROM information_schema.COLUMNS WHERE TABLE_SCHEMA = 'v' AND TABLE_NAME = 'books' AND COLUMN_NAME = 'embedding';",
		"SELECT CONCAT('CHECKS=', COUNT(*)) FROM information_schema.CHECK_CONSTRAINTS WHERE CONSTRAINT_SCHEMA = 'v';",
		"SELECT CONCAT('S=', vector_to_string(embedding)) FROM books WHERE id = 2;",
		"SELECT CONCAT('ROWS=', COUNT(*)) FROM books;",
		"CREATE VECTOR INDEX vi ON books(embedding) USING SCANN DISTANCE_MEASURE=L2_SQUARED;",
		"SELECT CONCAT('A=', GROUP_CONCAT(id ORDER BY id)) FROM (SELECT id FROM books ORDER BY approx_distance(embedding, string_to_vector('[500.3,499.7,7]'), 'distance_measure=l2_squared') LIMIT 3) x;",
		"SELECT CONCAT('INDEX=', INDEX_NAME, '|', QUERIES) FROM information_schema.innodb_vector_indexes;",
		"",
	}, "\n"))
	wantLines(t, out, "V=9.7.4", "COL=vector|12||YES", "CHECKS=0", "S=[2.00000e+00,9.98000e+02,7.00000e+00]", "ROWS=1000",
		"A=499,500,501", "INDEX=vi|1")
	if errs := mysqlClientErrors(out); len(errs) != 0 {
		t.Errorf("the errors on 9.7: %q", errs)
	}
}
