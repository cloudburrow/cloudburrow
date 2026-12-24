//go:build compat

package compat

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/iam/apiv1/iampb"
	"cloud.google.com/go/spanner"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/cloudburrow/cloudburrow/internal/localclient"
	spannerdriver "github.com/googleapis/go-sql-spanner"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// spannerSQLInstanceCreds3413 is a database/sql connector's Configurator
// that makes its client present the instance's token (#3413).
func spannerSQLInstanceCreds3413(_ *spanner.ClientConfig, opts *[]option.ClientOption) {
	*opts = append(*opts, instanceGRPC())
}

// fgacClient is a Go client on db whose sessions carry role ("" for none).
func fgacClient(t *testing.T, f *spannerAdminFixture, db, role string) *spanner.Client {
	t.Helper()
	c, err := localclient.SpannerWithConfig(f.ctx, db, spanner.ClientConfig{DatabaseRole: role,
		SessionPoolConfig: spanner.DefaultSessionPoolConfig, DisableNativeMetrics: true}, spannerOpts(f.addr)...)
	if err != nil {
		t.Fatalf("a client as %q: %v", role, err)
	}
	t.Cleanup(c.Close)
	return c
}

// fgacQuery runs sql (params p1, p2... or @names) in a single-use read-only
// transaction and returns its rows, each column as a string.
func fgacQuery(ctx context.Context, c *spanner.Client, sql string, params map[string]any) ([][]string, error) {
	qctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var out [][]string
	err := c.Single().Query(qctx, spanner.Statement{SQL: sql, Params: params}).Do(func(r *spanner.Row) error {
		var row []string
		for i := 0; i < r.Size(); i++ {
			var v spanner.GenericColumnValue
			if err := r.Column(i, &v); err != nil {
				return err
			}
			switch x := v.Value.GetKind().(type) {
			case *structpb.Value_StringValue:
				row = append(row, x.StringValue)
			case *structpb.Value_NullValue:
				row = append(row, "NULL")
			default:
				row = append(row, v.Value.String())
			}
		}
		out = append(out, row)
		return nil
	})
	return out, err
}

// wantPrivilegeDenied checks err is PERMISSION_DENIED naming the role and
// the object.
func wantPrivilegeDenied(t *testing.T, what string, err error, role, object string) {
	t.Helper()
	st := status.Convert(spanner.ToSpannerError(err))
	if err == nil || spanner.ErrCode(err) != codes.PermissionDenied || !strings.Contains(st.Message(), "Role "+role) ||
		!strings.Contains(st.Message(), object) {
		t.Errorf("%s = %v; want PERMISSION_DENIED naming the role %s and %s", what, err, role, object)
	}
}

