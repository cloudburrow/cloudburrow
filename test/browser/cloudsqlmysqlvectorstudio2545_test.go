//go:build browser

package browser

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	sqladmin "google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLMySQLVectorStudioThroughThePage2545 (#2545), in the sql
// shard: Cloud SQL Studio on a MySQL instance created with cloudsql_vector
// on, signed in as a user users.insert made (not root), runs Cloud SQL's
// vector syntax as the server does on every path
// (docs.cloud.google.com/sql/docs/mysql/work-with-vectors,
// create-manage-vector-indexes and vector-search, read 2026-12-07): a
// VECTOR(3) column, string_to_vector and vector_to_string, 16,001
// dimensions refused, CREATE VECTOR INDEX on 1,000 rows, an ANN search
// with approx_distance, and ALTER TABLE books FORCE refused alone and with
// a RENAME in the same statement, leaving the table as it was, while an
// instant ALTER TABLE that renames it runs.
func TestCloudSQLMySQLVectorStudioThroughThePage2545(t *testing.T) {
	needService(t, "cloudsql-instances")
	svc := sqlAdminSDK(t)
	project := servedProject(t)
	sfx := time.Now().UnixNano() % 1e6
	name := fmt.Sprintf("browser-vec-%d", sfx)
	op, err := svc.Instances.Insert(project, &sqladmin.DatabaseInstance{Name: name, DatabaseVersion: "MYSQL_8_0", RootPassword: "Root-pass1",
		Settings: &sqladmin.Settings{Tier: "db-custom-2-7680",
			DatabaseFlags: []*sqladmin.DatabaseFlags{{Name: "cloudsql_vector", Value: "on"}}}}).Do()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if d, err := svc.Instances.Delete(project, name).Do(); err == nil {
			waitSQL(t, svc, project, d, 5*time.Minute)
		}
	})
	waitSQL(t, svc, project, op, 10*time.Minute)
	op, err = svc.Databases.Insert(project, name, &sqladmin.Database{Name: "vecdb"}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQL(t, svc, project, op, 2*time.Minute)
	user, password := fmt.Sprintf("vec%d", sfx), "Vector-pw-2545"
	op, err = svc.Users.Insert(project, name, &sqladmin.User{Name: user, Password: password, Host: "%"}).Do()
	if err != nil {
		t.Fatal(err)
	}
	waitSQL(t, svc, project, op, 2*time.Minute)

	p := open(t)
	p.expected = append(p.expected, "/api/studio/")
	p.navigate("/cloudsql-instances/" + name + "?project=" + url.QueryEscape(project) + "&tab=studio")
	p.waitFor(`document.getElementById("dbs-signin-title") !== null`)
	p.dbStudioSignIn("vecdb", user, password)
	p.waitFor(`document.querySelector("#dbs-explorer #dbs-current") !== null`)

	// ran runs sql and returns the result's cells, or its error.
	ran := func(sql string) (cells []string, errText string) {
		t.Helper()
		p.eval(`(() => { for (const id of ["dbs-results-table", "dbs-error", "dbs-message"]) document.getElementById(id)?.remove(); return true; })()`, nil)
		p.dbStudioRun(sql)
		p.eval(`(document.getElementById("dbs-error") || {}).textContent || ""`, &errText)
		p.eval(`[...document.querySelectorAll("#dbs-results-table td")].map((n) => n.textContent)`, &cells)
		return cells, errText
	}
	ok := func(sql string) []string {
		t.Helper()
		cells, e := ran(sql)
		if e != "" {
			t.Fatalf("%.100s: %s", sql, e)
		}
		return cells
	}
	refused := func(sql, code string) {
		t.Helper()
		if _, e := ran(sql); !strings.Contains(e, code) {
			t.Errorf("%s: the Studio shows %q; want error %s", sql, e, code)
		}
	}
	ok("CREATE TABLE vt (id INT PRIMARY KEY, e VECTOR(3) USING VARBINARY);")
	ok("INSERT INTO vt VALUES (1, string_to_vector('[1,2,3]'));")
	if cells := ok("SELECT id, octet_length(e) AS bytes FROM vt;"); strings.Join(cells, ",") != "1,12" {
		t.Errorf("the vector's row reads %q", cells)
	}
	refused("CREATE TABLE big (e VECTOR(16001) USING VARBINARY);", "1074")
	ok("CREATE TABLE books (id INT PRIMARY KEY, embedding VECTOR(3) USING VARBINARY);")
	ok("INSERT INTO books WITH RECURSIVE n (i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 1000) " +
		"SELECT i, string_to_vector(CONCAT('[', i, ',', i, ',', i, ']')) FROM n;")
	ok("CREATE VECTOR INDEX books_idx ON books(embedding) USING SCANN DISTANCE_MEASURE = L2_SQUARED;")
	if cells := ok("SELECT id FROM books ORDER BY approx_distance(embedding, string_to_vector('[1,1,1]'), 'distance_measure=l2_squared') LIMIT 2;"); strings.Join(cells, ",") != "1,2" {
		t.Errorf("the ANN search's rows are %q; want 1,2", cells)
	}
	refused("ALTER TABLE books FORCE;", "1846")
	refused("ALTER TABLE books FORCE, RENAME TO books2;", "1846")
	if cells := ok("SELECT TABLE_NAME FROM information_schema.TABLES WHERE TABLE_SCHEMA = 'vecdb' AND TABLE_NAME LIKE 'books%';"); strings.Join(cells, ",") != "books" {
		t.Errorf("after the refused rename, the tables are %q", cells)
	}
	ok("ALTER TABLE books ADD COLUMN note INT, RENAME TO books2;")
	if cells := ok("SELECT INDEX_NAME FROM information_schema.STATISTICS WHERE TABLE_SCHEMA = 'vecdb' AND TABLE_NAME = 'books2' AND INDEX_NAME = 'books_idx';"); strings.Join(cells, ",") != "books_idx" {
		t.Errorf("the renamed table's index: %q", cells)
	}
}
