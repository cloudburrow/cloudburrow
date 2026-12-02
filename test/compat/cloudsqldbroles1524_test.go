//go:build compat

package compat

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"google.golang.org/api/sqladmin/v1"
)

// TestCloudSQLDatabaseRoles1524, through google.golang.org/api/sqladmin/v1
// and gcloud sql users assign-roles, on the PostgreSQL and MySQL servers
// `cloudburrow up` runs, as Google's "Manage users with built-in
// authentication" pages describe database roles:
//
//   - a user created without databaseRoles is a member of
//     cloudsqlsuperuser (on PostgreSQL with CREATEDB and CREATEROLE) and can
//     create a database;
//   - one created with a custom role is a member of that role only, not of
//     cloudsqlsuperuser, signs in, reads what the role may read and cannot
//     create a database;
//   - a role that does not exist is 400, and so are roles beside a
//     password policy;
//   - users.update with databaseRoles adds a role to the existing ones;
//     with revokeExistingRoles it replaces them, cloudsqlsuperuser
//     included; gcloud sql users assign-roles --revoke-existing-roles does
//     the same;
//   - cloudsqlsuperuser is not listed by users.list.
//
// covers: sql.users.insert, sql.users.update, sql.users.list, sql.users.delete
func TestCloudSQLDatabaseRoles1524(t *testing.T) {
	h := New(t)
	if os.Getenv(EnvSQLAdmin) == "" || (os.Getenv(EnvCloudSQL) == "" && os.Getenv(EnvMySQL) == "") {
		t.Skip("needs --services cloudsql or cloudsql-mysql")
	}
	svc := sqlAdminService(t, h)
	project := h.Project()
	g := newGcloudSession(t, h)
	sfx := fmt.Sprint(time.Now().UnixNano() % 1e6)

	type engine struct {
		instance string
		// admin runs a statement as the server's admin.
		admin func(ctx context.Context, stmt string) error
		// as runs stmt signed in as user.
		as func(ctx context.Context, user, password, stmt string) error
		// roles are user's role memberships, and whether it has CREATEDB
		// (PostgreSQL; MySQL answers true).
		roles func(ctx context.Context, user string) ([]string, bool)
		host  string
	}
	var engines []engine
	if addr := os.Getenv(EnvCloudSQL); addr != "" {
		addr = h.Endpoint(EnvCloudSQL)
		pw := os.Getenv(EnvCloudSQLPassword)
		engines = append(engines, engine{instance: "postgres",
			admin: func(ctx context.Context, stmt string) error {
				c, err := pgDirect(ctx, addr, "cloudburrow", pw, "cloudburrow")
				if err != nil {
					return err
				}
				defer c.Close(context.Background())
				_, err = c.Exec(ctx, stmt)
				return err
			},
			as: func(ctx context.Context, user, password, stmt string) error {
				c, err := pgDirect(ctx, addr, user, password, "cloudburrow")
				if err != nil {
					return err
				}
				defer c.Close(context.Background())
				_, err = c.Exec(ctx, stmt)
				return err
			},
			roles: func(ctx context.Context, user string) ([]string, bool) {
				c, err := pgDirect(ctx, addr, "cloudburrow", pw, "cloudburrow")
				if err != nil {
					t.Fatal(err)
				}
				defer c.Close(context.Background())
				var createdb bool
				if err := c.QueryRow(ctx, "SELECT rolcreatedb AND rolcreaterole FROM pg_roles WHERE rolname = $1", user).Scan(&createdb); err != nil {
					t.Fatalf("pg_roles %s: %v", user, err)
				}
				rows, err := c.Query(ctx, `SELECT g.rolname FROM pg_auth_members m JOIN pg_roles g ON g.oid = m.roleid
					JOIN pg_roles r ON r.oid = m.member WHERE r.rolname = $1`, user)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				var out []string
				for rows.Next() {
					var s string
					_ = rows.Scan(&s)
					out = append(out, s)
				}
				sort.Strings(out)
				return out, createdb
			},
		})
	}
	if os.Getenv(EnvMySQL) != "" {
		addr := h.Endpoint(EnvMySQL)
		open := func(user, password string) *sql.DB {
			cfg := mysql.NewConfig()
			cfg.User, cfg.Passwd, cfg.Net, cfg.Addr = user, password, "tcp", addr
			cfg.Timeout = 10 * time.Second
			conn, err := mysql.NewConnector(cfg)
			if err != nil {
				t.Fatal(err)
			}
			return sql.OpenDB(conn)
		}
		// The roles are made by a member of cloudsqlsuperuser, as on Cloud
		// SQL: up's cloudburrow user owns only its database.
		engines = append(engines, engine{instance: "mysql", host: "%",
			admin: func(ctx context.Context, stmt string) error {
				db := open("dflt-"+sfx, "Dflt-pass-1")
				defer db.Close()
				_, err := db.ExecContext(ctx, stmt)
				return err
			},
			as: func(ctx context.Context, user, password, stmt string) error {
				db := open(user, password)
				defer db.Close()
				_, err := db.ExecContext(ctx, stmt)
				return err
			},
			roles: func(ctx context.Context, user string) ([]string, bool) {
				db := open("dflt-"+sfx, "Dflt-pass-1")
				defer db.Close()
				rows, err := db.QueryContext(ctx, "SELECT FROM_USER FROM mysql.role_edges WHERE TO_USER = ? AND TO_HOST = '%'", user)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				var out []string
				for rows.Next() {
					var s string
					_ = rows.Scan(&s)
					out = append(out, s)
				}
				sort.Strings(out)
				return out, true
			},
		})
	}

	for _, e := range engines {
		e := e
		t.Run(e.instance, func(t *testing.T) {
			h := h.For(t)
			ctx := h.Context()
			pg := e.instance == "postgres"
			insert := func(u *sqladmin.User) error {
				op, err := svc.Users.Insert(project, e.instance, u).Do()
				if err == nil {
					waitSQLOp(t, svc, project, op)
				}
				return err
			}
			update := func(name string, roles []string, revoke bool) error {
				call := svc.Users.Update(project, e.instance, &sqladmin.User{Name: name, Type: "BUILT_IN"}).Name(name).DatabaseRoles(roles...)
				if revoke {
					call = call.RevokeExistingRoles(true)
				}
				if e.host != "" {
					call = call.Host(e.host)
				}
				op, err := call.Do()
				if err == nil {
					waitSQLOp(t, svc, project, op)
				}
				return err
			}
			createDB := func(user, pw, db string) error {
				err := e.as(ctx, user, pw, "CREATE DATABASE "+db)
				if err == nil {
					_ = e.admin(context.Background(), "DROP DATABASE "+db)
				}
				return err
			}
			want := func(what, user string, roles []string, createdb bool) {
				t.Helper()
				got, cdb := e.roles(ctx, user)
				sort.Strings(roles)
				if strings.Join(got, ",") != strings.Join(roles, ",") || (pg && cdb != createdb) {
					t.Errorf("%s: %s is a member of %v (CREATEDB and CREATEROLE %v), want %v (%v)", what, user, got, cdb, roles, createdb)
				}
			}

			// Without databaseRoles: cloudsqlsuperuser.
			dflt := "dflt-" + sfx
			if err := insert(&sqladmin.User{Name: dflt, Password: "Dflt-pass-1", Host: e.host}); err != nil {
				t.Fatalf("users.insert without roles: %v", err)
			}
			want("a user created without roles", dflt, []string{"cloudsqlsuperuser"}, true)
			if err := createDB(dflt, "Dflt-pass-1", "dbr_d_"+sfx); err != nil {
				t.Errorf("CREATE DATABASE as a member of cloudsqlsuperuser: %v", err)
			}

			reader, writer := "app_reader_"+sfx, "app_writer_"+sfx
			table := "roles_t_" + sfx
			for _, stmt := range []string{
				"CREATE ROLE " + reader, "CREATE ROLE " + writer,
				"CREATE TABLE cloudburrow." + table + " (id INT)",
				"INSERT INTO cloudburrow." + table + " VALUES (7)",
				"GRANT SELECT ON cloudburrow." + table + " TO " + reader,
			} {
				if pg {
					stmt = strings.ReplaceAll(stmt, "cloudburrow.", "")
				}
				if err := e.admin(ctx, stmt); err != nil {
					t.Fatalf("%s: %v", stmt, err)
				}
			}
			t.Cleanup(func() {
				// The roles first: on MySQL the default user drops them.
				ctx := context.Background()
				for _, u := range []string{"app-" + sfx, "dflt-" + sfx} {
					if u == "dflt-"+sfx {
						if pg {
							_ = e.admin(ctx, "DROP TABLE "+table)
						} else {
							_ = e.admin(ctx, "DROP TABLE cloudburrow."+table)
						}
						_ = e.admin(ctx, "DROP ROLE "+reader)
						_ = e.admin(ctx, "DROP ROLE "+writer)
					}
					call := svc.Users.Delete(project, e.instance).Name(u)
					if e.host != "" {
						call = call.Host(e.host)
					}
					if op, err := call.Do(); err == nil {
						waitSQLOp(t, svc, project, op)
					}
				}
			})
			// With a custom role: that role only.
			app := "app-" + sfx
			if err := insert(&sqladmin.User{Name: app, Password: "App-pass-1", Host: e.host, DatabaseRoles: []string{reader}}); err != nil {
				t.Fatalf("users.insert with databaseRoles: %v", err)
			}
			want("a user created with a custom role", app, []string{reader}, false)
			sel := "SELECT id FROM " + table
			if !pg {
				sel = "SELECT id FROM cloudburrow." + table
			}
			if err := e.as(ctx, app, "App-pass-1", sel); err != nil {
				t.Errorf("SELECT through the role: %v", err)
			}
			if err := createDB(app, "App-pass-1", "dbr_a_"+sfx); err == nil {
				t.Errorf("CREATE DATABASE as a member of %s only succeeded", reader)
			}

			// Refusals.
			err := insert(&sqladmin.User{Name: "missing-" + sfx, Password: "Miss-pass-1", Host: e.host, DatabaseRoles: []string{"no_such_" + sfx}})
			wantSQLRefusal(t, "users.insert with a role that does not exist", err, "no_such_"+sfx)
			err = insert(&sqladmin.User{Name: "pol-" + sfx, Password: "Pol-pass-1", Host: e.host, DatabaseRoles: []string{reader},
				PasswordPolicy: &sqladmin.UserPasswordValidationPolicy{AllowedFailedAttempts: 3, EnableFailedAttemptsCheck: true}})
			wantSQLRefusal(t, "users.insert with roles and a password policy", err, "password policy")
			wantSQLRefusal(t, "users.update with a role that does not exist", update(app, []string{"no_such_" + sfx}, false), "no_such_"+sfx)

			// Adding, then replacing.
			if err := update(app, []string{"cloudsqlsuperuser"}, false); err != nil {
				t.Fatalf("users.update adding cloudsqlsuperuser: %v", err)
			}
			want("after adding cloudsqlsuperuser", app, []string{reader, "cloudsqlsuperuser"}, true)
			if err := createDB(app, "App-pass-1", "dbr_b_"+sfx); err != nil {
				t.Errorf("CREATE DATABASE after adding cloudsqlsuperuser: %v", err)
			}
			if err := update(app, []string{writer}, true); err != nil {
				t.Fatalf("users.update with revokeExistingRoles: %v", err)
			}
			want("after revokeExistingRoles", app, []string{writer}, false)
			if err := e.as(ctx, app, "App-pass-1", sel); err == nil {
				t.Errorf("SELECT after the reader role was revoked succeeded")
			}

			// gcloud sql users assign-roles.
			args := []string{"sql", "users", "assign-roles", app, "--instance", e.instance, "--project", g.project,
				"--type=BUILT_IN", "--database-roles=" + reader, "--revoke-existing-roles"}
			if e.host != "" {
				args = append(args, "--host", e.host)
			}
			if out, err := g.run(nil, args...); err != nil {
				t.Fatalf("gcloud sql users assign-roles: %v %s", err, out)
			}
			want("after gcloud sql users assign-roles --revoke-existing-roles", app, []string{reader}, false)
			if err := e.as(ctx, app, "App-pass-1", sel); err != nil {
				t.Errorf("SELECT after gcloud gave the reader role back: %v", err)
			}

			list, err := svc.Users.List(project, e.instance).Do()
			if err != nil {
				t.Fatal(err)
			}
			for _, u := range list.Items {
				if u.Name == "cloudsqlsuperuser" {
					t.Errorf("users.list lists the role cloudsqlsuperuser: %+v", u)
				}
			}
		})
	}
}