// TestSpannerFineGrainedAccessControl (#2343): a GoogleSQL database's
// roles enforced on what their sessions read and write, as Google's
// fine-grained access control pages describe it (About, Configure, Access
// a database, privileges, system roles; re-read 2026-12-02), through the
// official Go client with ClientConfig.DatabaseRole (the session's
// creator_role): a column-level SELECT lets a role read those columns
// (COUNT(*) too) and refuses another; a role inherits its member roles'
// privileges and public's; DML needs INSERT, UPDATE on the columns it sets
// and SELECT on those it reads, DELETE; mutations, Read, ExecuteBatchDml
// and PartitionQuery are checked the same; an invoker's rights view needs
// its tables' privileges, a definer's rights view only SELECT on itself;
// a change stream's read function needs EXECUTE and SELECT on the stream;
// GET_NEXT_SEQUENCE_VALUE needs UPDATE on the sequence; SPANNER_SYS needs
// spanner_sys_reader; INFORMATION_SCHEMA's role views are row-filtered for
// a role that is not a member of spanner_info_reader; a REVOKE takes a
// column back; a session as a role the database lacks is refused.
//
// covers: google.spanner.v1.Spanner/BatchCreateSessions, google.spanner.v1.Spanner/ExecuteStreamingSql, google.spanner.v1.Spanner/StreamingRead, google.spanner.v1.Spanner/Commit, google.spanner.v1.Spanner/ExecuteBatchDml, google.spanner.v1.Spanner/PartitionQuery
// covers: google.spanner.admin.database.v1.DatabaseAdmin/ListDatabaseRoles
func TestSpannerFineGrainedAccessControl(t *testing.T) {
	f := newSpannerAdmin(t, "cb-fgac", "fgacitems") // skips without CLOUDBURROW_TEST_SPANNER
	ctx := f.ctx
	db := f.database
	if err := pgDDL2343(f, db,
		"CREATE TABLE Employees (Id INT64 NOT NULL, Name STRING(MAX), Salary INT64) PRIMARY KEY (Id)",
		"CREATE VIEW EmpInvoker SQL SECURITY INVOKER AS SELECT Employees.Id, Employees.Name FROM Employees",
		"CREATE VIEW EmpDefiner SQL SECURITY DEFINER AS SELECT Employees.Id, Employees.Salary FROM Employees",
		"CREATE CHANGE STREAM EmpStream FOR Employees",
		"CREATE SEQUENCE Seq OPTIONS (sequence_kind = 'bit_reversed_positive')",
		"CREATE ROLE hr_rep", "CREATE ROLE hr_manager", "CREATE ROLE viewer", "CREATE ROLE streamer", "CREATE ROLE auditor",
		"GRANT SELECT(Id, Name) ON TABLE Employees TO ROLE hr_rep",
		"GRANT ROLE hr_rep TO ROLE hr_manager",
		"GRANT INSERT, UPDATE(Salary), DELETE ON TABLE Employees TO ROLE hr_manager",
		"GRANT UPDATE ON SEQUENCE Seq TO ROLE hr_manager",
		"GRANT SELECT ON VIEW EmpInvoker, EmpDefiner TO ROLE viewer",
		"GRANT SELECT ON VIEW EmpInvoker TO ROLE hr_rep",
		"GRANT SELECT ON TABLE Items TO ROLE public",
		"GRANT SELECT ON CHANGE STREAM EmpStream TO ROLE streamer",
		"GRANT EXECUTE ON TABLE FUNCTION READ_EmpStream TO ROLE streamer",
		"GRANT ROLE spanner_sys_reader, spanner_info_reader TO ROLE auditor",
	); err != nil {
		t.Fatalf("the schema, roles and grants: %v", err)
	}
	streamFrom := time.Now()
	owner := fgacClient(t, f, db, "")
	if _, err := owner.Apply(ctx, []*spanner.Mutation{
		spanner.InsertOrUpdate("Employees", []string{"Id", "Name", "Salary"}, []any{int64(1), "Ada", int64(9000)}),
		spanner.InsertOrUpdate("Items", []string{"Id", "Name"}, []any{int64(1), "desk"}),
	}); err != nil {
		t.Fatalf("writing rows as the owner: %v", err)
	}
	rep := fgacClient(t, f, db, "hr_rep")
	mgr := fgacClient(t, f, db, "hr_manager")
	viewer := fgacClient(t, f, db, "viewer")

	// Column-level SELECT.
	if rows, err := fgacQuery(ctx, rep, "SELECT Id, Name FROM Employees", nil); err != nil || len(rows) != 1 || rows[0][1] != "Ada" {
		t.Errorf("hr_rep reading Id, Name = %v, %v", rows, err)
	}
	if rows, err := fgacQuery(ctx, rep, "SELECT COUNT(*) FROM Employees", nil); err != nil || len(rows) != 1 || rows[0][0] != "1" {
		t.Errorf("hr_rep COUNT(*) = %v, %v", rows, err)
	}
	_, err := fgacQuery(ctx, rep, "SELECT Salary FROM Employees", nil)
	wantPrivilegeDenied(t, "hr_rep reading Salary", err, "hr_rep", "Employees")
	_, err = fgacQuery(ctx, rep, "SELECT Name FROM Employees WHERE Salary > 0", nil)
	wantPrivilegeDenied(t, "hr_rep filtering on Salary", err, "hr_rep", "Employees")
	// public's privileges are every role's.
	if rows, err := fgacQuery(ctx, rep, "SELECT Name FROM Items", nil); err != nil || len(rows) != 1 {
		t.Errorf("hr_rep reading Items (granted to public) = %v, %v", rows, err)
	}
	// Inheritance: hr_manager is a member of hr_rep.
	if rows, err := fgacQuery(ctx, mgr, "SELECT Name FROM Employees", nil); err != nil || len(rows) != 1 {
		t.Errorf("hr_manager reading Name (hr_rep's) = %v, %v", rows, err)
	}
	_, err = fgacQuery(ctx, mgr, "SELECT Salary FROM Employees", nil)
	wantPrivilegeDenied(t, "hr_manager reading Salary (UPDATE only)", err, "hr_manager", "Employees")

	// DML.
	dml := func(c *spanner.Client, sql string) error {
		_, err := c.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
			_, err := tx.Update(ctx, spanner.Statement{SQL: sql})
			return err
		})
		return err
	}
	if err := dml(mgr, "UPDATE Employees SET Salary = 9500 WHERE Id = 1"); err != nil {
		t.Errorf("hr_manager UPDATE of Salary WHERE Id: %v", err)
	}
	wantPrivilegeDenied(t, "hr_manager UPDATE of Name", dml(mgr, "UPDATE Employees SET Name = 'Bo' WHERE Id = 1"), "hr_manager", "Employees")
	wantPrivilegeDenied(t, "hr_manager UPDATE reading Salary", dml(mgr, "UPDATE Employees SET Salary = Salary + 1 WHERE Id = 1"), "hr_manager", "Employees")
	wantPrivilegeDenied(t, "hr_rep INSERT", dml(rep, "INSERT INTO Employees (Id, Name) VALUES (2, 'Cy')"), "hr_rep", "Employees")
	if err := dml(mgr, "INSERT INTO Employees (Id, Name, Salary) VALUES (2, 'Cy', 1)"); err != nil {
		t.Errorf("hr_manager INSERT: %v", err)
	}
	if err := dml(mgr, "DELETE FROM Employees WHERE Id = 2"); err != nil {
		t.Errorf("hr_manager DELETE: %v", err)
	}
	wantPrivilegeDenied(t, "hr_rep DELETE", dml(rep, "DELETE FROM Employees WHERE Id = 1"), "hr_rep", "Employees")
	if rows, err := fgacQuery(ctx, owner, "SELECT Salary FROM Employees WHERE Id = 1", nil); err != nil || len(rows) != 1 || rows[0][0] != "9500" {
		t.Errorf("after the refused statements, Salary = %v, %v; want 9500 (the refused ones changed nothing)", rows, err)
	}

	// Mutations.
	_, err = rep.Apply(ctx, []*spanner.Mutation{spanner.Insert("Employees", []string{"Id", "Name"}, []any{int64(3), "Di"})})
	wantPrivilegeDenied(t, "hr_rep Insert mutation", err, "hr_rep", "Employees")
	if _, err := mgr.Apply(ctx, []*spanner.Mutation{spanner.Update("Employees", []string{"Id", "Salary"}, []any{int64(1), int64(9600)})}); err != nil {
		t.Errorf("hr_manager Update mutation of Salary: %v", err)
	}
	_, err = mgr.Apply(ctx, []*spanner.Mutation{spanner.Update("Employees", []string{"Id", "Name"}, []any{int64(1), "Bo"})})
	wantPrivilegeDenied(t, "hr_manager Update mutation of Name", err, "hr_manager", "Employees")
	if _, err := mgr.Apply(ctx, []*spanner.Mutation{spanner.Delete("Employees", spanner.Key{int64(99)})}); err != nil {
		t.Errorf("hr_manager Delete mutation: %v", err)
	}

	// Read.
	if row, err := rep.Single().ReadRow(ctx, "Employees", spanner.Key{int64(1)}, []string{"Id", "Name"}); err != nil || row == nil {
		t.Errorf("hr_rep ReadRow Id, Name = %v", err)
	}
	_, err = rep.Single().ReadRow(ctx, "Employees", spanner.Key{int64(1)}, []string{"Salary"})
	wantPrivilegeDenied(t, "hr_rep ReadRow Salary", err, "hr_rep", "Employees")

	// ExecuteBatchDml: the refused statement stops the batch.
	_, err = mgr.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		_, err := tx.BatchUpdate(ctx, []spanner.Statement{{SQL: "UPDATE Employees SET Salary = 1 WHERE Id = 1"},
			{SQL: "UPDATE Employees SET Name = 'X' WHERE Id = 1"}})
		return err
	})
	wantPrivilegeDenied(t, "hr_manager BatchUpdate with an UPDATE of Name", err, "hr_manager", "Employees")

	// PartitionQuery.
	brt, err := rep.BatchReadOnlyTransaction(ctx, spanner.StrongRead())
	if err != nil {
		t.Fatalf("BatchReadOnlyTransaction: %v", err)
	}
	if _, err := brt.PartitionQuery(ctx, spanner.Statement{SQL: "SELECT Id, Name FROM Employees"}, spanner.PartitionOptions{}); err != nil {
		t.Errorf("hr_rep PartitionQuery of Id, Name: %v", err)
	}
	_, err = brt.PartitionQuery(ctx, spanner.Statement{SQL: "SELECT Salary FROM Employees"}, spanner.PartitionOptions{})
	wantPrivilegeDenied(t, "hr_rep PartitionQuery of Salary", err, "hr_rep", "Employees")
	brt.Close()

	// Views.
	if rows, err := fgacQuery(ctx, rep, "SELECT Name FROM EmpInvoker", nil); err != nil || len(rows) != 1 {
		t.Errorf("hr_rep reading the invoker's rights view (and its columns) = %v, %v", rows, err)
	}
	_, err = fgacQuery(ctx, viewer, "SELECT Name FROM EmpInvoker", nil)
	wantPrivilegeDenied(t, "viewer reading the invoker's rights view without the table's privileges", err, "viewer", "Employees")
	if rows, err := fgacQuery(ctx, viewer, "SELECT Salary FROM EmpDefiner", nil); err != nil || len(rows) != 1 {
		t.Errorf("viewer reading the definer's rights view = %v, %v", rows, err)
	}
	_, err = fgacQuery(ctx, rep, "SELECT Salary FROM EmpDefiner", nil)
	wantPrivilegeDenied(t, "hr_rep reading the definer's rights view", err, "hr_rep", "EmpDefiner")

	// The change stream's read function.
	time.Sleep(time.Second)
	readStream := "SELECT ChangeRecord FROM READ_EmpStream(start_timestamp => @s, end_timestamp => @e, partition_token => NULL, heartbeat_milliseconds => 10000)"
	streamParams := map[string]any{"s": streamFrom, "e": time.Now()}
	if _, err := fgacQuery(ctx, fgacClient(t, f, db, "streamer"), readStream, streamParams); err != nil {
		t.Errorf("streamer reading the change stream: %v", err)
	}
	_, err = fgacQuery(ctx, rep, readStream, streamParams)
	wantPrivilegeDenied(t, "hr_rep reading the change stream", err, "hr_rep", "READ_EmpStream")

	// The sequence: GET_NEXT_SEQUENCE_VALUE needs UPDATE.
	nextValue := func(c *spanner.Client) error {
		_, err := c.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
			return tx.Query(ctx, spanner.Statement{SQL: "SELECT GET_NEXT_SEQUENCE_VALUE(SEQUENCE Seq)"}).Do(func(*spanner.Row) error { return nil })
		})
		return err
	}
	if err := nextValue(mgr); err != nil {
		t.Errorf("hr_manager GET_NEXT_SEQUENCE_VALUE: %v", err)
	}
	wantPrivilegeDenied(t, "hr_rep GET_NEXT_SEQUENCE_VALUE", nextValue(rep), "hr_rep", "Seq")

	// System roles.
	auditor := fgacClient(t, f, db, "auditor")
	if _, err := fgacQuery(ctx, auditor, "SELECT VERSION FROM SPANNER_SYS.SUPPORTED_OPTIMIZER_VERSIONS", nil); err != nil {
		t.Errorf("a spanner_sys_reader member reading SPANNER_SYS: %v", err)
	}
	_, err = fgacQuery(ctx, rep, "SELECT VERSION FROM SPANNER_SYS.SUPPORTED_OPTIMIZER_VERSIONS", nil)
	wantPrivilegeDenied(t, "hr_rep reading SPANNER_SYS", err, "hr_rep", "SPANNER_SYS")
	roleNames := func(c *spanner.Client) string {
		t.Helper()
		rows, err := fgacQuery(ctx, c, "SELECT ROLE_NAME FROM INFORMATION_SCHEMA.ROLES ORDER BY ROLE_NAME", nil)
		if err != nil {
			t.Errorf("INFORMATION_SCHEMA.ROLES: %v", err)
		}
		var out []string
		for _, r := range rows {
			out = append(out, r[0])
		}
		return strings.Join(out, ",")
	}
	if got := roleNames(mgr); got != "hr_manager,hr_rep,public" {
		t.Errorf("INFORMATION_SCHEMA.ROLES as hr_manager = %s; want its own, inherited and public", got)
	}
	if got := roleNames(auditor); !strings.Contains(got, "streamer") || !strings.Contains(got, "spanner_sys_reader") {
		t.Errorf("INFORMATION_SCHEMA.ROLES as a spanner_info_reader member = %s; want every role", got)
	}
	if rows, err := fgacQuery(ctx, owner, "SELECT COLUMN_NAME, PRIVILEGE_TYPE, GRANTEE FROM INFORMATION_SCHEMA.COLUMN_PRIVILEGES WHERE TABLE_NAME = 'Employees' ORDER BY COLUMN_NAME, PRIVILEGE_TYPE",
		nil); err != nil || len(rows) != 3 || rows[2][0] != "Salary" || rows[2][1] != "UPDATE" || rows[2][2] != "hr_manager" {
		t.Errorf("INFORMATION_SCHEMA.COLUMN_PRIVILEGES of Employees = %v, %v", rows, err)
	}
	if rows, err := fgacQuery(ctx, owner, "SELECT ROLE_NAME, GRANTEE FROM INFORMATION_SCHEMA.ROLE_GRANTEES WHERE GRANTEE = 'hr_manager'", nil); err != nil ||
		len(rows) != 1 || rows[0][0] != "hr_rep" {
		t.Errorf("INFORMATION_SCHEMA.ROLE_GRANTEES of hr_manager = %v, %v", rows, err)
	}

	// databaseRoles.list names the system roles too.
	listed := map[string]bool{}
	it := f.db.ListDatabaseRoles(ctx, &databasepb.ListDatabaseRolesRequest{Parent: db})
	for {
		r, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			t.Fatalf("ListDatabaseRoles: %v", err)
		}
		listed[strings.TrimPrefix(r.GetName(), db+"/databaseRoles/")] = true
	}
	for _, r := range []string{"hr_rep", "hr_manager", "viewer", "streamer", "auditor", "public", "spanner_info_reader", "spanner_sys_reader"} {
		if !listed[r] {
			t.Errorf("ListDatabaseRoles lacks %s: %v", r, listed)
		}
	}

	// REVOKE of one column keeps the other.
	if err := pgDDL2343(f, db, "REVOKE SELECT(Name) ON TABLE Employees FROM ROLE hr_rep"); err != nil {
		t.Fatalf("REVOKE SELECT(Name): %v", err)
	}
	_, err = fgacQuery(ctx, rep, "SELECT Name FROM Employees", nil)
	wantPrivilegeDenied(t, "hr_rep reading Name after its REVOKE", err, "hr_rep", "Employees")
	if _, err := fgacQuery(ctx, rep, "SELECT Id FROM Employees", nil); err != nil {
		t.Errorf("hr_rep reading Id after the REVOKE of Name: %v", err)
	}

	// A role the database lacks.
	c, err := localclient.SpannerWithConfig(ctx, db, spanner.ClientConfig{DatabaseRole: "nobody", DisableNativeMetrics: true,
		SessionPoolConfig: spanner.SessionPoolConfig{MinOpened: 0}}, spannerOpts(f.addr)...)
	if err == nil {
		_, err = fgacQuery(ctx, c, "SELECT 1", nil)
		c.Close()
	}
	if spanner.ErrCode(err) != codes.NotFound {
		t.Errorf("a session as a role the database lacks = %v; want NOT_FOUND", err)
	}
}

