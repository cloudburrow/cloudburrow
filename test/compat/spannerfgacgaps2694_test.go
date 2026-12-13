//go:build compat

package compat

import (
	"sort"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"google.golang.org/grpc/codes"
)

// fgacColumn is the first column of sql's rows as c, sorted and joined.
func fgacColumn(t *testing.T, f *spannerAdminFixture, c *spanner.Client, sql string) string {
	t.Helper()
	rows, err := fgacQuery(f.ctx, c, sql, nil)
	if err != nil {
		t.Errorf("%s: %v", sql, err)
		return ""
	}
	var out []string
	for _, r := range rows {
		out = append(out, strings.Join(r, "."))
	}
	sort.Strings(out)
	return strings.Join(out, ",")
}

// wantNotFound checks a DDL refusal is NOT_FOUND naming the object.
func wantNotFound(t *testing.T, what string, err error, object string) {
	t.Helper()
	if spanner.ErrCode(err) != codes.NotFound || !strings.Contains(err.Error(), object) {
		t.Errorf("%s = %v; want NOT_FOUND naming %s", what, err, object)
	}
}

// TestSpannerFGACGaps2694 (#2694): fine-grained access control's gaps
// after #2343 in a GoogleSQL database, as Google documents them (re-read
// 2026-12-13: information-schema "Row filtering", the GRANT and REVOKE
// notes of the data definition language, graph-with-views-how-to), through
// the official Go client with ClientConfig.DatabaseRole:
//   - a graph query (GRAPH and GRAPH_TABLE) as a role reads its element
//     tables' columns with their privileges: the properties a role holds
//     SELECT on are read, another is refused naming the table; a graph on a
//     definer's rights view needs SELECT on the view alone;
//   - INFORMATION_SCHEMA's TABLES, COLUMNS, INDEXES, CHANGE_STREAMS and
//     PROPERTY_GRAPHS list only what the role's privileges reach, every row
//     for a spanner_info_reader member and for IAM;
//   - ROLE_COLUMN_GRANTS lists the privileges a column inherits from its
//     table;
//   - GRANT ... ON ALL TABLES IN SCHEMA is one-time: a table created after
//     it is not covered;
//   - a GRANT on a change stream, sequence, read function or schema the
//     database lacks is refused NOT_FOUND;
//   - GetDatabaseDdl prints the privileges as they stand (no REVOKE).
//
// covers: google.spanner.v1.Spanner/ExecuteStreamingSql, google.spanner.admin.database.v1.DatabaseAdmin/GetDatabaseDdl, google.spanner.admin.database.v1.DatabaseAdmin/UpdateDatabaseDdl
func TestSpannerFGACGaps2694(t *testing.T) {
	f := newSpannerAdmin(t, "cb-fgac2694", "fgac2694") // skips without CLOUDBURROW_TEST_SPANNER
	ctx := f.ctx
	db := f.database
	// Spanner Graph needs the Enterprise edition or higher
	spannerEnterprisePlus(t, ctx, f.inst, f.instance)
	if err := pgDDL2343(f, db,
		"CREATE TABLE Employees (Id INT64 NOT NULL, Name STRING(MAX), Salary INT64) PRIMARY KEY (Id)",
		"CREATE TABLE Secret (Id INT64 NOT NULL, V STRING(MAX)) PRIMARY KEY (Id)",
		"CREATE INDEX EmpByName ON Employees (Name)",
		"CREATE INDEX EmpBySalary ON Employees (Salary)",
		"CREATE VIEW EngView SQL SECURITY DEFINER AS SELECT Employees.Id, Employees.Name FROM Employees WHERE Employees.Salary > 100",
		"CREATE CHANGE STREAM EmpStream FOR Employees",
		"CREATE CHANGE STREAM SecretStream FOR Secret",
		"CREATE PROPERTY GRAPH Org NODE TABLES (Employees KEY (Id) LABEL Person PROPERTIES (Id, Name, Salary))",
		"CREATE PROPERTY GRAPH Eng NODE TABLES (EngView KEY (Id) LABEL Engineer PROPERTIES (Id, Name))",
		"CREATE SCHEMA sch",
		"CREATE TABLE sch.T1 (Id INT64 NOT NULL) PRIMARY KEY (Id)",
		"CREATE ROLE rep", "CREATE ROLE nobody", "CREATE ROLE eng", "CREATE ROLE auditor", "CREATE ROLE mgr", "CREATE ROLE bulk",
		"GRANT SELECT(Id, Name) ON TABLE Employees TO ROLE rep",
		"GRANT SELECT ON CHANGE STREAM EmpStream TO ROLE rep",
		"GRANT EXECUTE ON TABLE FUNCTION READ_EmpStream TO ROLE rep",
		"GRANT SELECT ON VIEW EngView TO ROLE eng",
		"GRANT ROLE spanner_info_reader TO ROLE auditor",
		"GRANT SELECT, INSERT ON TABLE Secret TO ROLE mgr",
		"REVOKE INSERT ON TABLE Secret FROM ROLE mgr",
		"GRANT USAGE ON SCHEMA sch TO ROLE bulk",
		"GRANT SELECT ON ALL TABLES IN SCHEMA sch TO ROLE bulk",
		"CREATE TABLE sch.T2 (Id INT64 NOT NULL) PRIMARY KEY (Id)",
	); err != nil {
		t.Fatalf("the schema, roles and grants: %v", err)
	}
	owner := fgacClient(t, f, db, "")
	if _, err := owner.Apply(ctx, []*spanner.Mutation{
		spanner.InsertOrUpdate("Employees", []string{"Id", "Name", "Salary"}, []any{int64(1), "Ada", int64(9000)}),
		spanner.InsertOrUpdate("Employees", []string{"Id", "Name", "Salary"}, []any{int64(2), "Bob", int64(50)}),
		spanner.InsertOrUpdate("sch.T1", []string{"Id"}, []any{int64(1)}),
		spanner.InsertOrUpdate("sch.T2", []string{"Id"}, []any{int64(1)}),
	}); err != nil {
		t.Fatalf("writing rows as the owner: %v", err)
	}
	rep := fgacClient(t, f, db, "rep")
	nobody := fgacClient(t, f, db, "nobody")
	eng := fgacClient(t, f, db, "eng")
	auditor := fgacClient(t, f, db, "auditor")
	mgr := fgacClient(t, f, db, "mgr")
	bulk := fgacClient(t, f, db, "bulk")

	// Graph queries read their element tables with the role's privileges.
	if got := fgacColumn(t, f, rep, "GRAPH Org MATCH (p:Person) RETURN p.Name"); got != "Ada,Bob" {
		t.Errorf("rep GRAPH Org RETURN p.Name = %q; want Ada,Bob", got)
	}
	if got := fgacColumn(t, f, rep, "SELECT gt.Name FROM GRAPH_TABLE(Org MATCH (p:Person) COLUMNS (p.Name)) AS gt"); got != "Ada,Bob" {
		t.Errorf("rep GRAPH_TABLE = %q; want Ada,Bob", got)
	}
	_, err := fgacQuery(ctx, rep, "GRAPH Org MATCH (p:Person) RETURN p.Salary", nil)
	wantPrivilegeDenied(t, "rep GRAPH Org RETURN p.Salary", err, "rep", "Employees")
	_, err = fgacQuery(ctx, nobody, "GRAPH Org MATCH (p:Person) RETURN p.Name", nil)
	wantPrivilegeDenied(t, "nobody GRAPH Org", err, "nobody", "Employees")
	if got := fgacColumn(t, f, eng, "GRAPH Eng MATCH (e:Engineer) RETURN e.Name"); got != "Ada" {
		t.Errorf("eng GRAPH Eng (a definer's rights view) = %q; want Ada", got)
	}

	// INFORMATION_SCHEMA's rows, filtered by the role's privileges.
	tables := "SELECT TABLE_SCHEMA || '.' || TABLE_NAME FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA NOT IN ('INFORMATION_SCHEMA', 'SPANNER_SYS')"
	if got := fgacColumn(t, f, rep, tables); got != ".Employees" {
		t.Errorf("INFORMATION_SCHEMA.TABLES as rep = %q; want .Employees", got)
	}
	if got := fgacColumn(t, f, auditor, tables); !strings.Contains(got, ".Secret") || !strings.Contains(got, "sch.T2") {
		t.Errorf("INFORMATION_SCHEMA.TABLES as a spanner_info_reader member = %q; want every table", got)
	}
	if got := fgacColumn(t, f, owner, tables); !strings.Contains(got, ".Secret") || !strings.Contains(got, ".EngView") {
		t.Errorf("INFORMATION_SCHEMA.TABLES with IAM = %q; want every table and view", got)
	}
	if got := fgacColumn(t, f, rep, "SELECT c.COLUMN_NAME FROM INFORMATION_SCHEMA.COLUMNS AS c WHERE c.TABLE_NAME = 'Employees'"); got != "Id,Name" {
		t.Errorf("INFORMATION_SCHEMA.COLUMNS of Employees as rep = %q; want Id,Name", got)
	}
	if got := fgacColumn(t, f, rep, "SELECT INDEX_NAME FROM INFORMATION_SCHEMA.INDEXES WHERE TABLE_NAME = 'Employees'"); got != "EmpByName,PRIMARY_KEY" {
		t.Errorf("INFORMATION_SCHEMA.INDEXES of Employees as rep = %q; want EmpByName,PRIMARY_KEY (not EmpBySalary)", got)
	}
	if got := fgacColumn(t, f, rep, "SELECT CHANGE_STREAM_NAME FROM INFORMATION_SCHEMA.CHANGE_STREAMS"); got != "EmpStream" {
		t.Errorf("INFORMATION_SCHEMA.CHANGE_STREAMS as rep = %q; want EmpStream", got)
	}
	if got := fgacColumn(t, f, rep, "SELECT PROPERTY_GRAPH_NAME FROM INFORMATION_SCHEMA.PROPERTY_GRAPHS"); got != "Org" {
		t.Errorf("INFORMATION_SCHEMA.PROPERTY_GRAPHS as rep = %q; want Org (it sees every table of Org, not EngView)", got)
	}
	if got := fgacColumn(t, f, nobody, tables); got != "" {
		t.Errorf("INFORMATION_SCHEMA.TABLES as a role with no privilege = %q; want none", got)
	}

	// ROLE_COLUMN_GRANTS: the privileges a column inherits from its table.
	if got := fgacColumn(t, f, owner, "SELECT COLUMN_NAME || ':' || PRIVILEGE_TYPE FROM INFORMATION_SCHEMA.ROLE_COLUMN_GRANTS WHERE GRANTEE = 'mgr'"); got != "Id:SELECT,V:SELECT" {
		t.Errorf("ROLE_COLUMN_GRANTS for mgr = %q; want Id:SELECT,V:SELECT (inherited from SELECT on Secret)", got)
	}
	if got := fgacColumn(t, f, mgr, "SELECT V FROM Secret"); got != "" {
		t.Errorf("mgr reading Secret = %q", got)
	}

	// ON ALL TABLES IN SCHEMA is one-time.
	if got := fgacColumn(t, f, bulk, "SELECT Id FROM sch.T1"); got != "1" {
		t.Errorf("bulk reading sch.T1 (granted through ALL TABLES IN SCHEMA) = %q", got)
	}
	_, err = fgacQuery(ctx, bulk, "SELECT Id FROM sch.T2", nil)
	wantPrivilegeDenied(t, "bulk reading sch.T2 (created after the grant)", err, "bulk", "T2")

	// Each object a GRANT names exists.
	wantNotFound(t, "GRANT on a missing change stream", pgDDL2343(f, db, "GRANT SELECT ON CHANGE STREAM NoStream TO ROLE rep"), "NoStream")
	wantNotFound(t, "GRANT on a missing read function", pgDDL2343(f, db, "GRANT EXECUTE ON TABLE FUNCTION READ_NoStream TO ROLE rep"), "READ_NoStream")
	wantNotFound(t, "GRANT on a missing sequence", pgDDL2343(f, db, "GRANT SELECT ON SEQUENCE NoSeq TO ROLE rep"), "NoSeq")
	wantNotFound(t, "GRANT USAGE on a missing schema", pgDDL2343(f, db, "GRANT USAGE ON SCHEMA nosch TO ROLE rep"), "nosch")

	// GetDatabaseDdl: the privileges as they stand.
	ddl, err := f.db.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: db})
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(ddl.GetStatements(), "\n")
	for _, want := range []string{"CREATE ROLE mgr", "GRANT SELECT ON TABLE Secret TO ROLE mgr", "GRANT SELECT ON TABLE sch.T1 TO ROLE bulk",
		"GRANT SELECT ON VIEW EngView TO ROLE eng", "GRANT ROLE spanner_info_reader TO ROLE auditor"} {
		if !strings.Contains(all, want) {
			t.Errorf("GetDatabaseDdl lacks %q:\n%s", want, all)
		}
	}
	if strings.Contains(all, "REVOKE") || strings.Contains(all, "ALL TABLES IN SCHEMA") {
		t.Errorf("GetDatabaseDdl prints a REVOKE or an ALL ... IN SCHEMA, not the privileges as they stand:\n%s", all)
	}
}

