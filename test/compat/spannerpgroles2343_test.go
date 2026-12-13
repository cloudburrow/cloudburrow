//go:build compat

package compat

import (
	"context"
	"errors"
	"strings"
	"testing"

	"cloud.google.com/go/spanner"
	database "cloud.google.com/go/spanner/admin/database/apiv1"
	"cloud.google.com/go/spanner/admin/database/apiv1/databasepb"
	"github.com/cloudburrow/cloudburrow/internal/localclient"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// spannerPGDatabase creates the PostgreSQL-dialect database dbID in f's
// instance and returns its name.
func spannerPGDatabase(t *testing.T, f *spannerAdminFixture, dbID string) string {
	t.Helper()
	op, err := f.db.CreateDatabase(f.ctx, &databasepb.CreateDatabaseRequest{Parent: f.instance,
		CreateStatement: `CREATE DATABASE "` + dbID + `"`, DatabaseDialect: databasepb.DatabaseDialect_POSTGRESQL})
	if err == nil {
		_, err = op.Wait(f.ctx)
	}
	if err != nil {
		t.Fatalf("CreateDatabase %s (PostgreSQL): %v", dbID, err)
	}
	name := f.instance + "/databases/" + dbID
	t.Cleanup(func() {
		if a, err := database.NewDatabaseAdminClient(context.Background(), spannerOpts(f.addr)...); err == nil {
			_ = a.DropDatabase(context.Background(), &databasepb.DropDatabaseRequest{Database: name})
			a.Close()
		}
	})
	return name
}

// pgDDL2343 runs stmts on db and returns the error of the call or of its
// operation.
func pgDDL2343(f *spannerAdminFixture, db string, stmts ...string) error {
	op, err := f.db.UpdateDatabaseDdl(f.ctx, &databasepb.UpdateDatabaseDdlRequest{Database: db, Statements: stmts})
	if err == nil {
		err = op.Wait(f.ctx)
	}
	return err
}

// TestSpannerPostgreSQLDatabaseRoles (#2343): fine-grained access control in
// a PostgreSQL-dialect database, as Google documents it (PostgreSQL data
// definition language: CREATE ROLE, DROP ROLE, GRANT, REVOKE; Configure
// fine-grained access control, re-read 2026-11-30), through the official Go
// admin and data clients. Google's emulator refused every statement
// ("Statement is not supported."); CloudBurrow's emulator patch 0005
// translates them. Roles are listed with the system roles, kept in
// GetDatabaseDdl (an unquoted name folded to lower case, as PostgreSQL
// does), a client with the database role option (creator_role) reads as
// the role, a REVOKE takes back its GRANT, a role with privileges can't be
// dropped, and DROP ROLE takes the role's memberships.
//
// covers: google.spanner.admin.database.v1.DatabaseAdmin/ListDatabaseRoles
func TestSpannerPostgreSQLDatabaseRoles(t *testing.T) {
	f := newSpannerAdmin(t, "cb-pgroles", "pgrolesgsql")
	ctx := f.ctx
	db := spannerPGDatabase(t, f, "pgroles")
	if err := pgDDL2343(f, db,
		"CREATE TABLE singers (singerid bigint PRIMARY KEY, name varchar(1024))",
		"CREATE ROLE Analyst",
		"CREATE ROLE hr_manager",
		"GRANT SELECT ON TABLE singers TO analyst",
		"GRANT INSERT, UPDATE(name) ON singers TO hr_manager",
		"GRANT analyst TO hr_manager"); err != nil {
		t.Fatalf("CREATE ROLE and GRANT in a PostgreSQL database: %v", err)
	}
	roles := func() map[string]bool {
		out := map[string]bool{}
		it := f.db.ListDatabaseRoles(ctx, &databasepb.ListDatabaseRolesRequest{Parent: db})
		for {
			r, err := it.Next()
			if errors.Is(err, iterator.Done) {
				return out
			}
			if err != nil {
				t.Fatalf("ListDatabaseRoles: %v", err)
			}
			out[strings.TrimPrefix(r.GetName(), db+"/databaseRoles/")] = true
		}
	}
	if r := roles(); !r["analyst"] || !r["hr_manager"] || !r["public"] || !r["spanner_info_reader"] || !r["spanner_sys_reader"] || r["Analyst"] {
		t.Errorf("ListDatabaseRoles = %v, want analyst (folded), hr_manager and the system roles", r)
	}
	ddl := func() string {
		t.Helper()
		got, err := f.db.GetDatabaseDdl(ctx, &databasepb.GetDatabaseDdlRequest{Database: db})
		if err != nil {
			t.Fatalf("GetDatabaseDdl: %v", err)
		}
		return strings.Join(got.GetStatements(), "\n")
	}
	// GetDatabaseDdl prints the grants in the documented form, with the
	// optional TABLE keyword (#2343, pgroles2343.go)
	for _, want := range []string{"CREATE ROLE analyst", "CREATE ROLE hr_manager", "GRANT SELECT ON TABLE singers TO analyst",
		"GRANT INSERT, UPDATE(name) ON TABLE singers TO hr_manager", "GRANT analyst TO hr_manager"} {
		if !strings.Contains(ddl(), want) {
			t.Errorf("GetDatabaseDdl lacks %q:\n%s", want, ddl())
		}
	}

	// Rows written as the database's owner, read through a client whose
	// sessions carry the role (ClientConfig.DatabaseRole).
	owner, err := localclient.Spanner(ctx, db, spannerOpts(f.addr)...)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if _, err := owner.Apply(ctx, []*spanner.Mutation{spanner.InsertOrUpdate("singers", []string{"singerid", "name"}, []any{int64(1), "Marc Richards"})}); err != nil {
		t.Fatalf("writing a row: %v", err)
	}
	analyst, err := localclient.SpannerWithConfig(ctx, db, spanner.ClientConfig{DatabaseRole: "analyst", SessionPoolConfig: spanner.DefaultSessionPoolConfig}, spannerOpts(f.addr)...)
	if err != nil {
		t.Fatal(err)
	}
	defer analyst.Close()
	it := analyst.Single().Query(ctx, spanner.Statement{SQL: "SELECT name FROM singers WHERE singerid = $1", Params: map[string]any{"p1": int64(1)}})
	var names []string
	err = it.Do(func(r *spanner.Row) error {
		var n string
		if err := r.Columns(&n); err != nil {
			return err
		}
		names = append(names, n)
		return nil
	})
	if err != nil || len(names) != 1 || names[0] != "Marc Richards" {
		t.Errorf("reading as the role analyst = %v, %v; want [Marc Richards]", names, err)
	}

	// Refusals: reserved prefixes, and a role that still has privileges.
	for stmt, want := range map[string]string{
		"CREATE ROLE pg_reader":      "'pg_' is not supported as a prefix for a role name.",
		"CREATE ROLE spanner_reader": "'spanner_' is not supported as a prefix for a role name.",
	} {
		if err := pgDDL2343(f, db, stmt); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s = %v, want a refusal containing %q", stmt, err, want)
		}
	}
	if err := pgDDL2343(f, db, "DROP ROLE analyst"); status.Code(err) != codes.FailedPrecondition {
		t.Errorf("DROP ROLE of a role with privileges = %v, want FailedPrecondition", err)
	}
	if r := roles(); !r["analyst"] {
		t.Errorf("after the refused DROP ROLE, ListDatabaseRoles = %v, want analyst kept", r)
	}

	// REVOKE takes the privilege back; then the role can be dropped, and
	// its membership in hr_manager goes with it.
	if err := pgDDL2343(f, db, "REVOKE SELECT ON TABLE singers FROM analyst"); err != nil {
		t.Fatalf("REVOKE: %v", err)
	}
	if got := ddl(); strings.Contains(got, "GRANT SELECT ON TABLE singers TO analyst") || strings.Contains(got, "REVOKE") {
		t.Errorf("after REVOKE, GetDatabaseDdl still has the grant or the revoke:\n%s", got)
	}
	if err := pgDDL2343(f, db, "DROP ROLE analyst"); err != nil {
		t.Fatalf("DROP ROLE after REVOKE: %v", err)
	}
	if r := roles(); r["analyst"] || !r["hr_manager"] {
		t.Errorf("after DROP ROLE analyst, ListDatabaseRoles = %v", r)
	}
	if got := ddl(); strings.Contains(got, "analyst") || !strings.Contains(got, "GRANT INSERT, UPDATE(name) ON TABLE singers TO hr_manager") {
		t.Errorf("after DROP ROLE analyst, GetDatabaseDdl =\n%s\nwant no analyst and hr_manager's grant kept", got)
	}
	if err := pgDDL2343(f, db, "REVOKE INSERT, UPDATE(name) ON singers FROM hr_manager", "DROP ROLE hr_manager"); err != nil {
		t.Fatalf("REVOKE and DROP ROLE hr_manager in one batch: %v", err)
	}
	if got := ddl(); strings.Contains(got, "ROLE") || strings.Contains(got, "GRANT") {
		t.Errorf("with every role dropped, GetDatabaseDdl =\n%s", got)
	}
}
