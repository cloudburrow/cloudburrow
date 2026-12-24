//go:build compat

package compat

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/cloudburrow/cloudburrow/internal/localclient"
	spannerdriver "github.com/googleapis/go-sql-spanner"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestSpannerRoleRules2343 (#2343): Google's documented rules for role
// statements, in both dialects, through the official Go admin client and
// Google's database/sql driver (go-sql-spanner). The emulator accepted
// every one of these statements (measured 2026-12-11); Google documents
// each rule (names: "Must start with an uppercase or lowercase letter",
// "Can contain a maximum of 128 characters", no two objects whose names
// differ only in capitalization; CREATE ROLE: public, spanner_ and pg_
// are reserved; up to 100 roles a database; DROP ROLE: "You can't drop
// system roles"; GRANT and REVOKE name existing roles, tables and
// columns, "each table must contain the named columns"). A PostgreSQL
// database's GetDatabaseDdl prints the privileges as they are, in the
// documented form: a REVOKE that took part of a GRANT leaves the GRANT of
// what is left, and no REVOKE.
//
// covers: google.spanner.admin.database.v1.DatabaseAdmin/UpdateDatabaseDdl
// covers: google.spanner.admin.database.v1.DatabaseAdmin/GetDatabaseDdl
func TestSpannerRoleRules2343(t *testing.T) {
	f := newSpannerAdmin(t, "cb-rolerules", "rolerulesgsql")
	pgdb := spannerPGDatabase(t, f, "pgrolerules")
	if err := pgDDL2343(f, pgdb,
		"CREATE TABLE employees (id bigint PRIMARY KEY, name varchar, level bigint, location varchar)",
		"CREATE TABLE contractors (id bigint PRIMARY KEY, name varchar)",
		`CREATE TABLE "Singers" (singerid bigint PRIMARY KEY)`,
		"CREATE ROLE hr_analyst", "CREATE ROLE hr_manager"); err != nil {
		t.Fatalf("schema: %v", err)
	}
	gsqldb := f.database // GoogleSQL, with the table Items
	if err := pgDDL2343(f, gsqldb, "CREATE TABLE Singers (SingerId INT64, Name STRING(MAX)) PRIMARY KEY (SingerId)", "CREATE ROLE analyst"); err != nil {
		t.Fatalf("schema (GoogleSQL): %v", err)
	}

	// the emulator's own code for a name already in the schema
	dupTable := pgDDL2343(f, pgdb, "CREATE TABLE contractors (id bigint PRIMARY KEY)")
	t.Logf("a second CREATE TABLE contractors = %v", dupTable)

	refused := []struct {
		db, stmt string
		code     codes.Code
		msg      string
	}{
		{pgdb, `CREATE ROLE "has-hyphen"`, codes.InvalidArgument, "Invalid role name: \"has-hyphen\""},
		{pgdb, "CREATE ROLE _leading", codes.InvalidArgument, "Invalid role name: _leading"},
		{pgdb, "CREATE ROLE a" + strings.Repeat("b", 128), codes.InvalidArgument, "Invalid role name"},
		{pgdb, "CREATE ROLE public", codes.InvalidArgument, `role name "public" is reserved`},
		{pgdb, "CREATE ROLE pg_reader", codes.FailedPrecondition, "'pg_' is not supported as a prefix"},
		{pgdb, "CREATE ROLE HR_Analyst", status.Code(dupTable), "Duplicate name in schema: hr_analyst."},
		{pgdb, `CREATE ROLE "HR_Analyst"`, status.Code(dupTable), "Duplicate name in schema: HR_Analyst."},
		{pgdb, "DROP ROLE nosuch", codes.NotFound, "Role not found: nosuch."},
		{pgdb, "DROP ROLE spanner_info_reader", codes.FailedPrecondition, "System role spanner_info_reader can't be dropped."},
		{pgdb, "DROP ROLE public", codes.FailedPrecondition, "System role public can't be dropped."},
		{pgdb, "GRANT SELECT ON TABLE employees TO nosuch", codes.NotFound, "Role not found: nosuch."},
		{pgdb, "GRANT nosuch TO hr_manager", codes.NotFound, "Role not found: nosuch."},
		{pgdb, "REVOKE SELECT ON TABLE employees FROM nosuch", codes.NotFound, "Role not found: nosuch."},
		{pgdb, "GRANT SELECT ON TABLE nosuch TO hr_analyst", codes.NotFound, "Table not found: nosuch"},
		{pgdb, "GRANT SELECT ON TABLE singers TO hr_analyst", codes.NotFound, "Table not found: singers"},
		{pgdb, "GRANT SELECT(salary) ON TABLE employees TO hr_analyst", codes.NotFound, "Column not found in table employees: salary"},
		{pgdb, "GRANT SELECT(level) ON TABLE employees, contractors TO hr_analyst", codes.NotFound, "Column not found in table contractors: level"},
		{gsqldb, "CREATE ROLE PUBLIC", codes.InvalidArgument, `role name "public" is reserved`},
		{gsqldb, "CREATE ROLE spanner_reader", codes.FailedPrecondition, "'spanner_' is not supported as a prefix"},
		{gsqldb, "CREATE ROLE Analyst", status.Code(dupTable), "Duplicate name in schema: Analyst."},
		{gsqldb, "CREATE ROLE `has-hyphen`", codes.InvalidArgument, "Invalid role name"},
		{gsqldb, "DROP ROLE spanner_sys_reader", codes.FailedPrecondition, "System role spanner_sys_reader can't be dropped."},
		{gsqldb, "DROP ROLE nosuch", codes.NotFound, "Role not found: nosuch."},
		{gsqldb, "GRANT SELECT ON TABLE Singers TO ROLE nosuch", codes.NotFound, "Role not found: nosuch."},
		{gsqldb, "GRANT SELECT ON TABLE singers TO ROLE analyst", codes.NotFound, "Table not found: singers"},
		{gsqldb, "GRANT SELECT(Salary) ON TABLE Singers TO ROLE analyst", codes.NotFound, "Column not found in table Singers: Salary"},
	}
	for _, c := range refused {
		err := pgDDL2343(f, c.db, c.stmt)
		if status.Code(err) != c.code || !strings.Contains(status.Convert(err).Message(), c.msg) {
			t.Errorf("%s = %v; want %v containing %q", c.stmt, err, c.code, c.msg)
		}
	}
	if status.Code(dupTable) == codes.OK {
		t.Errorf("a second CREATE TABLE contractors was accepted")
	}

	// the 100-role limit: 98 more make 100 (the system roles don't count)
	var more []string
	for i := range 98 {
		more = append(more, fmt.Sprintf("CREATE ROLE r%02d", i))
	}
	if err := pgDDL2343(f, pgdb, more...); err != nil {
		t.Fatalf("CREATE ROLE up to 100 roles: %v", err)
	}
	if err := pgDDL2343(f, pgdb, "CREATE ROLE one_too_many"); status.Code(err) != codes.FailedPrecondition || !strings.Contains(err.Error(), "too many roles (limit 100)") {
		t.Errorf("the 101st CREATE ROLE = %v; want FailedPrecondition, too many roles (limit 100)", err)
	}
	var drops []string
	for i := range 98 {
		drops = append(drops, fmt.Sprintf("DROP ROLE r%02d", i))
	}
	if err := pgDDL2343(f, pgdb, drops...); err != nil {
		t.Fatalf("DROP ROLE of the 98: %v", err)
	}

	// what is accepted: Google's documented PostgreSQL statements, a role
	// made and granted in one batch, a table made and granted in one batch,
	// a quoted table in the case it was made with
	if err := pgDDL2343(f, pgdb,
		"GRANT SELECT, INSERT, UPDATE ON TABLE employees, contractors TO hr_analyst",
		"GRANT SELECT(name, level, location), UPDATE(location) ON TABLE employees TO hr_manager",
		`GRANT SELECT ON TABLE "Singers" TO hr_manager`,
		"GRANT hr_analyst, spanner_info_reader TO hr_manager",
		"CREATE ROLE auditor", "CREATE TABLE audits (id bigint PRIMARY KEY, note varchar)", "GRANT SELECT(note) ON audits TO auditor"); err != nil {
		t.Fatalf("Google's PostgreSQL GRANT statements: %v", err)
	}

	// Google's database/sql driver runs DDL through UpdateDatabaseDdl: a
	// REVOKE of part of a GRANT, and a refusal through the driver
	parts := strings.Split(pgdb, "/")
	c, err := localclient.SpannerSQL(spannerdriver.ConnectorConfig{Host: f.addr, Project: parts[1], Instance: parts[3], Database: parts[5],
		Params: map[string]string{"use_plain_text": "true"}, Configurator: spannerSQLInstanceCreds3413})
	if err != nil {
		t.Fatalf("localclient.SpannerSQL: %v", err)
	}
	sqldb := sql.OpenDB(c)
	defer sqldb.Close()
	if _, err := sqldb.ExecContext(f.ctx, "REVOKE INSERT, UPDATE ON TABLE contractors FROM hr_analyst"); err != nil {
		t.Fatalf("REVOKE through database/sql: %v", err)
	}
	if _, err := sqldb.ExecContext(f.ctx, "REVOKE SELECT(level) ON TABLE employees FROM hr_manager"); err != nil {
		t.Fatalf("column REVOKE through database/sql: %v", err)
	}
	if _, err := sqldb.ExecContext(f.ctx, "DROP ROLE nosuch"); status.Code(err) != codes.NotFound {
		t.Errorf("DROP ROLE nosuch through database/sql = %v; want NotFound", err)
	}

	got, err := f.db.GetDatabaseDdl(f.ctx, &databasepb.GetDatabaseDdlRequest{Database: pgdb})
	if err != nil {
		t.Fatal(err)
	}
	var roleDDL []string
	for _, st := range got.GetStatements() {
		if strings.HasPrefix(st, "CREATE ROLE") || strings.HasPrefix(st, "GRANT") || strings.HasPrefix(st, "REVOKE") {
			roleDDL = append(roleDDL, st)
		}
	}
	want := []string{
		"CREATE ROLE hr_analyst",
		"CREATE ROLE hr_manager",
		"CREATE ROLE auditor",
		"GRANT SELECT, INSERT, UPDATE ON TABLE employees TO hr_analyst",
		"GRANT SELECT ON TABLE contractors TO hr_analyst",
		"GRANT SELECT(name, location), UPDATE(location) ON TABLE employees TO hr_manager",
		`GRANT SELECT ON TABLE "Singers" TO hr_manager`,
		"GRANT hr_analyst, spanner_info_reader TO hr_manager",
		"GRANT SELECT(note) ON TABLE audits TO auditor",
	}
	if strings.Join(roleDDL, "\n") != strings.Join(want, "\n") {
		t.Errorf("GetDatabaseDdl's role statements:\n%s\nwant:\n%s", strings.Join(roleDDL, "\n"), strings.Join(want, "\n"))
	}
}