// TestSpannerPostgreSQLFGACGaps2694 (#2694): the same in a PostgreSQL-dialect
// database (no property graphs there): information_schema's tables and
// columns row-filtered, role_column_grants with inherited privileges, ON ALL
// TABLES IN SCHEMA one-time, a missing change stream or function refused.
//
// covers: google.spanner.v1.Spanner/ExecuteStreamingSql
func TestSpannerPostgreSQLFGACGaps2694(t *testing.T) {
	f := newSpannerAdmin(t, "cb-pgfgac2694", "pgfgac2694gsql")
	ctx := f.ctx
	db := spannerPGDatabase(t, f, "pgfgac2694")
	if err := pgDDL2343(f, db,
		"CREATE TABLE employees (id bigint PRIMARY KEY, name varchar, salary bigint)",
		"CREATE TABLE secret (id bigint PRIMARY KEY, v varchar)",
		"CREATE SCHEMA sales",
		"CREATE TABLE sales.t1 (id bigint PRIMARY KEY)",
		"CREATE ROLE rep", "CREATE ROLE mgr", "CREATE ROLE bulk",
		"GRANT SELECT(id, name) ON TABLE employees TO rep",
		"GRANT SELECT ON TABLE secret TO mgr",
		"GRANT USAGE ON SCHEMA sales TO bulk",
		"GRANT SELECT ON ALL TABLES IN SCHEMA sales TO bulk",
		"CREATE TABLE sales.t2 (id bigint PRIMARY KEY)",
	); err != nil {
		t.Fatalf("the schema, roles and grants: %v", err)
	}
	owner := fgacClient(t, f, db, "")
	rep := fgacClient(t, f, db, "rep")
	bulk := fgacClient(t, f, db, "bulk")
	tables := "SELECT table_schema || '.' || table_name FROM information_schema.tables WHERE table_schema NOT IN ('information_schema', 'spanner_sys', 'pg_catalog')"
	if got := fgacColumn(t, f, rep, tables); got != "public.employees" {
		t.Errorf("information_schema.tables as rep = %q; want public.employees", got)
	}
	if got := fgacColumn(t, f, owner, tables); !strings.Contains(got, "public.secret") {
		t.Errorf("information_schema.tables with IAM = %q; want every table", got)
	}
	if got := fgacColumn(t, f, rep, "SELECT column_name FROM information_schema.columns WHERE table_name = 'employees'"); got != "id,name" {
		t.Errorf("information_schema.columns as rep = %q; want id,name", got)
	}
	if got := fgacColumn(t, f, owner, "SELECT column_name || ':' || privilege_type FROM information_schema.role_column_grants WHERE grantee = 'mgr'"); got != "id:SELECT,v:SELECT" {
		t.Errorf("role_column_grants for mgr = %q; want id:SELECT,v:SELECT", got)
	}
	if got := fgacColumn(t, f, bulk, "SELECT count(*) FROM sales.t1"); got != "0" {
		t.Errorf("bulk reading sales.t1 = %q", got)
	}
	_, err := fgacQuery(ctx, bulk, "SELECT id FROM sales.t2", nil)
	wantPrivilegeDenied(t, "bulk reading sales.t2 (created after the grant)", err, "bulk", "t2")
	wantNotFound(t, "GRANT on a missing change stream", pgDDL2343(f, db, "GRANT SELECT ON CHANGE STREAM nostream TO rep"), "nostream")
	wantNotFound(t, "GRANT on a missing read function", pgDDL2343(f, db, "GRANT EXECUTE ON FUNCTION spanner.read_json_nostream TO rep"), "read_json_nostream")
	ddl, err := f.db.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: db})
	if err != nil {
		t.Fatal(err)
	}
	if all := strings.Join(ddl.GetStatements(), "\n"); !strings.Contains(all, "GRANT SELECT ON TABLE sales.t1 TO bulk") || strings.Contains(all, "ALL TABLES") {
		t.Errorf("GetDatabaseDdl: want the one-time grant as GRANT SELECT ON TABLE sales.t1 TO bulk:\n%s", all)
	}
}