// TestSpannerPostgreSQLFineGrainedAccessControl (#2343): the same
// enforcement in a PostgreSQL-dialect database, through the official Go
// client and Google's database/sql driver (go-sql-spanner, its
// database_role connection property): a column grant, inheritance, a
// named schema's USAGE, the change stream's spanner.read_json_ function,
// nextval needing UPDATE on the sequence, and information_schema's
// enabled_roles row-filtered.
//
// covers: google.spanner.v1.Spanner/ExecuteStreamingSql, google.spanner.v1.Spanner/ExecuteSql
func TestSpannerPostgreSQLFineGrainedAccessControl(t *testing.T) {
	f := newSpannerAdmin(t, "cb-pgfgac", "pgfgacgsql")
	ctx := f.ctx
	db := spannerPGDatabase(t, f, "pgfgac")
	if err := pgDDL2343(f, db,
		"CREATE TABLE employees (id bigint PRIMARY KEY, name varchar, salary bigint)",
		"CREATE SCHEMA sales",
		"CREATE TABLE sales.orders (id bigint PRIMARY KEY, total bigint)",
		"CREATE CHANGE STREAM empstream FOR employees",
		"CREATE SEQUENCE seq BIT_REVERSED_POSITIVE",
		"CREATE ROLE hr_rep", "CREATE ROLE hr_manager", "CREATE ROLE seller", "CREATE ROLE streamer",
		"GRANT SELECT(id, name) ON TABLE employees TO hr_rep",
		"GRANT hr_rep TO hr_manager",
		"GRANT UPDATE(salary) ON TABLE employees TO hr_manager",
		"GRANT UPDATE ON SEQUENCE seq TO hr_manager",
		"GRANT SELECT ON TABLE sales.orders TO seller",
		"GRANT SELECT ON CHANGE STREAM empstream TO streamer",
		"GRANT EXECUTE ON FUNCTION spanner.read_json_empstream TO streamer",
	); err != nil {
		t.Fatalf("the schema, roles and grants: %v", err)
	}
	streamFrom := time.Now()
	owner := fgacClient(t, f, db, "")
	if _, err := owner.Apply(ctx, []*spanner.Mutation{
		spanner.InsertOrUpdate("employees", []string{"id", "name", "salary"}, []any{int64(1), "Ada", int64(9000)}),
		spanner.InsertOrUpdate("sales.orders", []string{"id", "total"}, []any{int64(1), int64(5)}),
	}); err != nil {
		t.Fatalf("writing rows as the owner: %v", err)
	}
	rep := fgacClient(t, f, db, "hr_rep")
	mgr := fgacClient(t, f, db, "hr_manager")
	if rows, err := fgacQuery(ctx, rep, "SELECT name FROM employees WHERE id = $1", map[string]any{"p1": int64(1)}); err != nil || len(rows) != 1 {
		t.Errorf("hr_rep reading name = %v, %v", rows, err)
	}
	_, err := fgacQuery(ctx, rep, "SELECT salary FROM employees", nil)
	wantPrivilegeDenied(t, "hr_rep reading salary", err, "hr_rep", "employees")
	if _, err := mgr.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
		_, err := tx.Update(ctx, spanner.Statement{SQL: "UPDATE employees SET salary = 1 WHERE id = 1"})
		return err
	}); err != nil {
		t.Errorf("hr_manager UPDATE of salary (WHERE id, inherited): %v", err)
	}
	_, err = fgacQuery(ctx, rep, "SELECT total FROM sales.orders", nil)
	wantPrivilegeDenied(t, "hr_rep reading a named schema's table", err, "hr_rep", "sales")
	_, err = fgacQuery(ctx, fgacClient(t, f, db, "seller"), "SELECT total FROM sales.orders", nil)
	wantPrivilegeDenied(t, "seller without USAGE on the schema", err, "seller", "sales")
	if err := pgDDL2343(f, db, "GRANT USAGE ON SCHEMA sales TO seller"); err != nil {
		t.Fatalf("GRANT USAGE: %v", err)
	}
	if rows, err := fgacQuery(ctx, fgacClient(t, f, db, "seller"), "SELECT total FROM sales.orders", nil); err != nil || len(rows) != 1 {
		t.Errorf("seller with USAGE reading sales.orders = %v, %v", rows, err)
	}

	time.Sleep(time.Second)
	readStream := "SELECT * FROM spanner.read_json_empstream($1, $2, NULL, 10000, NULL)"
	streamParams := map[string]any{"p1": streamFrom, "p2": time.Now()}
	if _, err := fgacQuery(ctx, fgacClient(t, f, db, "streamer"), readStream, streamParams); err != nil {
		t.Errorf("streamer reading the change stream: %v", err)
	}
	_, err = fgacQuery(ctx, rep, readStream, streamParams)
	wantPrivilegeDenied(t, "hr_rep reading the change stream", err, "hr_rep", "read_json_empstream")

	nextval := func(c *spanner.Client) error {
		_, err := c.ReadWriteTransaction(ctx, func(ctx context.Context, tx *spanner.ReadWriteTransaction) error {
			return tx.Query(ctx, spanner.Statement{SQL: "SELECT nextval('seq')"}).Do(func(*spanner.Row) error { return nil })
		})
		return err
	}
	if err := nextval(mgr); err != nil {
		t.Errorf("hr_manager nextval: %v", err)
	}
	wantPrivilegeDenied(t, "hr_rep nextval", nextval(rep), "hr_rep", "seq")

	if rows, err := fgacQuery(ctx, mgr, "SELECT role_name FROM information_schema.enabled_roles ORDER BY role_name", nil); err != nil ||
		len(rows) != 3 || rows[0][0] != "hr_manager" || rows[1][0] != "hr_rep" || rows[2][0] != "public" {
		t.Errorf("information_schema.enabled_roles as hr_manager = %v, %v", rows, err)
	}

	// Google's database/sql driver with the database_role property.
	parts := strings.Split(db, "/")
	open := func(role string) *sql.DB {
		p := map[string]string{"use_plain_text": "true"}
		if role != "" {
			p["database_role"] = role
		}
		c, err := localclient.SpannerSQL(spannerdriver.ConnectorConfig{Host: f.addr, Project: parts[1], Instance: parts[3], Database: parts[5], Params: p,
			Configurator: spannerSQLInstanceCreds3413})
		if err != nil {
			t.Fatalf("localclient.SpannerSQL: %v", err)
		}
		d := sql.OpenDB(c)
		t.Cleanup(func() { d.Close() })
		return d
	}
	asRep := open("hr_rep")
	var name string
	if err := asRep.QueryRowContext(ctx, "SELECT name FROM employees WHERE id = 1").Scan(&name); err != nil || name != "Ada" {
		t.Errorf("database/sql as hr_rep reading name = %q, %v", name, err)
	}
	var salary int64
	err = asRep.QueryRowContext(ctx, "SELECT salary FROM employees WHERE id = 1").Scan(&salary)
	wantPrivilegeDenied(t, "database/sql as hr_rep reading salary", err, "hr_rep", "employees")
	if _, err := asRep.ExecContext(ctx, "DELETE FROM employees WHERE id = 1"); spanner.ErrCode(err) != codes.PermissionDenied {
		t.Errorf("database/sql as hr_rep DELETE = %v; want PERMISSION_DENIED", err)
	}
	if err := open("").QueryRowContext(ctx, "SELECT salary FROM employees WHERE id = 1").Scan(&salary); err != nil {
		t.Errorf("database/sql without a role reading salary: %v", err)
	}
}

// TestGcloudSpannerDatabaseRoles (#2343), in the emulators shard: gcloud
// spanner databases execute-sql --database-role, configured by
// gcloud-setup alone, over the REST API the front answers (the session's
// creatorRole kept by the front): the role's columns are read and another
// is refused, which "fails without falling back to IAM permissions"
// (access-with-fgac, read 2026-12-02); gcloud spanner databases roles list
// names the roles and the system roles.
// covers: google.spanner.v1.Spanner/CreateSession, google.spanner.v1.Spanner/ExecuteStreamingSql, google.spanner.admin.database.v1.DatabaseAdmin/ListDatabaseRoles
func TestGcloudSpannerDatabaseRoles(t *testing.T) {
	f := newSpannerAdmin(t, "gc-fgac", "gcfgacdb") // skips without CLOUDBURROW_TEST_SPANNER
	New(t).Endpoint(EnvSpannerREST)
	gc := gcloudAdminSession(t, f.project, "spanner")
	id := strings.TrimPrefix(f.instance, "projects/"+f.project+"/instances/")
	db := f.database[strings.LastIndex(f.database, "/")+1:]
	if err := pgDDL2343(f, f.database,
		"CREATE TABLE Employees (Id INT64 NOT NULL, Name STRING(MAX), Salary INT64) PRIMARY KEY (Id)",
		"CREATE ROLE hr_rep",
		"GRANT SELECT(Id, Name) ON TABLE Employees TO ROLE hr_rep"); err != nil {
		t.Fatal(err)
	}
	if _, err := fgacClient(t, f, f.database, "").Apply(f.ctx, []*spanner.Mutation{
		spanner.Insert("Employees", []string{"Id", "Name", "Salary"}, []any{int64(1), "Ada", int64(9000)})}); err != nil {
		t.Fatal(err)
	}
	out := gc("spanner", "databases", "execute-sql", db, "--instance="+id, "--database-role=hr_rep", "--sql=SELECT Name FROM Employees")
	if !strings.Contains(out, "Ada") {
		t.Errorf("execute-sql --database-role=hr_rep of Name:\n%s", out)
	}
	// the refusal: gcloud's exit status and the service's message
	gcloud := gcloudBinary(t)
	gdir := t.TempDir()
	name := gcloudSetup(t, os.Getenv(EnvCLI), gdir)
	cmd := exec.Command(gcloud, "spanner", "databases", "execute-sql", db, "--instance="+id, "--database-role=hr_rep",
		"--sql=SELECT Salary FROM Employees", "--project", f.project, "--quiet")
	cmd.Env = append(gcloudTargetEnv(toolEnv()), "CLOUDSDK_CONFIG="+gdir, "CLOUDSDK_ACTIVE_CONFIG_NAME="+name)
	b, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(b), "hr_rep") || !strings.Contains(string(b), "PERMISSION_DENIED") {
		t.Errorf("execute-sql --database-role=hr_rep of Salary = %v:\n%s\nwant a PERMISSION_DENIED refusal naming the role", err, b)
	}
	out = gc("spanner", "databases", "roles", "list", "--database="+db, "--instance="+id, "--format=value(name)")
	var got []string
	for _, l := range strings.Fields(out) {
		got = append(got, l[strings.LastIndex(l, "/")+1:])
	}
	sort.Strings(got)
	if strings.Join(got, ",") != "hr_rep,public,spanner_info_reader,spanner_sys_reader" {
		t.Errorf("gcloud spanner databases roles list = %v", got)
	}
}

// TestTerraformSpannerDatabaseRoles (#2343), in the emulators shard: the
// provider's google_spanner_database with roles and grants in its ddl, and
// google_spanner_database_iam_member granting Cloud Spanner Database Role
// User on one role with the condition Configure fine-grained access
// control gives (resource.type == "spanner.googleapis.com/DatabaseRole" &&
// resource.name.endsWith("/ROLE")), with Cloud Spanner Fine-grained Access
// User beside it; applied through `cloudburrow terraform`, planned clean,
// the roles listed and the binding with its condition read back with the
// official clients, and a session as the role reads what it was granted.
// covers: google.spanner.admin.database.v1.DatabaseAdmin/GetIamPolicy, google.spanner.admin.database.v1.DatabaseAdmin/SetIamPolicy, google.spanner.admin.database.v1.DatabaseAdmin/ListDatabaseRoles
func TestTerraformSpannerDatabaseRoles(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvSpanner) == "" || os.Getenv(EnvSpannerREST) == "" {
		t.Skipf("%s and %s must both be set", EnvSpanner, EnvSpannerREST)
	}
	h.Endpoint(EnvSpannerREST)
	f := newSpannerAdmin(t, "tf-fgac-fixture", "fixdb") // the clients
	m := newTFModule(t)
	const id, dbID = "tf-fgac", "tffgacdb"
	m.write(fmt.Sprintf(`
resource "google_spanner_instance" "i" {
  project      = %q
  name         = %q
  config       = "emulator-config"
  display_name = "FGAC"
  num_nodes    = 1
}
resource "google_spanner_database" "d" {
  project             = google_spanner_instance.i.project
  instance            = google_spanner_instance.i.name
  name                = %q
  deletion_protection = false
  ddl = [
    "CREATE TABLE Employees (Id INT64 NOT NULL, Name STRING(MAX), Salary INT64) PRIMARY KEY (Id)",
    "CREATE ROLE hr_rep",
    "GRANT SELECT(Id, Name) ON TABLE Employees TO ROLE hr_rep",
  ]
}
resource "google_spanner_database_iam_member" "fgac" {
  project  = google_spanner_database.d.project
  instance = google_spanner_database.d.instance
  database = google_spanner_database.d.name
  role     = "roles/spanner.fineGrainedAccessUser"
  member   = "user:ada@example.com"
}
resource "google_spanner_database_iam_member" "role" {
  project  = google_spanner_database.d.project
  instance = google_spanner_database.d.instance
  database = google_spanner_database.d.name
  role     = "roles/spanner.databaseRoleUser"
  member   = "user:ada@example.com"
  condition {
    title      = "hr_rep"
    expression = "(resource.type == \"spanner.googleapis.com/DatabaseRole\" && resource.name.endsWith(\"/hr_rep\"))"
  }
}
`, h.Project(), id, dbID))
	m.must("init", "-input=false", "-no-color")
	m.apply()
	m.planClean()
	db := "projects/" + h.Project() + "/instances/" + id + "/databases/" + dbID
	p, err := f.db.GetIamPolicy(f.ctx, &iampb.GetIamPolicyRequest{Resource: db, Options: &iampb.GetPolicyOptions{RequestedPolicyVersion: 3}})
	if err != nil {
		t.Fatalf("GetIamPolicy: %v", err)
	}
	var conditioned, plain bool
	for _, b := range p.GetBindings() {
		switch b.GetRole() {
		case "roles/spanner.databaseRoleUser":
			conditioned = b.GetCondition().GetTitle() == "hr_rep" && strings.Contains(b.GetCondition().GetExpression(), `endsWith("/hr_rep")`)
		case "roles/spanner.fineGrainedAccessUser":
			plain = b.GetCondition() == nil
		}
	}
	if !conditioned || !plain || p.GetVersion() != 3 {
		t.Errorf("the database's policy = %v; want both bindings, the role's with its condition, version 3", p)
	}
	listed := map[string]bool{}
	it := f.db.ListDatabaseRoles(f.ctx, &databasepb.ListDatabaseRolesRequest{Parent: db})
	for {
		r, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			t.Fatalf("ListDatabaseRoles: %v", err)
		}
		listed[r.GetName()[strings.LastIndex(r.GetName(), "/")+1:]] = true
	}
	if !listed["hr_rep"] || !listed["public"] {
		t.Errorf("ListDatabaseRoles = %v; want hr_rep from the provider's ddl", listed)
	}
	if _, err := fgacQuery(f.ctx, fgacClient(t, f, db, "hr_rep"), "SELECT Name FROM Employees", nil); err != nil {
		t.Errorf("a session as hr_rep reading Name: %v", err)
	}
	_, err = fgacQuery(f.ctx, fgacClient(t, f, db, "hr_rep"), "SELECT Salary FROM Employees", nil)
	wantPrivilegeDenied(t, "a session as hr_rep reading Salary", err, "hr_rep", "Employees")
	m.must("destroy", "-auto-approve", "-input=false", "-no-color")
}
